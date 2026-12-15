"""Игра из лобби, где уже вставлена ссылка на Переговорку."""

from __future__ import annotations

import pytest
import pytest_asyncio
import world

pytestmark = pytest.mark.asyncio

ROOM = "https://peregovorka.mos.ru/room/testroom"


@pytest_asyncio.fixture
async def stand(server):
    table = world.Table(server)
    try:
        yield await table.gather()
    finally:
        await table.close()


async def _check(table) -> None:
    run = await table.gm.get(f"/sessions/{table.session_id}/table")
    assert run["room_url"] == ROOM and run["auto_connect"] and run["music_enabled"]
    assert run["status"] == "joining", "бот заходит в комнату сам"
    live = await table.gm.get("/session")
    assert table.session_id in {row["id"] for row in live}, "игра жива, а не закрыта как потерянная"
    assert table.m.init["audio_player"]["via"] == "jitsi", "музыка сразу идёт в комнату"


async def test_the_game_opens_when_the_lobby_has_a_room_link(stand):
    await stand.start(room=ROOM)
    await _check(stand)
    launched = stand.launched_id
    await stand.finish()
    await stand.start(launched_id=launched, room=ROOM)
    await _check(stand)


async def test_switching_music_mid_game_keeps_the_game(stand):
    await stand.start()
    done = await stand.gm.http.put(f"/sessions/{stand.session_id}/table", json={"room_url": ROOM})
    assert done.status_code == 200, done.text
    for enabled in (True, False, True):
        done = await stand.gm.http.post(
            f"/sessions/{stand.session_id}/table/music", json={"enabled": enabled})
        assert done.status_code == 200, done.text
        live = await stand.gm.get("/session")
        assert stand.session_id in {row["id"] for row in live}
    runs = await stand.gm.get("/launched-scenarios")
    mine = next(r for r in runs if r["id"] == stand.launched_id)
    assert mine["active_approach_session_id"] == stand.session_id
