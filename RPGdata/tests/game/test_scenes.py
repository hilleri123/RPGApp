"""Переходы между сценами: ничего не теряется и не меняется."""

from __future__ import annotations

import pytest
from stand import eventually
from world import comparable, difference

pytestmark = pytest.mark.asyncio


async def _two_scenes(table):
    """Деревня с героями, старостой и факелом; лес с гоблином в открытую и волком в засаде."""
    village = await table.open_scene("Деревня")
    forest = await table.open_scene("Лес")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=village, character_id=table.hero(hero))
    await table.m.act("make_element_public", scene_id=village, npc_id=table.npc("Староста"), public=True)
    await table.m.act("make_element_public", scene_id=village, item_id=table.item("Факел"), public=True)
    await table.m.act("move_to_scene", scene_id=forest, npc_id=table.npc("Волк"))
    await table.m.act("make_element_public", scene_id=forest, npc_id=table.npc("Гоблин"), public=True)
    await table.settle()
    return village, forest


async def test_players_see_scene_they_are_in(table):
    village, forest = await _two_scenes(table)
    for seat in (table.a, table.b):
        scene = seat.scene(village)
        assert table.npc("Староста") in scene["public"]["npc_ids"]
        assert table.item("Факел") in scene["public"]["item_ids"]
        assert seat.one("scene", forest) is None


async def test_round_trip_changes_nothing(table):
    village, forest = await _two_scenes(table)
    before = [comparable(seat.objects) for seat in table.seats]
    heroes = [table.hero("Бран"), table.hero("Искра")]

    for target in (forest, village):
        for hero in heroes:
            await table.m.act("move_character_to_scene", scene_id=target, character_id=hero)
        await table.settle()
        for hero in heroes:
            where = [s["id"] for s in table.m.all("scene") if hero in s["character_ids"]]
            assert where == [target], "персонаж должен стоять ровно в одной сцене"

    # Мастер обязан увидеть ровно то же самое; игроки узнали лес, но своё не потеряли.
    after = [comparable(seat.objects) for seat in table.seats]
    assert after[0] == before[0], difference(before[0], after[0])
    for old, new in zip(before[1:], after[1:]):
        lost = {key: body for key, body in old.items() if new.get(key) != body}
        assert not lost, difference(old, new)


async def test_player_follows_to_new_scene_and_secret_stays_secret(table):
    village, forest = await _two_scenes(table)
    await table.m.act("move_character_to_scene", scene_id=forest, character_id=table.hero("Бран"))
    await table.settle()
    scene = table.a.scene(forest)
    assert table.npc("Гоблин") in scene["public"]["npc_ids"]
    assert scene["private"]["npc_ids"] == []
    assert table.a.one("npc", table.npc("Волк")) is None
    assert table.a.one("scene", village) is None
    # Второй игрок остался в деревне и не заметил ухода ничем, кроме состава сцены.
    assert table.b.scene(village)["character_ids"] == [table.hero("Искра")]
    assert table.b.one("scene", forest) is None


async def test_hp_money_and_bag_survive_transitions(table):
    village, forest = await _two_scenes(table)
    bran = table.hero("Бран")
    await table.m.act("wallet_adjust", character_id=bran, currency="coin", amount=17, reason="награда")
    await table.m.act("move_item", item_id=table.item("Факел"), to_character_id=bran)
    await table.settle()

    def belongings():
        bags = [b for b in table.a.all("inventory") if b["owner_id"] == bran]
        purses = table.a.all("wallet")
        return table.a.one("player_character", bran), bags, purses

    before = belongings()
    names = sorted(i["name"] for bag in before[1] for i in bag["items"])
    assert names == ["Меч", "Факел"]
    for target in (forest, village, forest):
        await table.m.act("move_character_to_scene", scene_id=target, character_id=bran)
    await table.settle()
    assert belongings() == before


async def test_taken_item_is_in_the_bag_at_once(table):
    """Вкладка «Вещи» читает предметы из тела персонажа, а не из контейнера."""
    village, _ = await _two_scenes(table)
    torch, bran = table.item("Факел"), table.hero("Бран")

    def in_bag(seat):
        return torch in {i["id"] for i in seat.one("player_character", bran)["owned_items"]}

    await table.a.act("take_item", item_id=torch)
    for seat in table.seats:
        await eventually(lambda s=seat: in_bag(s), what=f"факел в сумке: {seat.person.name}")
    await table.settle()
    await table.a.act("drop_item", item_id=torch)
    for seat in table.seats:
        await eventually(lambda s=seat: not in_bag(s), what=f"факел выложен: {seat.person.name}")
    await eventually(lambda: torch in table.b.scene(village)["public"]["item_ids"], what="факел лежит в сцене")


async def test_scene_time_and_map_board_survive(table):
    village, forest = await _two_scenes(table)
    await table.m.act("set_scene_time", scene_id=village, time="1200-05-01T21:30:00")
    await table.settle()
    before = table.m.scene(village)
    for target in (forest, village):
        await table.m.act("move_character_to_scene", scene_id=target, character_id=table.hero("Бран"))
    await table.settle()
    after = table.m.scene(village)
    assert after["datetime"] == "1200-05-01T21:30:00"
    assert after["canvases"] == before["canvases"]
    assert after["shown_canvas_id"] == before["shown_canvas_id"]


