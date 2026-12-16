"""Помощник на домашней машине: забирает речь и пересказы, отчёт ждёт его и собирается без него."""

from __future__ import annotations

import uuid
from contextlib import asynccontextmanager
from datetime import datetime, timedelta, timezone

import httpx
import pytest
import pytest_asyncio
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession, create_async_engine
from stand import AI_TOKEN, TEST_DB, pg_dsn

from app import models
from app.services import game_report as reports

pytestmark = pytest.mark.asyncio

NOW = datetime.now(timezone.utc)


@asynccontextmanager
async def database():
    engine = create_async_engine(pg_dsn(TEST_DB).replace("postgresql://", "postgresql+asyncpg://"))
    try:
        async with AsyncSession(engine, expire_on_commit=False) as db:
            yield db
    finally:
        await engine.dispose()


@pytest_asyncio.fixture
async def worker(server):
    """Помощник. Очередь общая на сервер, поэтому чужое перед тестом убираем."""
    async with database() as db:
        for model in (models.TableSegment, models.GameReport):
            for row in (await db.execute(select(model))).scalars():
                await db.delete(row)
        await db.commit()
    async with httpx.AsyncClient(
        base_url=f"{server.http}/internal/ai", headers={"Authorization": f"Bearer {AI_TOKEN}"}, timeout=30,
    ) as http:
        yield http


async def take(worker, kind: str) -> dict | None:
    done = await worker.post(f"/{kind}/claim")
    assert done.status_code == 200, done.text
    return done.json()


async def give(worker, kind: str, job_id: str, expect: int = 200, **result) -> None:
    done = await worker.post(f"/{kind}/{job_id}/result", json=result)
    assert done.status_code == expect, done.text


async def record(server, table, *lengths: int, left: bool = True) -> tuple[uuid.UUID, list[str]]:
    """Стол с записями: куски по lengths секунд подряд, один говорящий — мастер."""
    async with database() as db:
        stand = models.TableSession(
            game_session_id=uuid.UUID(table.session_id), room_code="r", room_url="https://example.com/r",
            domain="example.com", status="transcribing" if left else "live", left_at=NOW if left else None,
        )
        db.add(stand)
        await db.flush()
        speaker = models.TableParticipant(
            table_session_id=stand.id, jitsi_id="j1", display_name="Мастер", bind_kind="master")
        db.add(speaker)
        db.add(models.GameTimeMark(
            session_id=uuid.UUID(table.session_id), game_time="вечер", real_at=NOW - timedelta(hours=1)))
        await db.flush()
        ids, start = [], NOW - timedelta(minutes=30)
        for length in lengths:
            segment = models.TableSegment(
                table_session_id=stand.id, participant_id=speaker.id, file_path=f"table/segments/{uuid.uuid4()}.ogg",
                real_started_at=start, real_ended_at=start + timedelta(seconds=length), status="pending",
            )
            db.add(segment)
            await db.flush()
            path = server.media / segment.file_path
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(b"OggS" + str(segment.id).encode())
            ids.append(str(segment.id))
            start += timedelta(seconds=length)
        await db.commit()
        return stand.id, ids


async def change(model, row_id, **values) -> None:
    async with database() as db:
        row = await db.get(model, uuid.UUID(str(row_id)))
        for key, value in values.items():
            setattr(row, key, value)
        await db.commit()


async def look(model, row_id):
    async with database() as db:
        return await db.get(model, uuid.UUID(str(row_id)))


# ── Доступ ──────────────────────────────────────────────────────────────────


async def test_only_the_token_opens_the_queue(server, worker):
    async with httpx.AsyncClient(base_url=f"{server.http}/internal/ai") as stranger:
        for headers in ({}, {"Authorization": "Bearer чужой".encode()}, {"Authorization": f"Basic {AI_TOKEN}"}):
            for path in ("/segments/claim", "/recaps/claim", f"/segments/{uuid.uuid4()}/result"):
                assert (await stranger.post(path, headers=headers)).status_code == 401
            assert (await stranger.get(f"/segments/{uuid.uuid4()}/audio", headers=headers)).status_code == 401


async def test_server_without_a_token_refuses_everyone(monkeypatch):
    from fastapi import HTTPException

    from app.infrastructure.settings import settings
    from app.routes.ai_worker import require_worker

    monkeypatch.setattr(settings, "ai_worker_token", "")
    with pytest.raises(HTTPException) as refused:
        await require_worker("Bearer ")
    assert refused.value.status_code == 401


