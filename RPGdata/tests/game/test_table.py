"""Сервис стола глазами ядра: пропуск мастеру, что с комнатой, приём записи."""

from __future__ import annotations

import hashlib
import uuid

import httpx
import jwt
import pytest
import pytest_asyncio
from stand import eventually
from test_auth import service_token

pytestmark = pytest.mark.asyncio

ROOM = "https://peregovorka.mos.ru/room/testroom"
START, END = "2026-12-16T18:00:00Z", "2026-12-16T18:03:00Z"


@pytest_asyncio.fixture
async def bridge(server):
    """Сервис стола: ходит в ядро со своим токеном."""
    headers = await service_token(server, "table-bridge", "dev-table-bridge")
    async with httpx.AsyncClient(base_url=f"{server.http}/internal/tables", headers=headers, timeout=30) as http:
        yield http


async def state_of(bridge, label: str, *, music: bool = False, url: str = ROOM) -> dict:
    done = await bridge.post("/state", json={"rooms": {label: {"music": music, "room_url": url, "password": "п"}}})
    assert done.status_code == 200, done.text
    return done.json()[label]


def run_of(table, *people: dict, status: str = "live", waiting: int = 0, **more) -> dict:
    return {"label": f"session:{table.session_id}", "room_url": ROOM, "status": status, "created_at": START,
            "joined_at": START, "left_at": END if status == "ready" else None, "segments_waiting": waiting, "participants": list(people), **more}


def person(name: str, bind: str = "") -> dict:
    return {"id": str(uuid.uuid4()), "jitsi_id": uuid.uuid4().hex[:8], "display_name": name, "bind": bind}


async def put_run(bridge, run_id: str, run: dict, expect: int = 200) -> None:
    done = await bridge.put(f"/runs/{run_id}", json=run)
    assert done.status_code == expect, done.text


async def put_segment(bridge, run_id: str, who: str, data: bytes, *, segment: str = "", expect: int = 200) -> str:
    segment = segment or str(uuid.uuid4())
    done = await bridge.put(f"/runs/{run_id}/segments/{segment}", content=data, params={
        "participant_id": who, "started_at": START, "ended_at": END})
    assert done.status_code == expect, done.text
    if expect == 200:
        assert done.json()["sha256"] == hashlib.sha256(data).hexdigest()
    return segment


# ── Пропуск ─────────────────────────────────────────────────────────────────


async def test_only_the_master_of_the_game_gets_a_ticket(server, table):
    path = f"/sessions/{table.session_id}/table/ticket"
    done = await table.gm.http.post(path)
    assert done.status_code == 200, done.text
    ticket = done.json()
    assert ticket["url"] == "/table" and ticket["expires_in"] == 900
    claims = jwt.decode(ticket["token"], options={"verify_signature": False})
    assert claims["room"] == f"session:{table.session_id}" and claims["keep"] is True

    # Пропуск открывает комнату, а не учётную запись.
    async with httpx.AsyncClient(base_url=server.http, cookies={"access_token": ticket["token"]}) as http:
        assert (await http.get("/auth/me")).status_code == 401
    assert (await table.p1.http.post(path)).status_code == 403

    from stand import Person
    other = await Person(server, f"Чужой {uuid.uuid4().hex[:8]}").sign_up(master=True)
    assert (await other.http.post(path)).status_code == 403
    lobby = (await other.post("/lobby", {"name": "Своё", "max_players": 4}))["id"]
    assert (await table.gm.http.post(f"/lobbies/{lobby}/table/ticket")).status_code == 403
    mine = await other.http.post(f"/lobbies/{lobby}/table/ticket")
    claims = jwt.decode(mine.json()["token"], options={"verify_signature": False})
    assert claims["room"] == f"lobby:{lobby}" and not claims.get("keep"), "запись в лобби только для проверки"
    await other.close()

    await table.finish()
    assert (await table.gm.http.post(path)).status_code == 409


# ── Что с комнатой ──────────────────────────────────────────────────────────


async def test_lobby_shows_the_room_and_becomes_a_game(bridge, table):
    # Из этого лобби игра уже выросла: комната переезжает вслед за ней.
    assert await state_of(bridge, f"lobby:{table.lobby_id}") == {
        "state": "moved", "moved_to": f"session:{table.session_id}"}
    assert (await state_of(bridge, f"session:{table.session_id}"))["state"] == "open"
    assert (await state_of(bridge, f"session:{uuid.uuid4()}"))["state"] == "closed"
    assert (await state_of(bridge, f"lobby:{uuid.uuid4()}"))["state"] == "closed"

    lobby = (await table.gm.post("/lobby", {"name": "Новый вечер", "max_players": 4}))["id"]
    guest = await table.p1.lobby(lobby, "user")
    gm = await table.gm.lobby(lobby, "master")
    assert (await state_of(bridge, f"lobby:{lobby}"))["state"] == "open"
    await eventually(lambda: gm.state.get("jitsi_room_url") == ROOM, what="ссылка видна в лобби")
    await gm.close()
    await guest.close()

    await table.finish()
    assert (await state_of(bridge, f"session:{table.session_id}"))["state"] == "closed"


