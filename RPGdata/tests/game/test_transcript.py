"""Итоги игры целиком: настоящие ядро, transcript, RabbitMQ и XeLaTeX. Подменены только люди и помощник.

Шаги, повторы и сбои сборки проверяют тесты самого сервиса: go/internal/transcript.
"""

from __future__ import annotations

import io
import json
import uuid
import zipfile
from datetime import datetime, timedelta, timezone

import aio_pika
import asyncpg
import httpx
import pytest
import pytest_asyncio
from stand import TEST_DB, TRANSCRIPT_URL, Person, eventually, pg_dsn
from test_auth import service_token

pytestmark = pytest.mark.asyncio


class Service:
    """Сервис стола или помощник: ходит в transcript со своим токеном."""

    def __init__(self, headers: dict[str, str]) -> None:
        self.http = httpx.AsyncClient(base_url=TRANSCRIPT_URL, headers=headers, timeout=30)

    async def ask(self, method: str, path: str, expect: int = 200, **kwargs):
        done = await self.http.request(method, path, **kwargs)
        assert done.status_code == expect, f"{method} {path}: {done.status_code} {done.text}"
        return done.json() if done.headers["content-type"].startswith("application/json") else done.content


@pytest_asyncio.fixture
async def bridge(server):
    service = Service(await service_token(server, "table-bridge", "dev-table-bridge"))
    yield service
    await service.http.aclose()


@pytest_asyncio.fixture
async def helper(server):
    service = Service(await service_token(server, "ai-helper", "dev-ai-worker"))
    yield service
    await service.http.aclose()


async def sql(query: str, *args):
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        return await conn.fetch(query, *args)
    finally:
        await conn.close()


def iso(moment: datetime) -> str:
    return moment.isoformat().replace("+00:00", "Z")


async def record(bridge, table, *, status: str = "ready") -> tuple[str, str, str]:
    """Заход, в котором игрок за Брана наговорил минуту."""
    run, person, segment = str(uuid.uuid4()), str(uuid.uuid4()), str(uuid.uuid4())
    start = datetime.now(timezone.utc) - timedelta(seconds=1)
    body = {
        "label": f"session:{table.session_id}", "room_url": "https://peregovorka.mos.ru/room/x", "status": "live",
        "created_at": iso(start), "segments_waiting": 1, "music": [],
        "participants": [{"id": person, "jitsi_id": "j1", "display_name": "Первый", "bind": f"character:{table.hero('Бран')}"}],
    }
    await bridge.ask("PUT", f"/runs/{run}", json=body)
    await bridge.ask("PUT", f"/runs/{run}/segments/{segment}", content=b"OggS", params={
        "participant_id": person, "started_at": iso(start), "ended_at": iso(start + timedelta(minutes=1))})
    await bridge.ask("PUT", f"/runs/{run}", json={**body, "status": status, "segments_waiting": 0})
    return run, person, segment


async def report_is(table, *statuses: str, timeout: float = 20) -> dict:
    async def ready():
        state = await table.gm.get(f"/sessions/{table.session_id}/report")
        assert state["status"] != "error" or "error" in statuses, state["error"]
        return state if state["status"] in statuses else None

    return await eventually(ready, timeout=timeout, step=0.1, what=f"итоги {statuses}")


async def letter_about(server, build_of: str) -> dict | None:
    """Письмо боту об этой игре. Остальные письма в очереди не трогаем."""
    connection = await aio_pika.connect(server.rabbit_url)
    async with connection:
        channel = await connection.channel()
        queue = await channel.declare_queue("bot.reports", durable=True)
        while message := await queue.get(fail=False):
            body = json.loads(message.body)
            await message.ack()
            if body["caption"].startswith(build_of):
                return body
    return None


