"""Тег игры из лобби: его получает всё новое, а старое не меняется."""

from __future__ import annotations

import json

import pytest
import pytest_asyncio
from stand import eventually
from world import HERO, Table, add_hero, add_item, add_npc, add_place

pytestmark = pytest.mark.asyncio

TAG = "schweiz"


@pytest_asyncio.fixture
async def game(server):
    table = Table(server)
    try:
        await table.gather(extras=True)
        for key, label in ((TAG, "Швейцария"), ("italy", "Италия")):
            await table.gm.post(f"/scenarios/{table.prep.id}/tags", {"key": key, "label": label})
        await table.start(tags=[TAG, "чужой"])
        yield table
    finally:
        await table.close()


async def test_everything_new_gets_the_tag(game):
    t, gm, base = game, game.gm, f"/scenarios/{game.launched_id}"
    assert t.suggested_tags == [], "первая игра: предлагать ещё нечего"
    assert t.m.init["settings"]["session_tags"] == [TAG], "тега не из пула в игре нет"
    old = {key for key in t.m.objects}
    assert not [b["name"] for b in t.m.objects.values() if TAG in (b.get("tags") or [])], "старое не помечено"
    village, forest = await t.open_scene("Деревня"), await t.open_scene("Лес")
    for hero in ("Бран", "Искра"):
        await t.m.act("move_character_to_scene", scene_id=village, character_id=t.hero(hero))

    await add_npc(gm, t.launched_id, "Гвардеец", tags=["enemy"])
    await add_item(gm, t.launched_id, "Алебарда")
    await add_place(gm, t.launched_id, "Берн")
    await add_hero(gm, t.launched_id, "Вильгельм")
    await gm.post(f"{base}/notes", {"name": "Из диалога", "text": "", "tags": []})
    beat = await gm.http.post(f"{base}/story_beats", data={"data": json.dumps({
        "name": "Выстрел", "text_for_master": "", "text_for_players": "", "data": {}, "force": True})})
    assert beat.status_code < 300, beat.text
    await t.m.act("note_create", note={"name": "Мастерская", "text": "", "tags": ["task"]})
    await t.a.act("note_create", note={"name": "Игрока", "text": "", "tags": ["task"]})
    await t.a.act("dispatch_note", note={"name": "Вопрос", "text": "?", "tags": ["question"]})
    await t.m.act("create_obstacle", scene_id=village, obstacle={"name": "Пропасть", "data": {}, "force": True})
    pack = next(f for f in t.m.init["factories"] if f["npcs"])
    for kind, key in (("npc", "npcs"), ("item", "items"), ("character", "characters")):
        await t.m.act("create_factory_object", kind=kind, object_id=pack[key][0]["id"], scene_id=village)
    ambush = t.m.one("location", t.place("Лес"))["scene_exposures"][0]["id"]
    await t.m.act("apply_exposition", scene_id=forest, from_location_id=t.place("Лес"), exposition_id=ambush)

    wanted = {"Гвардеец", "Алебарда", "Берн", "Вильгельм", "Из диалога", "Выстрел", "Мастерская", "Игрока",
              "Вопрос", "Тролль", "Верёвка", "Наёмник"}
    taggable = ("npc", "game_item", "location", "player_character", "note", "story_beat")

    def fresh() -> list[dict]:
        return [b for (kind, oid), b in t.m.objects.items() if kind in taggable and (kind, oid) not in old]

    await eventually(lambda: wanted <= {b["name"] for b in fresh()}, what="всё созданное у мастера")
    await t.settle()
    assert not [b["name"] for b in fresh() if TAG not in (b.get("tags") or [])]
    assert "enemy" in next(b for b in fresh() if b["name"] == "Гвардеец")["tags"], "свои теги на месте"
    assert [o for o in t.m.scene(village)["private"]["obstacles"] if o["name"] == "Пропасть"][0]["tags"] == [TAG]
    touched = [b["name"] for key, b in t.m.objects.items() if key in old and TAG in (b.get("tags") or [])]
    assert not touched, "показ и перенос не помечают прежние объекты"
    assert t.a.scene(village), "обычный тег ничего от игрока не прячет"
    assert all(TAG not in (b.get("tags") or []) for (kind, _), b in t.a.objects.items() if kind != "note")


async def test_removed_tag_stays_removed_and_master_can_switch(game):
    t, gm, base = game, game.gm, f"/scenarios/{game.launched_id}"
    npc = await add_npc(gm, t.launched_id, "Гвардеец")
    await eventually(lambda: t.m.one("npc", npc)["tags"] == [TAG], what="тег у нового НПС")
    body = {"name": "Гвардеец", "description_for_master": "", "description_for_players": "", "force": True,
            "data": {"hp": 1, "max_hp": 6}, "tags": []}
    assert (await gm.http.put(f"{base}/npcs/{npc}", data={"data": json.dumps(body)})).status_code == 200
    await eventually(lambda: t.m.one("npc", npc)["tags"] == [], what="тег снят")
    village = await t.open_scene("Деревня")
    await t.m.act("move_to_scene", scene_id=village, npc_id=npc)
    await t.settle()
    assert t.m.one("npc", npc)["tags"] == []

    settings = dict(t.m.init["settings"])
    await t.m.act("set_settings", settings={**settings, "session_tags": ["italy", "нет такого"]})
    await eventually(lambda: t.m.init["settings"]["session_tags"] == ["italy"], what="тег сменён")
    settings.pop("session_tags")
    await t.m.act("set_settings", settings=settings)
    await t.m.act("set_default_settings")
    await eventually(lambda: t.m.init["settings"]["session_tags"] == ["italy"], what="сброс настроек тег не трогает")
    other = await add_npc(gm, t.launched_id, "Дож")
    await eventually(lambda: t.m.one("npc", other)["tags"] == ["italy"], what="новый тег")


async def test_next_evening_suggests_the_tag(game):
    t = game
    await t.finish()
    outside = await add_npc(t.gm, t.launched_id, "Без игры")
    await t.start(launched_id=t.launched_id)
    assert t.suggested_tags == [TAG]
    assert t.m.init["settings"]["session_tags"] == [TAG]
    assert not t.m.one("npc", outside).get("tags"), "вне игры тег не ставится"

    tags = await t.gm.get(f"/scenarios/{t.launched_id}/tags")
    done = await t.gm.http.delete(f"/scenarios/{t.launched_id}/tags/{next(x['id'] for x in tags if x['key'] == TAG)}")
    assert done.status_code == 204
    npc = await add_npc(t.gm, t.launched_id, "После удаления")
    await eventually(lambda: t.m.one("npc", npc), what="новый НПС")
    assert not t.m.one("npc", npc).get("tags"), "удалённый тег не воскресает"


async def test_split_stack_keeps_its_tags(game):
    t = game
    await t.m.act("move_item", item_id=t.item("Факел"), to_character_id=t.hero("Бран"))
    await t.settle()
    assert HERO and all(TAG not in (i.get("tags") or []) for b in t.m.all("inventory") for i in b["items"])