# ── Речь ────────────────────────────────────────────────────────────────────


async def test_speech_is_taken_once_and_stored_with_time(server, worker, table):
    stand_id, (first, second) = await record(server, table, 60, 30)
    job = await take(worker, "segments")
    assert job == {"id": first, "duration_ms": 60_000}
    audio = await worker.get(f"/segments/{first}/audio")
    assert audio.content == b"OggS" + first.encode()
    assert (await take(worker, "segments"))["id"] == second
    assert await take(worker, "segments") is None

    await give(worker, "segments", first, phrases=[
        {"start_ms": 1500, "end_ms": 4000, "text": "Вы входите в таверну."},
        {"start_ms": 5000, "end_ms": 6000, "text": "Темно."},
    ])
    assert (await look(models.TableSession, stand_id)).status == "transcribing", "второй кусок ещё в работе"
    await give(worker, "segments", second, phrases=[])
    assert (await look(models.TableSession, stand_id)).status == "ready"
    await give(worker, "segments", first, expect=409, phrases=[{"text": "дубль"}])

    async with database() as db:
        said = (await db.execute(
            select(models.TableUtterance).where(models.TableUtterance.table_session_id == stand_id)
            .order_by(models.TableUtterance.real_started_at))).scalars().all()
    assert [row.text for row in said] == ["Вы входите в таверну.", "Темно."]
    segment = await look(models.TableSegment, first)
    assert said[0].real_started_at - segment.real_started_at == timedelta(milliseconds=1500)
    assert said[0].provider == "gigaam" and said[0].game_time == "вечер"


async def test_speech_of_a_vanished_worker_returns_to_the_queue(server, worker, table):
    _, (segment,) = await record(server, table, 10)
    for attempt in range(3):
        assert (await take(worker, "segments"))["id"] == segment
        assert await take(worker, "segments") is None, "аренда ещё идёт"
        await change(models.TableSegment, segment, claimed_at=NOW - timedelta(minutes=21))
    assert await take(worker, "segments") is None, "три раза пропал — больше не предлагаем"
    assert (await look(models.TableSegment, segment)).status == "error"


async def test_failed_speech_is_retried_after_the_rest(server, worker, table):
    stand_id, (bad, good) = await record(server, table, 10, 10)
    assert (await take(worker, "segments"))["id"] == bad
    await give(worker, "segments", bad, error="битый файл")
    assert (await take(worker, "segments"))["id"] == good
    await give(worker, "segments", good, phrases=[])
    for _ in range(2):
        assert (await take(worker, "segments"))["id"] == bad
        await give(worker, "segments", bad, error="битый файл")
    assert await take(worker, "segments") is None
    row = await look(models.TableSegment, bad)
    assert (row.status, row.error) == ("error", "битый файл")
    assert (await look(models.TableSession, stand_id)).status == "ready", "стол не ждёт безнадёжный кусок"


async def test_stopped_worker_returns_speech_without_a_penalty(server, worker, table):
    _, (segment,) = await record(server, table, 10)
    for _ in range(5):
        assert (await take(worker, "segments"))["id"] == segment
        await give(worker, "segments", segment, release=True)


async def test_result_must_be_one_thing(server, worker, table):
    _, (segment,) = await record(server, table, 10)
    await take(worker, "segments")
    await give(worker, "segments", segment, expect=422)
    await give(worker, "segments", segment, expect=422, phrases=[], error="x")


# ── Отчёт ───────────────────────────────────────────────────────────────────


@pytest.fixture
def builder(monkeypatch, tmp_path):
    """Сборщик PDF: TeX и Telegram подменены, остальное настоящее."""
    from app.infrastructure import rabbitmq

    built: list[str] = []

    def compile_pdf(source: str) -> bytes:
        built.append(source)
        return b"%PDF"

    async def publish(_event):
        return None

    monkeypatch.setattr(reports, "compile_pdf", compile_pdf)
    monkeypatch.setattr(reports, "MEDIA_ROOT", tmp_path)
    monkeypatch.setattr(rabbitmq, "publish_bot_event", publish)
    monkeypatch.setattr(reports.settings, "ai_worker_token", AI_TOKEN)
    return built