async def test_game_becomes_a_pdf(server, table, bridge, helper):
    await sql("INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, $3, 'вечер')",
              uuid.uuid4(), uuid.UUID(table.session_id), datetime.now(timezone.utc) - timedelta(hours=1))
    _, person, segment = await record(bridge, table)
    (run,) = await table.gm.get(f"/sessions/{table.session_id}/table/runs")
    assert run["status"] == "transcribing" and run["stats"]["bytes"] == 4
    assert [(row["id"], row["bind_label"]) for row in run["participants"]] == [(person, "Бран")]

    assert (await table.gm.get(f"/sessions/{table.session_id}/report"))["status"] is None
    await table.finish()
    assert (await report_is(table, "waiting"))["has_pdf"] is False

    while (job := await helper.ask("POST", "/helper/segments/claim"))["id"] != segment:
        await helper.ask("POST", f"/helper/segments/{job['id']}/result", json={"phrases": []})
    assert await helper.ask("GET", f"/helper/segments/{segment}/audio") == b"OggS"
    await helper.ask("POST", f"/helper/segments/{segment}/result", json={
        "phrases": [{"start_ms": 0, "end_ms": 900, "text": "Я бью гоблина, 100% & точка!"}]})
    assert (await report_is(table, "recap"))["worker_seen_at"]
    while (job := await helper.ask("POST", "/helper/recaps/claim"))["id"] != table.session_id:
        await helper.ask("POST", f"/helper/recaps/{job['id']}/result", json={"text": "Чужая игра."})
    assert "Бран: Я бью гоблина, 100% & точка!" in job["source"]
    await helper.ask("POST", f"/helper/recaps/{table.session_id}/result", json={"text": "Бран победил."})

    state = await report_is(table, "ready", timeout=120)
    assert state["has_pdf"]
    path = f"/sessions/{table.session_id}/report.pdf"
    for reader in (table.gm, table.p1):
        pdf = await reader.http.get(path)
        assert pdf.status_code == 200 and pdf.content.startswith(b"%PDF") and len(pdf.content) > 5000
        assert "filename*=UTF-8''" in pdf.headers["content-disposition"]
    stranger = await Person(server, f"Чужой {uuid.uuid4().hex[:8]}").sign_up(master=True)
    assert (await stranger.http.get(path)).status_code == 403
    assert (await stranger.http.get(f"/sessions/{table.session_id}/table/runs")).status_code == 403
    await stranger.close()

    (run,) = await table.gm.get(f"/sessions/{table.session_id}/table/runs")
    assert run["status"] == "ready"
    assert [(row["text"], row["game_time"]) for row in run["utterances"]] == [("Я бью гоблина, 100% & точка!", "вечер")]
    scenario, = [row["scenario_id"] for row in await sql("SELECT scenario_id FROM game_session WHERE id = $1", uuid.UUID(table.session_id))]
    archive = await table.gm.get(f"/scenarios/{scenario}/table-archive")
    assert [row["runs"] for row in archive["approaches"] if row["id"] == table.session_id] == [[run]]

    draft = await table.gm.post(f"/sessions/{table.session_id}/table/recap")
    assert "Я бью гоблина" in draft["text"]
    (run,) = await table.gm.get(f"/sessions/{table.session_id}/table/runs")
    assert run["recap"]["id"] == draft["id"]

    pack = await table.gm.http.get(f"/scenarios/{scenario}/approaches/{table.session_id}/pack")
    folder = zipfile.ZipFile(io.BytesIO(pack.content))
    assert "Первый — Бран [вечер]: Я бью гоблина" in folder.read("runs/01/transcript.md").decode()
    (voice,) = [name for name in folder.namelist() if name.endswith(".ogg")]
    assert folder.read(voice) == b"OggS"


async def test_bot_is_called_once_to_the_group(server, table):
    title = f"Вечер {uuid.uuid4().hex[:8]}"
    await sql("UPDATE game_session SET telegram_chat_id = -100500, telegram_thread_id = 7, name = $2 WHERE id = $1",
              uuid.UUID(table.session_id), title)
    await sql("INSERT INTO session_log_line (id, session_id, body, created_at) VALUES ($1, $2, $3, now())", uuid.uuid4(), uuid.UUID(table.session_id), json.dumps(
        {"log_type": "action_text", "dt": iso(datetime.now(timezone.utc)), "user_id": table.gm.id, "text": "Лагерь"}))
    await table.finish()
    await report_is(table, "recap")
    await table.gm.post(f"/sessions/{table.session_id}/report?now=1")
    await report_is(table, "ready", timeout=120)
    letter = await eventually(lambda: letter_about(server, f"Итоги игры «{title}»"), what="письмо боту")
    assert (letter["chat_id"], letter["thread_id"]) == (-100500, 7) and letter["file_name"].startswith(title)
    assert await letter_about(server, f"Итоги игры «{title}»") is None, "второго письма быть не должно"

    bot = Service(await service_token(server, "telegram-bot", "dev-auth-bot"))
    place = f"/builds/{letter['build']}"
    assert (await bot.ask("GET", f"{place}/report.pdf")).startswith(b"%PDF")
    assert (await bot.ask("PUT", f"{place}/deliveries/-100500"))["send"] is True
    await bot.ask("POST", f"{place}/sent")
    await bot.http.aclose()
    assert (await report_is(table, "sent"))["sent_at"]


async def test_interrupted_and_deleted_games_keep_no_recording(table, bridge):
    run, person, segment = await record(bridge, table, status="live")
    await table.gm.post(f"/session/{table.session_id}/finish", {"forced": True})
    path = f"/sessions/{table.session_id}/table/runs"
    await eventually(lambda: _empty(table, path), what="запись стёрта")
    body = {"label": f"session:{table.session_id}", "room_url": "x", "status": "ready", "created_at": "2026-12-16T18:00:00Z"}
    await bridge.ask("PUT", f"/runs/{run}", 410, json=body)

    # Игру удалили мимо кода, каскадом: об этом скажет база.
    gone = uuid.uuid4()
    await sql("INSERT INTO game_session (id, status) VALUES ($1, 'finished_ok')", gone)
    body["label"] = f"session:{gone}"
    other = str(uuid.uuid4())
    await bridge.ask("PUT", f"/runs/{other}", json=body)
    await sql("DELETE FROM game_session WHERE id = $1", gone)

    async def refused() -> bool:
        return (await bridge.http.put(f"/runs/{other}", json=body)).status_code == 410

    await eventually(refused, timeout=10, step=0.1, what="запись удалённой игры не принимают")


async def _empty(table, path: str) -> bool:
    return await table.gm.get(path) == []
