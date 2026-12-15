"""Игра целиком: подготовка, вечер, завершение и второй вечер по тому же сценарию."""

from __future__ import annotations

import json
from collections import Counter

import pytest
from stand import eventually
from world import add_item, add_npc, add_place, comparable, difference

pytestmark = pytest.mark.asyncio


def _names(table, *kinds: str) -> Counter:
    return Counter((kind, body["name"]) for kind in kinds for body in table.m.all(kind))


def _bag(table, hero: str) -> list[str]:
    return sorted(i["name"] for i in table.m.one("player_character", table.hero(hero))["owned_items"])


async def test_two_evenings(table):
    bran = table.hero("Бран")
    village = await table.open_scene("Деревня")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=village, character_id=table.hero(hero))
    await table.m.act("wallet_adjust", character_id=bran, currency="coin", amount=25)
    await table.m.act("move_item", item_id=table.item("Факел"), to_character_id=bran)
    await table.m.act("make_npc_dead", npc_id=table.npc("Гоблин"), is_dead=True)
    made = await add_npc(table.gm, table.launched_id, "Трактирщик")
    await eventually(lambda: table.m.one("npc", made), what="НПС, созданный посреди игры")
    await table.settle()

    kinds = ("npc", "location", "player_character")
    names, launched = _names(table, *kinds), table.launched_id
    await table.finish()

    prep = await table.gm.get(f"/scenarios/{table.prep.id}/npcs")
    assert "Трактирщик" not in {n["name"] for n in prep}, "игра не меняет заготовку"
    assert all("dead" not in (n.get("tags") or []) for n in prep)

    await table.start(launched_id=launched)
    assert table.launched_id == launched, "второй вечер идёт по той же копии"
    assert _names(table, *kinds) == names, "второй вечер не плодит и не теряет объекты"
    assert table.hero("Бран") == bran, "персонаж тот же, а не новый слепок"
    assert _bag(table, "Бран") == ["Меч", "Факел"]
    assert "dead" in table.m.one("npc", table.npc("Гоблин"))["tags"]
    purse = next(w for w in table.a.all("wallet") if w["character_id"] == bran)
    assert purse["balances"] == {"coin": 25}
    assert table.a.init["self_player"]["character_id"] == bran


async def test_master_edits_world_during_the_game(table):
    """Правки из диалогов идут через HTTP и доходят до стола без перезагрузки."""
    village = await table.open_scene("Деревня")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=village, character_id=table.hero(hero))
    base, gm = f"/scenarios/{table.launched_id}", table.gm
    common = {"description_for_master": "тайна", "description_for_players": "", "force": True, "data": {}}

    async def put(path: str, body: dict) -> None:
        done = await gm.http.put(base + path, data={"data": json.dumps({**common, **body})})
        assert done.status_code == 200, done.text

    npc = await add_npc(gm, table.launched_id, "Стражник")
    item = await add_item(gm, table.launched_id, "Ключ")
    place = await add_place(gm, table.launched_id, "Погреб", parent=table.place("Деревня"))
    note = (await gm.post(f"{base}/notes", {"name": "Намёк", "text": "под полом", "tags": []}))["id"]
    for kind, oid in (("npc", npc), ("game_item", item), ("location", place), ("note", note)):
        await eventually(lambda k=kind, o=oid: table.m.one(k, o), what=f"{kind} появился у мастера")

    await table.m.act("make_element_public", scene_id=village, npc_id=npc, public=True)
    await eventually(lambda: table.a.one("npc", npc), what="стражник у игрока")
    await put(f"/npcs/{npc}", {"name": "Капитан", "data": {"hp": 3, "max_hp": 6}})
    await eventually(lambda: table.a.one("npc", npc)["name"] == "Капитан", what="новое имя у игрока")
    await eventually(lambda: table.m.one("npc", npc)["data"]["hp"] == 3, what="здоровье у мастера")
    await put(f"/items/{item}", {"name": "Ржавый ключ"})
    await eventually(lambda: table.m.one("game_item", item)["name"] == "Ржавый ключ", what="новое имя предмета")

    cellar = await table.open_scene("Погреб")
    for path, why in ((f"/locations/{place}", "открыта сцена"), (f"/locations/{table.place('Лес')}", "скопированный"),
                      (f"/characters/{table.hero('Бран')}", "")):
        refused = await gm.http.delete(base + path)
        assert refused.status_code == 400 and why in refused.text, refused.text
    await table.m.act("del_scene", scene_id=cellar)
    await table.m.act("move_to_scene", scene_id=village, item_id=item)
    for path, kind, oid in ((f"/locations/{place}", "location", place), (f"/npcs/{npc}", "npc", npc), (f"/items/{item}", "game_item", item),
                            (f"/notes/{note}", "note", note)):
        done = await gm.http.delete(base + path)
        assert done.status_code < 300, done.text
        for seat in table.seats:
            await eventually(lambda s=seat, k=kind, o=oid: s.one(k, o) is None, what=f"{kind} удалён: {seat.role}")
    await table.settle()


