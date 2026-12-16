"""Сервис стола глазами ядра: пропуск мастеру и что с комнатой. Запись сдаётся в transcript."""

from __future__ import annotations

import uuid

import httpx
import jwt
import pytest
import pytest_asyncio
from stand import eventually
from test_auth import service_token

pytestmark = pytest.mark.asyncio

ROOM = "https://peregovorka.mos.ru/room/testroom"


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