async def test_sublocation_expand_and_collapse(table):
    _, forest = await _two_scenes(table)
    await table.m.act("scene_expand", scene_id=forest)
    cave = await eventually(
        lambda: next((s for s in table.m.all("scene") if s["parent_scene_id"] == forest), None),
        what="подсцена пещеры")
    wolf = table.npc("Волк")
    await table.m.act("move_out_scene", scene_id=forest, npc_id=wolf)
    await table.m.act("move_to_scene", scene_id=cave["id"], npc_id=wolf)
    await table.m.act("scene_collapse", scene_id=forest)
    await table.settle()
    scene = table.m.scene(forest)
    assert wolf in scene["private"]["npc_ids"], "волк из пещеры должен вернуться в лес"
    assert table.npc("Гоблин") in scene["public"]["npc_ids"]
    assert table.m.one("scene", cave["id"]) is None


async def test_collapse_keeps_heroes_of_the_subscene(table):
    village, forest = await _two_scenes(table)
    await table.m.act("scene_expand", scene_id=forest)
    cave = await eventually(
        lambda: next((s for s in table.m.all("scene") if s["parent_scene_id"] == forest), None),
        what="подсцена пещеры")
    bran = table.hero("Бран")
    await table.m.act("move_character_to_scene", scene_id=cave["id"], character_id=bran)
    await table.m.act("scene_collapse", scene_id=forest)
    await table.settle()
    where = [s["id"] for s in table.m.all("scene") if bran in s["character_ids"]]
    assert where == [forest], "герой из схлопнутой подсцены не должен пропасть со стола"


async def test_scene_location_change_and_back(table):
    village, forest = await _two_scenes(table)
    before = table.m.scene(forest)
    await table.m.act("set_scene_location", scene_id=forest, location_id=table.place("Пещера"))
    await table.settle()
    assert table.m.scene(forest)["location_id"] == table.place("Пещера")
    await table.m.act("set_scene_location", scene_id=forest, location_id=table.place("Лес"))
    await table.settle()
    after = table.m.scene(forest)
    assert after["public"]["npc_ids"] == before["public"]["npc_ids"]
    assert after["private"]["npc_ids"] == before["private"]["npc_ids"]


async def test_deleting_one_scene_leaves_the_other(table):
    village, forest = await _two_scenes(table)
    before = comparable({("scene", village): table.m.scene(village)})
    await table.m.act("del_scene", scene_id=forest)
    await table.settle()
    assert table.m.one("scene", forest) is None
    assert comparable({("scene", village): table.m.scene(village)}) == before
    assert table.m.one("npc", table.npc("Гоблин")), "NPC удалённой сцены остаётся в сценарии"


async def test_merged_subscenes_are_seen_by_the_whole_family(table):
    """Галочка у сцены: её игроки и игроки подсцен видят их все. Снял — снова каждый своё."""
    village, forest = await _two_scenes(table)
    await table.m.act("scene_expand", scene_id=forest)
    cave = (await eventually(
        lambda: next((s for s in table.m.all("scene") if s["parent_scene_id"] == forest), None),
        what="подсцена пещеры"))["id"]
    await table.m.act("move_character_to_scene", scene_id=forest, character_id=table.hero("Бран"))
    await table.m.act("move_character_to_scene", scene_id=cave, character_id=table.hero("Искра"))
    wolf = table.npc("Волк")
    await table.m.act("move_out_scene", scene_id=forest, npc_id=wolf)
    await table.m.act("move_to_scene", scene_id=cave, npc_id=wolf)
    await table.m.act("make_element_public", scene_id=cave, npc_id=wolf, public=True)
    await table.settle()
    assert table.a.one("scene", cave) is None, "без галочки чужая подсцена не видна"
    assert table.b.one("scene", forest) is None

    await table.m.act("set_merge_subscenes", scene_id=forest, value=True)
    await table.settle()
    assert wolf in table.a.scene(cave)["public"]["npc_ids"], "игрок леса видит пещеру и волка в ней"
    assert table.a.one("npc", wolf) is not None
    assert table.b.scene(forest), "игрок пещеры видит лес"
    assert table.a.one("scene", village) is None, "деревня в семью не входит"

    await table.m.act("set_merge_subscenes", scene_id=forest, value=False)
    await table.settle()
    assert table.a.one("scene", cave) is None, "галочку сняли — пещера снова не видна"


async def test_merge_all_scenes_setting_shows_other_scenes_public_part(table):
    """Общая настройка: игрок видит открытую часть всех сцен, но не их тайное."""
    village, forest = await _two_scenes(table)
    assert table.a.one("scene", forest) is None, "по умолчанию чужая сцена не видна"

    await table.m.act("set_settings", settings={**table.m.init["settings"], "merge_scenes_for_players": True})
    await table.settle()
    goblin, wolf = table.npc("Гоблин"), table.npc("Волк")
    assert goblin in table.a.scene(forest)["public"]["npc_ids"], "открытый гоблин леса виден из деревни"
    assert table.a.one("npc", goblin) is not None
    assert table.a.one("npc", wolf) is None, "волк в засаде остаётся тайной"

    await table.m.act("set_settings", settings={**table.m.init["settings"], "merge_scenes_for_players": False})
    await table.settle()
    assert table.a.one("scene", forest) is None, "настройку сняли — лес снова не виден"
