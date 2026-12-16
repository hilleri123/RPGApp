"""Записи стола в Переговорке: приём от сервиса `go/cmd/table`, файлы, реплики, игровое время."""

from __future__ import annotations

import hashlib
import os
from datetime import datetime, timezone
from pathlib import Path
from typing import Any, AsyncIterator
from uuid import UUID

from sqlalchemy import delete, select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models

MEDIA_ROOT = Path(os.environ.get("MEDIA_ROOT", "/app/media"))
# Бот ещё в комнате, или часть записи пока не доехала.
OPEN_STATUSES = ("joining", "live", "lobby", "stopping")


def game_time_at(marks: list[tuple[datetime, str]], real_at: datetime) -> str | None:
    """Последняя метка, чьё реальное время не позже начала реплики."""
    moment = _aware(real_at)
    chosen: str | None = None
    for mark_at, game_time in marks:
        if _aware(mark_at) <= moment:
            chosen = game_time
        else:
            break
    return chosen


def _aware(value: datetime) -> datetime:
    if value.tzinfo is None:
        return value.replace(tzinfo=timezone.utc)
    return value


async def record_game_time_mark(db: AsyncSession, session_id: UUID, game_time: str, real_at: datetime | None = None) -> None:
    db.add(models.GameTimeMark(
        session_id=session_id,
        real_at=_aware(real_at or datetime.now(timezone.utc)),
        game_time=game_time,
    ))


async def marks_for_session(db: AsyncSession, session_id: UUID) -> list[tuple[datetime, str]]:
    rows = (await db.execute(
        select(models.GameTimeMark)
        .where(models.GameTimeMark.session_id == session_id)
        .order_by(models.GameTimeMark.real_at.asc())
    )).scalars().all()
    return [(_aware(row.real_at), row.game_time) for row in rows]


async def tables_of(db: AsyncSession, game_session_id: UUID) -> list[models.TableSession]:
    return list((await db.execute(
        select(models.TableSession)
        .where(
            models.TableSession.game_session_id == game_session_id,
            models.TableSession.status != "discarded",
        )
        .order_by(models.TableSession.created_at.asc())
    )).scalars().all())


async def approaches_for(db: AsyncSession, scenario_id: UUID) -> list[models.GameSession]:
    return list((await db.execute(
        select(models.GameSession)
        .where(
            (models.GameSession.scenario_id == scenario_id)
            | (models.GameSession.launched_scenario_id == scenario_id)
        )
        .order_by(models.GameSession.created_at.asc())
    )).scalars().all())


async def latest_table(db: AsyncSession, game_session_id: UUID) -> models.TableSession | None:
    return (await db.execute(
        select(models.TableSession)
        .where(
            models.TableSession.game_session_id == game_session_id,
            models.TableSession.status != "discarded",
        )
        .order_by(models.TableSession.created_at.desc())
    )).scalars().first()


async def erase_recordings(db: AsyncSession, table_id: UUID) -> None:
    utterances = (await db.execute(
        select(models.TableUtterance).where(models.TableUtterance.table_session_id == table_id)
    )).scalars().all()
    for row in utterances:
        await db.delete(row)
    segments = (await db.execute(
        select(models.TableSegment).where(models.TableSegment.table_session_id == table_id)
    )).scalars().all()
    for row in segments:
        relative = row.file_path or ""
        if relative and ".." not in Path(relative).parts:
            try:
                (MEDIA_ROOT / relative).unlink()
            except OSError:
                pass
        await db.delete(row)
    spans = (await db.execute(
        select(models.TableMusicSpan).where(models.TableMusicSpan.table_session_id == table_id)
    )).scalars().all()
    for row in spans:
        await db.delete(row)
    recaps = (await db.execute(
        select(models.TableRecap).where(models.TableRecap.table_session_id == table_id)
    )).scalars().all()
    for row in recaps:
        await db.delete(row)


