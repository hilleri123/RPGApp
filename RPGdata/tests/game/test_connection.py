"""Связь рвётся, вкладка возвращается, приложение перезапускается — игра цела."""

from __future__ import annotations

import asyncio
import json

import pytest
from stand import eventually
from world import comparable, difference

pytestmark = pytest.mark.asyncio


async def _play(table):
    village, forest = await table.open_scene("Деревня"), await table.open_scene("Лес")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=village, character_id=table.hero(hero))
    await table.m.act("make_element_public", scene_id=village, npc_id=table.npc("Староста"), public=True)
    await table.m.act("wallet_adjust", character_id=table.hero("Бран"), currency="coin", amount=10)
    await table.a.act("run_scene_action", scene_id=village, action_key="common.free_dice_roll")
    await table.settle()
    return village, forest


async def test_player_misses_nothing_while_away(table):
    village, forest = await _play(table)
    await table.a.close()
    await table.m.act("move_character_to_scene", scene_id=forest, character_id=table.hero("Бран"))
    await table.m.act("make_element_public", scene_id=forest, npc_id=table.npc("Гоблин"), public=True)
    table.a = table.seats[1] = await table.p1.sit(table.session_id, "player")
    await table.settle()
    assert table.a.one("scene", village) is None
    assert table.npc("Гоблин") in table.a.scene(forest)["public"]["npc_ids"]
    assert table.a.all("action"), "начатый ход ждёт вернувшегося игрока"


async def test_resent_action_is_applied_once(table):
    await _play(table)
    body = {"character_id": table.hero("Бран"), "currency": "coin", "amount": 7}
    first = await table.m.ack(await table.m.send("wallet_adjust", msg_id="same", **body))
    assert first["ok"] and not first["duplicate"]
    await table.m.close()
    table.m = table.seats[0] = await table.gm.sit(table.session_id, "master")
    again = await table.m.ack(await table.m.send("wallet_adjust", msg_id="same", **body))
    assert again["duplicate"]
    await table.settle()
    purse = next(w for w in table.a.all("wallet") if w["character_id"] == table.hero("Бран"))
    assert purse["balances"] == {"coin": 17}


async def test_bad_message_does_not_drop_the_socket(table):
    for text in ({"msg_type": "нет такого"}, {"msg_type": "add_scene", "location_id": "мусор"}, {}):
        msg = f"bad-{len(text)}-{text.get('msg_type')}"
        await table.m.ws.send(json.dumps({"user_role": "master", "client_msg_id": msg, **text}))
        assert not (await table.m.ack(msg))["ok"]
    await table.open_scene("Деревня")
    assert not table.m.closed_by_server


async def test_restart_keeps_the_game(table):
    await _play(table)
    before = [comparable(seat.objects) for seat in table.seats]
    shell = table.m.init
    await table.stand_up()
    await asyncio.to_thread(table.server.stop)
    await asyncio.to_thread(table.server.start)
    await table.sit_down()
    for seat, old in zip(table.seats, before):
        new = comparable(seat.objects)
        assert new == old, difference(old, new)
    for name in ("players", "settings", "timeline", "dispatches"):
        assert table.m.init[name] == shell[name]
    await table.open_scene("Пещера")
    await table.settle()


async def test_second_tab_gets_the_same(table):
    village, forest = await _play(table)
    tab = await table.p1.sit(table.session_id, "player")
    await table.m.act("move_character_to_scene", scene_id=forest, character_id=table.hero("Бран"))
    for seat in (table.a, tab):
        await eventually(lambda s=seat: s.one("scene", forest) and not s.one("scene", village), what="обе вкладки в лесу")
    await tab.close()
    await table.m.act("move_character_to_scene", scene_id=village, character_id=table.hero("Бран"))
    await eventually(lambda: table.a.one("scene", village), what="первая вкладка живёт после закрытия второй")


async def test_scene_tabs_keep_their_order(table):
    """Вкладки сцен у мастера не переставляются после перезагрузки страницы."""
    for place in ("Пещера", "Деревня", "Лес", "Деревня", "Лес"):
        await table.open_scene(place)
    order = [scene["id"] for scene in table.m.all("scene")]
    for _ in range(3):
        await table.m.close()
        table.m = table.seats[0] = await table.gm.sit(table.session_id, "master")
        assert [scene["id"] for scene in table.m.all("scene")] == order