async def test_one_broken_label_does_not_silence_the_rest(bridge):
    good = f"session:{uuid.uuid4()}"
    done = await bridge.post("/state", json={"rooms": {"session:криво": {}, good: {}}})
    assert done.status_code == 200 and done.json() == {good: {"state": "closed"}}


async def test_music_moves_to_the_room_and_back(bridge, table):
    via = lambda: table.a.init["audio_player"].get("via")  # noqa: E731
    label = f"session:{table.session_id}"
    for heard, where in ((True, "jitsi"), (False, "web"), (True, "jitsi")):
        assert (await state_of(bridge, label, music=heard))["state"] == "open"
        await eventually(lambda: via() == where, what=f"музыка в {where}")
    live = await table.gm.get("/session")
    assert table.session_id in {row["id"] for row in live}, "игра жива"


# ── Приём записи ────────────────────────────────────────────────────────────


async def test_recording_arrives_once_however_often_it_is_sent(server, bridge, table):
    run_id, hero = str(uuid.uuid4()), table.hero("Бран")
    master, player, ghost = person("Ведущий", "master"), person("Первый", f"character:{hero}"), person("ssrc-1")
    track = {"id": str(uuid.uuid4()), "path": "audio/theme.mp3", "started_at": START, "ended_at": END}
    await put_segment(bridge, run_id, master["id"], b"OggS", expect=410)  # о заходе ядро ещё не слышало
    for _ in range(2):
        await put_run(bridge, run_id, run_of(table, master, player, ghost, waiting=2, music=[track]))
    await put_segment(bridge, run_id, str(uuid.uuid4()), b"OggS", expect=409)

    voice = b"OggS" + bytes(range(256)) * 400
    segment = await put_segment(bridge, run_id, master["id"], voice)
    await put_segment(bridge, run_id, master["id"], voice, segment=segment)
    # Безымянный голос оказался первым игроком: сервис его больше не присылает.
    player["bind"] = "observer:abc"
    await put_run(bridge, run_id, run_of(table, player, status="ready", waiting=1, music=[track]))

    (run,) = await table.gm.get(f"/sessions/{table.session_id}/table/runs")
    people = {row["display_name"]: row for row in run["participants"]}
    assert set(people) == {"Ведущий", "Первый"}, "чья запись уже есть, тот остаётся"
    assert people["Ведущий"]["bind"] == "master" and people["Первый"]["bind"] == "observer:abc"
    assert run["status"] == "stopping", "часть записи ещё не доехала"
    assert run["stats"]["bytes"] == len(voice) and len(run["music"]) == 1
    assert (server.media / f"table/segments/{segment}.ogg").read_bytes() == voice

    player["bind"] = f"character:{hero}"
    await put_run(bridge, run_id, run_of(table, player, status="ready", waiting=0, music=[track]))
    (run,) = await table.gm.get(f"/sessions/{table.session_id}/table/runs")
    assert run["status"] == "transcribing", "всё доехало, осталось распознать"
    assert {row["bind_label"] for row in run["participants"]} == {"Мастер", "Бран"}


async def test_finished_game_waits_for_the_tail_of_the_recording(bridge, table):
    from sqlalchemy import select
    from test_ai_worker import database

    from app import models
    from app.services.ai_jobs import store_phrases
    from app.services.game_report import speech_pending

    async def pending() -> bool:
        async with database() as db:
            return await speech_pending(db, uuid.UUID(table.session_id))

    run_id, master = str(uuid.uuid4()), person("Ведущий", "master")
    await put_run(bridge, run_id, run_of(table, master))
    await table.finish()
    assert await pending(), "бот ещё не сдал запись"
    await put_run(bridge, run_id, run_of(table, master, status="ready", waiting=1))
    assert await pending()

    async def recognise() -> None:
        async with database() as db:
            for row in (await db.execute(select(models.TableSegment).where(
                    models.TableSegment.table_session_id == uuid.UUID(run_id)))).scalars().all():
                if row.status == "pending":
                    row.status = "transcribing"
                    await db.commit()
                    await store_phrases(db, row.id, [], "тест")

    await put_segment(bridge, run_id, master["id"], b"OggS1")
    await put_run(bridge, run_id, run_of(table, master, status="ready", waiting=1))
    await recognise()
    assert await pending(), "распознано всё, что приехало, но хвост ещё в пути"
    await put_segment(bridge, run_id, master["id"], b"OggS2")
    await put_run(bridge, run_id, run_of(table, master, status="ready"))
    assert await pending(), "речь ещё не распознана"
    await recognise()
    assert not await pending()


async def test_interrupted_game_keeps_no_recording(server, bridge, table):
    run_id, master = str(uuid.uuid4()), person("Ведущий", "master")
    await put_run(bridge, run_id, run_of(table, master))
    segment = await put_segment(bridge, run_id, master["id"], b"OggS1")
    await table.gm.post(f"/session/{table.session_id}/finish", {"forced": True})
    assert not (server.media / f"table/segments/{segment}.ogg").exists()
    await put_run(bridge, run_id, run_of(table, master, status="ready"), expect=410)
    await put_segment(bridge, run_id, master["id"], b"OggS2", expect=410)
    assert await table.gm.get(f"/sessions/{table.session_id}/table/runs") == []