async def settle_tables(db: AsyncSession, game_session_id: UUID, *, discard: bool) -> None:
    """Игра кончилась. Сервис стола узнает об этом сам и дошлёт остаток записи.

    Прерванная игра стирает уже записанное, и то, что придёт позже, не принимает.
    """
    for row in await tables_of(db, game_session_id):
        if discard:
            await erase_recordings(db, row.id)
            row.status = "discarded"
            row.left_at = datetime.now(timezone.utc)
        elif row.status in OPEN_STATUSES:
            row.status = "stopping"


async def participants_of(db: AsyncSession, table_id: UUID) -> list[models.TableParticipant]:
    return list((await db.execute(
        select(models.TableParticipant).where(models.TableParticipant.table_session_id == table_id)
    )).scalars().all())


async def utterances_of(db: AsyncSession, table_id: UUID) -> list[models.TableUtterance]:
    return list((await db.execute(
        select(models.TableUtterance)
        .where(models.TableUtterance.table_session_id == table_id)
        .order_by(models.TableUtterance.real_started_at.asc())
    )).scalars().all())


def tally_recordings(items: list[tuple[str, str, int, float]]) -> dict:
    """Сводка (id участника, имя, байты файла, секунды дорожки)."""
    buckets: dict[str, dict] = {}
    total = 0
    for participant_id, name, nbytes, seconds in items:
        bucket = buckets.setdefault(participant_id, {
            "participant_id": participant_id,
            "display_name": name or "участник",
            "bytes": 0,
            "seconds": 0.0,
        })
        if name:
            bucket["display_name"] = name
        bucket["bytes"] += max(int(nbytes), 0)
        bucket["seconds"] += max(float(seconds), 0.0)
        total += max(int(nbytes), 0)
    return {
        "bytes": total,
        "participants": list(buckets.values()),
    }


def _file_size(relative: str) -> int:
    try:
        return (MEDIA_ROOT / relative).stat().st_size
    except OSError:
        return 0


async def recording_stats(db: AsyncSession, table_id: UUID, participants: list) -> dict:
    rows = (await db.execute(
        select(models.TableSegment).where(models.TableSegment.table_session_id == table_id)
    )).scalars().all()
    names = {row.id: row.display_name or row.jitsi_id for row in participants}
    items = [(row.id, names[row.id], 0, 0.0) for row in participants]
    for segment in rows:
        started = segment.real_started_at
        ended = segment.real_ended_at
        seconds = 0.0
        if started is not None and ended is not None:
            seconds = max((ended - started).total_seconds(), 0.0)
        items.append((
            segment.participant_id,
            names.get(segment.participant_id, "участник"),
            _file_size(segment.file_path or ""),
            seconds,
        ))
    return tally_recordings(items)


# ── Приём от сервиса стола ──────────────────────────────────────────────────

# Кусок записи — три минуты одного игрока, это пара мегабайт. Больше 40 МБ — что-то не так.
MAX_SEGMENT_BYTES = 40 * 1024 * 1024


class Gone(Exception):
    """Эта запись больше не нужна: игру прервали или удалили."""


class SegmentTooLarge(Exception):
    pass


async def _receivable(db: AsyncSession, run_id: UUID) -> models.TableSession:
    row = await db.get(models.TableSession, run_id)
    if row is None or row.status == "discarded":
        raise Gone
    return row


async def _settle(db: AsyncSession, row: models.TableSession, status: str, waiting: int) -> None:
    """Заход закрыт, только когда доехала и распознана вся запись."""
    if status in ("ready", "error"):
        if waiting:
            status = "stopping"
        elif (await db.execute(
            select(models.TableSegment.id).where(
                models.TableSegment.table_session_id == row.id,
                models.TableSegment.status.in_(("pending", "transcribing")),
            ).limit(1)
        )).first():
            status = "transcribing"
    row.status = status