async def step(report_id, *, later: timedelta = timedelta()) -> str:
    async with database() as db:
        report = await db.get(models.GameReport, uuid.UUID(str(report_id)))
        status = await reports.advance(db, report, now=datetime.now(timezone.utc) + later)
        await db.commit()
        assert status != "error", report.error
        return status


async def finished_game(table) -> str:
    """Игра с одной записью в журнале закончена, отчёт заказан самим завершением."""
    async with database() as db:
        db.add(models.SessionLogRow(id=uuid.uuid4(), session_id=uuid.UUID(table.session_id), body={
            "log_type": "action_text", "user_id": table.gm.id, "dt": datetime.now(timezone.utc).isoformat(), "text": "Партия входит в лагерь"}))
        await db.commit()
    await table.finish()
    async with database() as db:
        return str((await db.execute(select(models.GameReport.id).where(
            models.GameReport.game_session_id == uuid.UUID(table.session_id)))).scalar_one())


async def test_report_waits_for_speech_then_for_the_recap(server, worker, table, builder):
    _, (segment,) = await record(server, table, 10)
    report = await finished_game(table)
    assert await step(report) == "waiting"
    assert await take(worker, "recaps") is None, "пересказывать рано: речь не распознана"

    await take(worker, "segments")
    await give(worker, "segments", segment, phrases=[{"start_ms": 0, "end_ms": 900, "text": "Орк падает."}])
    assert await step(report) == "recap"
    assert await step(report) == "recap"

    job = await take(worker, "recaps")
    assert job["report_id"] == report and "летописец" in job["system"]
    assert "Мастер: Орк падает." in job["source"] and "Партия входит в лагерь" in job["source"]
    assert await take(worker, "recaps") is None
    await give(worker, "recaps", report, text="Герои взяли лагерь.")
    await give(worker, "recaps", report, expect=409, text="дубль")
    assert await step(report) == "sent"
    assert "Герои взяли лагерь." in builder[0] and "Орк падает." in builder[0]


async def test_report_does_not_wait_forever(server, worker, table, builder):
    await record(server, table, 10)
    report = await finished_game(table)
    assert await step(report, later=timedelta(hours=23)) == "waiting"
    assert await step(report, later=timedelta(hours=25)) == "sent"
    assert "Партия входит в лагерь" in builder[0]


async def test_recap_that_never_works_is_skipped(server, worker, table, builder):
    report = await finished_game(table)
    assert await step(report) == "recap"
    for _ in range(3):
        assert (await take(worker, "recaps"))["report_id"] == report
        assert await step(report) == "recap"
        await give(worker, "recaps", report, error="модель упала")
    assert await take(worker, "recaps") is None
    assert await step(report) == "sent"


async def test_recap_of_a_vanished_worker_is_offered_again(server, worker, table, builder):
    report = await finished_game(table)
    await step(report)
    await take(worker, "recaps")
    await change(models.GameReport, report, recap_claimed_at=NOW - timedelta(minutes=31))
    assert (await take(worker, "recaps"))["report_id"] == report


async def test_master_builds_now_and_rebuilds_with_a_new_recap(server, worker, table, builder):
    await record(server, table, 10)
    report = await finished_game(table)
    assert await step(report) == "waiting"
    path = f"/sessions/{table.session_id}/report"
    await table.gm.post(f"{path}?now=1")
    assert await step(report) == "sent", "речь не распознана, но мастер не ждёт"

    await worker.post("/segments/claim")
    state = await table.gm.get(path)
    assert datetime.fromisoformat(state["worker_seen_at"]) > NOW - timedelta(minutes=1)
    (segment,) = [row.id for row in await segments_of(table)]
    await give(worker, "segments", str(segment), phrases=[{"text": "Позже."}])
    await change(models.GameReport, report, recap="Старый пересказ.")
    await table.gm.post(path)
    assert await step(report) == "recap", "пересказ пишется заново"
    assert "Позже." in (await take(worker, "recaps"))["source"]


async def segments_of(table) -> list:
    async with database() as db:
        return list((await db.execute(
            select(models.TableSegment).join(
                models.TableSession, models.TableSession.id == models.TableSegment.table_session_id
            ).where(models.TableSession.game_session_id == uuid.UUID(table.session_id)))).scalars())


async def test_server_without_a_worker_builds_at_once(server, worker, table, builder, monkeypatch):
    monkeypatch.setattr(reports.settings, "ai_worker_token", "")
    await record(server, table, 10)
    report = await finished_game(table)
    assert await step(report) == "sent"
