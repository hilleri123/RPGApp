"""Запись стола глазами ядра. Сама она лежит в сервисе transcript, здесь — игровое время к ней."""

from __future__ import annotations

import os
from datetime import datetime, timezone
from pathlib import Path
from uuid import UUID

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models

MEDIA_ROOT = Path(os.environ.get("MEDIA_ROOT", "/app/media"))


def moment(value: str) -> datetime:
    return datetime.fromisoformat(value)


def _aware(value: datetime) -> datetime:
    return value if value.tzinfo else value.replace(tzinfo=timezone.utc)


def game_time_at(marks: list[tuple[datetime, str]], real_at: datetime) -> str | None:
    """Последняя метка, чьё реальное время не позже начала реплики."""
    spoken = _aware(real_at)
    chosen: str | None = None
    for mark_at, game_time in marks:
        if _aware(mark_at) > spoken:
            break
        chosen = game_time
    return chosen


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


async def approaches_for(db: AsyncSession, scenario_id: UUID) -> list[models.GameSession]:
    return list((await db.execute(
        select(models.GameSession)
        .where(
            (models.GameSession.scenario_id == scenario_id)
            | (models.GameSession.launched_scenario_id == scenario_id)
        )
        .order_by(models.GameSession.created_at.asc())
    )).scalars().all())


def bound_character(person: dict) -> UUID | None:
    kind, _, value = person["bind"].partition(":")
    return UUID(value) if kind == "character" else None


async def character_names(db: AsyncSession, runs: list[dict]) -> dict[UUID, str]:
    """Имена персонажей, за которыми закреплены голоса."""
    ids = {hero for run in runs for person in run["participants"] if (hero := bound_character(person))}
    if not ids:
        return {}
    rows = (await db.execute(
        select(models.PlayerCharacter.id, models.PlayerCharacter.name).where(models.PlayerCharacter.id.in_(ids))
    )).all()
    return dict(rows)


def bind_label(person: dict, names: dict[UUID, str]) -> str:
    """Кто это в игре — словами."""
    kind, _, value = person["bind"].partition(":")
    if kind == "master":
        return "Мастер"
    if kind == "observer":
        return f"Наблюдатель {value}"
    return names.get(bound_character(person), "")


def recording_stats(run: dict) -> dict:
    """Сколько записано: всего байт и по каждому человеку."""
    people = {
        row["id"]: {"participant_id": row["id"], "display_name": row["display_name"] or row["jitsi_id"], "bytes": 0, "seconds": 0.0}
        for row in run["participants"]
    }
    for segment in run["segments"]:
        person = people[segment["participant_id"]]
        person["bytes"] += segment["bytes"]
        person["seconds"] += max((moment(segment["ended_at"]) - moment(segment["started_at"])).total_seconds(), 0.0)
    return {"bytes": sum(row["bytes"] for row in people.values()), "participants": list(people.values())}