async def receive_run(db: AsyncSession, run_id: UUID, run: Any) -> None:
    """Сохранить копию захода. Повтор безвреден: всё сверяется по id."""
    session_id = UUID(run.label.removeprefix("session:"))
    row = await db.get(models.TableSession, run_id)
    if row is None:
        if await db.get(models.GameSession, session_id) is None:
            raise Gone
        row = models.TableSession(id=run_id, game_session_id=session_id, created_at=run.created_at)
        db.add(row)
    elif row.status == "discarded":
        raise Gone
    row.room_url = run.room_url
    row.status_detail = run.detail or None
    row.joined_at = run.joined_at
    row.left_at = run.left_at
    await _settle(db, row, run.status, run.segments_waiting)
    await db.flush()

    known = {p.id: p for p in await participants_of(db, run_id)}
    wanted = {UUID(p.bind.removeprefix("character:")) for p in run.participants if p.bind.startswith("character:")}
    characters = set((await db.execute(
        select(models.PlayerCharacter.id).where(models.PlayerCharacter.id.in_(wanted))
    )).scalars().all()) if wanted else set()
    for person in run.participants:
        saved = known.pop(person.id, None)
        if saved is None:
            saved = models.TableParticipant(id=person.id, table_session_id=run_id)
            db.add(saved)
        kind, _, value = person.bind.partition(":")
        character_id = UUID(value) if kind == "character" else None
        saved.jitsi_id = person.jitsi_id
        saved.display_name = person.display_name
        saved.bind_kind = "" if character_id and character_id not in characters else kind
        saved.character_id = character_id if character_id in characters else None
        saved.observer_code = value if kind == "observer" else None
    # Временный голос, у которого нашёлся хозяин. За кем уже есть запись, тот остаётся.
    for person_id in known:
        await db.execute(delete(models.TableParticipant).where(
            models.TableParticipant.id == person_id,
            ~select(models.TableSegment.id).where(models.TableSegment.participant_id == person_id).exists(),
        ))

    heard = set((await db.execute(
        select(models.TableMusicSpan.id).where(models.TableMusicSpan.table_session_id == run_id)
    )).scalars().all())
    for span in run.music:
        if span.id not in heard and ".." not in span.path:
            db.add(models.TableMusicSpan(table_session_id=run_id, **span.model_dump()))


def segment_dir() -> Path:
    path = MEDIA_ROOT / "table" / "segments"
    path.mkdir(parents=True, exist_ok=True)
    return path


async def store_segment(source: AsyncIterator[bytes], dest: Path, limit: int = MAX_SEGMENT_BYTES) -> str:
    """Переписать кусок на диск, не держа его в памяти. Отдаёт хеш: по нему сервис сверяет копию."""
    part, digest, written = dest.with_suffix(".part"), hashlib.sha256(), 0
    try:
        with part.open("wb") as out:
            async for chunk in source:
                written += len(chunk)
                if written > limit:
                    raise SegmentTooLarge
                digest.update(chunk)
                out.write(chunk)
        part.replace(dest)
    finally:
        part.unlink(missing_ok=True)
    return digest.hexdigest()


async def receive_segment(
    db: AsyncSession, run_id: UUID, segment_id: UUID, participant_id: UUID,
    started_at: datetime, ended_at: datetime, body: AsyncIterator[bytes],
) -> str:
    await _receivable(db, run_id)
    person = await db.get(models.TableParticipant, participant_id)
    if person is None or person.table_session_id != run_id:
        raise LookupError("участник неизвестен")
    digest = await store_segment(body, segment_dir() / f"{segment_id}.ogg")
    # Ответ мог не дойти, и кусок прислали снова: он уже записан, второй раз распознавать его незачем.
    if await db.get(models.TableSegment, segment_id) is None:
        db.add(models.TableSegment(
            id=segment_id, table_session_id=run_id, participant_id=participant_id,
            file_path=f"table/segments/{segment_id}.ogg",
            real_started_at=started_at, real_ended_at=ended_at, status="pending",
        ))
    return digest
