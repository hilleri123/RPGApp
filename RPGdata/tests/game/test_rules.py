"""Сервис правил и операции: ход применяется целиком или не применяется вовсе."""

from __future__ import annotations

import uuid

import asyncpg
import pytest
import pytest_asyncio
from stand import TEST_DB, eventually, pg_dsn

pytestmark = pytest.mark.asyncio

GRANT = "grant_xp"


@pytest_asyncio.fixture
async def village(table):
    table.village = await table.open_scene("Деревня")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=table.village, character_id=table.hero(hero))
    await table.settle()
    yield table
    table.server.rules.restore()


async def rows(query: str, *args) -> list[asyncpg.Record]:
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        return await conn.fetch(query, *args)
    finally:
        await conn.close()


def active(seat) -> list[dict]:
    return [a for a in seat.all("action") if a["status"] == "active"]


async def open_grant(t) -> str:
    await t.m.act("run_scene_action", scene_id=t.village, action_key=GRANT)
    return (await eventually(lambda: active(t.m), what="форма опыта"))[0]["id"]


async def play(t, *operations: dict) -> dict:
    """Провести операции через настоящее ядро: вместо правил отвечает тест."""
    action = await open_grant(t)

    def answer(request: dict) -> dict | None:
        if request["kind"] != "submit":
            return None
        done = {**request["workflow"], "status": "completed", "stageKey": "done"}
        return {"ok": True, "issues": [], "workflow": done, "participantIds": [], "operations": list(operations),
                "logEvents": [], "can_close": True}

    t.server.rules.answer = answer
    await t.m.act("submit_action_step", action_id=action, input={})
    t.server.rules.restore()
    await t.settle()
    return t.m.one("action", action)


def hero(t, name: str) -> dict:
    return t.m.one("player_character", t.hero(name))


async def bag(t, name: str) -> dict[str, int]:
    found = await rows(
        "SELECT i.name, l.qty FROM inventory_item l JOIN inventory b ON b.id = l.inventory_id "
        "JOIN game_item i ON i.id = l.item_id WHERE b.character_id = $1 OR b.npc_id = $1", uuid.UUID(name))
    return {row["name"]: row["qty"] for row in found}


async def test_xp_is_granted_once(village):
    t, bran, spark = village, village.hero("Бран"), village.hero("Искра")
    action = await open_grant(t)
    assert not t.a.one("action", action), "форму видит только мастер"
    give = {"character_ids": [bran, spark], "amount": 2, "comment": "за смелость"}
    await t.m.act("submit_action_step", action_id=action, input=give)
    await eventually(lambda: hero(t, "Бран")["data"]["xp"] == 2 and hero(t, "Искра")["data"]["xp"] == 2, what="опыт у мастера")
    await eventually(lambda: t.a.one("player_character", bran)["data"]["xp"] == 2, what="опыт у игрока")
    await eventually(lambda: t.a.one("action", action), what="выданный опыт видят все")

    await t.m.act("submit_action_step", action_id=action, input=give)
    await t.settle()
    assert hero(t, "Бран")["data"]["xp"] == 2, "второе нажатие ничего не выдаёт"
    lines = await rows("SELECT text, payload FROM chronicle_line WHERE kind = 'plugin:dw:xp' AND subject_id = $1", uuid.UUID(bran))
    assert len(lines) == 1 and "+2 опыт" in lines[0]["text"] and "за смелость" in lines[0]["text"]


async def test_rules_are_down(village):
    t, bran = village, village.hero("Бран")
    action = await open_grant(t)
    t.server.rules.down = True
    give = {"character_ids": [bran], "amount": 1}
    await t.m.act("submit_action_step", action_id=action, input=give)
    await eventually(lambda: "не отвечают" in str(t.m.one("action", action)["issues"]), what="мастер видит причину")
    await t.settle()
    assert t.m.one("action", action)["status"] == "active" and hero(t, "Бран")["data"]["xp"] == 0
    assert not t.a.one("action", action), "из-за сбоя ход не должен открыться всем"

    await t.m.act("make_element_public", scene_id=t.village, npc_id=t.npc("Волк"), public=True)
    await eventually(lambda: t.a.one("npc", t.npc("Волк")), what="остальная игра идёт")

    t.server.rules.down = False
    await t.m.act("submit_action_step", action_id=action, input=give)
    await eventually(lambda: hero(t, "Бран")["data"]["xp"] == 1, what="тот же ход прошёл со второго раза")