async def test_unfinished_roll_survives_transition(table):
    """Переход посреди хода: ход остаётся у игрока и доводится до конца."""
    village, forest = await table.open_scene("Деревня"), await table.open_scene("Лес")
    bran = table.hero("Бран")
    await table.m.act("move_character_to_scene", scene_id=village, character_id=bran)
    await eventually(lambda: table.a.one("scene", village), what="игрок в деревне")
    await table.a.act("run_scene_action", scene_id=village, action_key="common.free_dice_roll")
    roll = (await eventually(lambda: table.a.all("action"), what="ход начат"))[0]["id"]
    await table.a.act("patch_action_step", action_id=roll, input={"declaration": "прыжок", "expression": "2d6"})

    await table.m.act("move_character_to_scene", scene_id=forest, character_id=bran)
    await eventually(lambda: table.a.one("scene", forest), what="игрок в лесу")
    await table.settle()
    context = table.a.one("action", roll)["workflow"]["context"]
    assert (context["declaration"], context["expression"]) == ("прыжок", "2d6")

    for step in ({}, {"roll_seed": "seed"}, {}):
        await table.a.act("submit_action_step", action_id=roll, input=step)
    await eventually(lambda: table.a.one("action", roll)["status"] == "completed", what="ход завершён")


async def test_unfinished_roll_survives_collapse(table):
    forest = await table.open_scene("Лес")
    await table.m.act("scene_expand", scene_id=forest)
    cave = await eventually(lambda: next(
        (s["id"] for s in table.m.all("scene") if s["parent_scene_id"] == forest), None), what="подсцена")
    await table.m.act("move_character_to_scene", scene_id=cave, character_id=table.hero("Бран"))
    await eventually(lambda: table.a.one("scene", cave), what="игрок в пещере")
    await table.a.act("run_scene_action", scene_id=cave, action_key="common.free_dice_roll")
    roll = (await eventually(lambda: table.a.all("action"), what="ход начат"))[0]["id"]
    await table.m.act("scene_collapse", scene_id=forest)
    await eventually(lambda: table.a.one("action", roll)["scene_id"] == forest, what="ход перешёл в лес")
    for step in ({"expression": "1d6"}, {"roll_seed": "seed"}, {}):
        await table.a.act("submit_action_step", action_id=roll, input=step)
    await eventually(lambda: table.a.one("action", roll)["status"] == "completed", what="ход завершён")


async def test_deleting_expanded_scene_keeps_heroes_reachable(table):
    forest = await table.open_scene("Лес")
    await table.m.act("scene_expand", scene_id=forest)
    cave = await eventually(lambda: next(
        (s["id"] for s in table.m.all("scene") if s["parent_scene_id"] == forest), None), what="подсцена")
    await table.m.act("move_character_to_scene", scene_id=cave, character_id=table.hero("Бран"))
    await table.m.act("del_scene", scene_id=forest)
    await table.settle()
    scene = table.m.scene(cave)
    assert scene["parent_scene_id"] is None and scene["in_top_row"]
    assert scene["character_ids"] == [table.hero("Бран")]


async def test_copy_matches_server_after_everything(table):
    """Без единого действия копия за столом и так равна серверу."""
    for seat in table.seats:
        fresh = comparable(await seat.fresh())
        assert comparable(seat.objects) == fresh, difference(comparable(seat.objects), fresh)