async def test_every_operation(village):
    t, bran, spark, wolf = village, village.hero("Бран"), village.hero("Искра"), village.npc("Волк")
    sword, torch = t.prep_item("Меч"), t.item("Факел")
    await t.m.act("make_element_public", scene_id=t.village, npc_id=wolf, public=True)
    await t.m.act("move_to_scene", scene_id=t.village, item_id=torch)
    await t.m.act("create_obstacle", scene_id=t.village, obstacle={"name": "Ров", "data": {}, "force": True})
    await t.m.act("make_npc_dead", npc_id=wolf, is_dead=True)
    ditch = (await eventually(lambda: t.m.scene(t.village)["private"]["obstacles"], what="ров"))[0]["id"]
    currency = (await t.gm.get(f"/scenarios/{t.launched_id}/currencies"))[0]["id"]
    to_spark = {"kind": "character", "id": spark}
    on = lambda kind, object_id: {"kind": kind, "id": object_id}  # noqa: E731

    done = await play(
        t,
        {"op": "data.add", **on("character", bran), "path": ["hp"], "by": -7},
        {"op": "data.set", **on("character", bran), "path": ["state", "shield", "power"], "value": 3},
        {"op": "data.unset", **on("character", bran), "path": ["spellcasting"]},
        {"op": "tags.add", **on("character", bran), "tags": ["wounded", "wounded"]},
        {"op": "tags.remove", **on("npc", wolf), "tags": ["dead"]},
        {"op": "data.add", **on("npc", wolf), "path": ["hp"], "by": -1},
        {"op": "data.set", **on("obstacle", ditch), "path": ["depth"], "value": 2},
        {"op": "data.set", **on("scene", t.village), "path": ["weather"], "value": "дождь"},
        {"op": "item.move", "id": sword, "to": to_spark},
        {"op": "item.move", "id": torch, "to": to_spark},
        {"op": "item.add", "item": {"name": "Стрелы", "qty": 5}, "to": to_spark},
        {"op": "money.add", "id": bran, "currency": currency, "amount": 12, "reason": "клад"},
        {"op": "chronicle.add", "line": {"kind": "core:note", "text": "бой", "payload": {}}},
    )
    assert done["status"] == "completed", done["issues"]
    bran_now, wolf_now = hero(t, "Бран"), t.m.one("npc", wolf)
    assert bran_now["data"]["hp"] == 13 and bran_now["data"]["state"]["shield"] == {"power": 3}
    assert "spellcasting" not in bran_now["data"] and bran_now["tags"].count("wounded") == 1
    assert "dead" not in wolf_now["tags"] and wolf_now["data"]["hp"] == 5, "снимается и последний тег"
    scene = t.m.scene(t.village)
    assert scene["data"]["weather"] == "дождь" and scene["private"]["obstacles"][0]["data"]["depth"] == 2
    assert torch not in scene["private"]["item_ids"], "отданная вещь на сцене не остаётся"
    assert await bag(t, bran) == {} and await bag(t, spark) == {"Лук": 1, "Меч": 1, "Факел": 1, "Стрелы": 5}
    money = await rows("SELECT data FROM wallet WHERE character_id = $1", uuid.UUID(bran))
    assert "12" in str(money[0]["data"])

    arrows = (await rows("SELECT i.id FROM game_item i JOIN inventory_item l ON l.item_id = i.id WHERE i.name = 'Стрелы' "
                         "AND i.scenario_id = $1", uuid.UUID(t.launched_id)))[0]["id"]
    done = await play(
        t,
        {"op": "item.move", "id": str(arrows), "qty": 2, "to": {"kind": "npc", "id": wolf}},
        {"op": "item.remove", "id": str(arrows), "qty": 1},
        {"op": "item.remove", "id": sword},
        {"op": "tags.set", **on("character", bran), "tags": []},
        {"op": "money.add", "id": bran, "currency": currency, "amount": -5, "reason": "плата"},
    )
    assert done["status"] == "completed", done["issues"]
    assert await bag(t, spark) == {"Лук": 1, "Факел": 1, "Стрелы": 2} and await bag(t, wolf) == {"Стрелы": 2}
    assert hero(t, "Бран")["tags"] == []


BAD = {
    "чужой объект": lambda t: {"op": "data.set", "kind": "npc", "id": str(uuid.uuid4()), "path": ["hp"], "value": 1},
    "персонаж заготовки": lambda t: {
        "op": "data.set", "kind": "character", "id": t.prep.heroes["Бран"], "path": ["hp"], "value": 1},
    "нет денег": lambda t: {"op": "money.add", "id": t.hero("Бран"), "currency": "coin", "amount": -100},
    "не число": lambda t: {"op": "data.add", "kind": "character", "id": t.hero("Бран"), "path": ["playbook_id"], "by": 1},
    "путь через число": lambda t: {
        "op": "data.set", "kind": "character", "id": t.hero("Бран"), "path": ["level", "x"], "value": 1},
    "лишнее из стопки": lambda t: {"op": "item.remove", "id": t.prep_item("Меч"), "qty": 2},
    "неизвестная операция": lambda t: {"op": "scene.delete"},
    "нет полей": lambda t: {"op": "data.set", "kind": "npc"},
}


async def test_all_or_nothing(village):
    """Последняя операция не прошла — первых тоже не было, а ход остался открытым."""
    t, bran = village, village.hero("Бран")
    for name, bad in BAD.items():
        done = await play(
            t,
            {"op": "data.add", "kind": "character", "id": bran, "path": ["hp"], "by": -5},
            {"op": "item.move", "id": t.prep_item("Меч"), "to": {"kind": "character", "id": t.hero("Искра")}},
            {"op": "chronicle.add", "line": {"kind": "core:note", "text": "не было", "payload": {}}},
            bad(t),
        )
        assert done["status"] == "active" and done["issues"], name
        assert hero(t, "Бран")["data"]["hp"] == 20, name
        assert await bag(t, bran) == {"Меч": 1}, name
        await t.m.act("cancel_action_step", action_id=done["id"])
        await eventually(lambda: not active(t.m), what=f"ход отменён: {name}")
    assert not await rows("SELECT 1 FROM chronicle_line WHERE text LIKE '%не было%'")
