"""Сервис правил и операции: ход применяется целиком или не применяется вовсе."""

from __future__ import annotations

import asyncio
import base64
import json
import uuid

import asyncpg
import pytest
import pytest_asyncio
from app.rules.client import REST_SECONDS
from stand import TEST_DB, eventually, pg_dsn

pytestmark = pytest.mark.asyncio

GRANT = "grant_xp"
CHANGES = "perform_move.change_manifest"


@pytest_asyncio.fixture
async def village(table):
    table.village = await table.open_scene("Деревня")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=table.village, character_id=table.hero(hero))
    await table.settle()
    yield table
    await table.server.rules.recover()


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


async def test_cards_and_buttons_without_rules(village):
    """Пока правила молчат, стол живёт: сцены открываются, редактор помнит поля, а карточка честно не сохраняется."""
    t, base = village, f"/scenarios/{village.launched_id}"
    buttons = lambda scene: [a["key"] for a in t.m.scene(scene)["available_actions_by_role"]["gm"]]
    had = buttons(t.village)
    assert "perform_move" in had and GRANT in had
    fields = await t.gm.get(f"{base}/character/schema")
    card = {"name": "Сторож", "description_for_master": "", "description_for_players": "", "data": {"hp": 3, "max_hp": 3}}

    t.server.rules.down = True
    assert await t.gm.get(f"{base}/character/schema") == fields
    refused = await t.gm.http.post(f"{base}/npcs", data={"data": json.dumps({**card, "force": True})})
    assert refused.status_code == 503 and "не отвечают" in refused.json()["detail"]
    forest = await t.open_scene("Лес")
    await t.m.act("make_element_public", scene_id=t.village, npc_id=t.npc("Волк"), public=True)
    await t.settle()
    assert buttons(t.village) == had, "кнопки ходов остались на месте"

    t.server.rules.down = False
    await t.gm.post(f"{base}/npcs", form=card)
    # После сбоя стол REST_SECONDS не спрашивает правила о кнопках. Карточку теперь сохраняет ядро на Go,
    # и паузу стола на Python оно не снимает: кнопки вернутся с первым действием после неё.
    await asyncio.sleep(REST_SECONDS)
    await t.m.act("move_character_to_scene", scene_id=forest, character_id=t.hero("Искра"))
    await eventually(lambda: "perform_move" in buttons(forest), what="кнопки в новой сцене вернулись")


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


PNG = "data:image/png;base64," + base64.b64encode(b"\x89PNG" + b"0" * 120).decode()


async def test_initiative_by_three_hands(village):
    t, wolf = village, village.npc("Волк")
    await t.m.act("make_element_public", scene_id=t.village, npc_id=wolf, public=True)
    await t.m.act("run_scene_action", scene_id=t.village, action_key="roll_initiative")
    action = (await eventually(lambda: active(t.a), what="бросок у игрока"))[0]["id"]
    now = lambda: t.m.one("action", action)["workflow"]  # noqa: E731
    for seat in (t.a, t.b, t.m):
        await seat.act("submit_action_step", action_id=action, input={"roll_seed": PNG})
    await eventually(lambda: now()["stageKey"] == "initiative.review", what="бросили все")
    entries = {e["entity_id"]: e for e in now()["context"]["entries"]}
    assert len({tuple(e["dice"]) for e in entries.values()}) > 1, "от одного рисунка у каждого свои кубы"
    for entry in entries.values():
        assert entry["total"] == sum(entry["dice"]) + entry["modifier"] and entry["seed_image_ref"].startswith("rolls/")
    assert "base64" not in str(now()), "рисунок в ходе не хранится"

    order = [t.hero("Искра"), wolf, t.hero("Бран")]
    await t.m.act("patch_action_step", action_id=action, input={"order": order, "values": {wolf: 30}})
    await t.m.act("submit_action_step", action_id=action, input={})
    queue = lambda: t.a.scene(t.village)["data"].get("initiative") or {}  # noqa: E731
    await eventually(lambda: queue().get("order") == order, what="очередь у игрока")
    assert queue()["values"][wolf] == 30

    await t.m.act("run_scene_action", scene_id=t.village, action_key="initiative_turn")
    again = (await eventually(lambda: active(t.m), what="очередь ходов"))[0]["id"]
    await t.m.act("submit_action_step", action_id=again, input={})
    await eventually(lambda: queue()["active_index"] == 1, what="ход у волка")


async def test_new_level(village):
    t, bran = village, village.hero("Бран")
    await play(t, {"op": "data.set", "kind": "character", "id": bran, "path": ["xp"], "value": 8},
               {"op": "data.set", "kind": "character", "id": bran, "path": ["debilities"], "value": ["weak"]})
    await t.a.act("run_scene_action", scene_id=t.village, action_key="level_up")
    action = (await eventually(lambda: active(t.a), what="форма уровня"))[0]
    assert not t.b.one("action", action["id"]), "черновик другим игрокам не виден"
    move = action["workflow"]["stageData"]["moves"][0]["id"]
    await t.a.act("submit_action_step", action_id=action["id"], input={"stat_id": "con", "move_id": move})
    await eventually(lambda: t.m.one("action", action["id"])["workflow"]["stageKey"] == "level_up.review", what="проверка")
    await t.m.act("submit_action_step", action_id=action["id"], input={"decision": "approve"})
    await eventually(lambda: hero(t, "Бран")["data"]["level"] == 2, what="второй уровень")
    data = hero(t, "Бран")["data"]
    assert data["xp"] == 0 and data["stats"]["con"] == 16 and move in data["moves"]
    assert data["max_hp"] == 26 and data["hp"] == 21, "здоровье выросло вместе с телосложением"
    assert data["stat_modifiers"]["str"] == 1, "травма никуда не делась"


async def test_spells_in_camp(village):
    t, bran = village, village.hero("Бран")
    spells = [{"id": "a", "spell_id": "light"}, {"id": "b", "spell_id": "charm_person", "prepared": True}]
    await play(t, {"op": "data.set", "kind": "character", "id": bran, "path": ["spellcasting", "spells"], "value": spells},
               {"op": "data.set", "kind": "scene", "id": t.village, "path": ["mode"], "value": "camp"})
    await t.a.act("run_scene_action", scene_id=t.village, action_key="prepare_spells")
    action = (await eventually(lambda: active(t.m), what="подготовка"))[0]
    draft = action["workflow"]["context"]["entry"]["prepared_draft"]
    assert [(s["title"], s["prepared"]) for s in draft] == [("Свет", True), ("Очаровать персону", True)]
    draft[1]["prepared"] = False
    await t.a.act("submit_action_step", action_id=action["id"], input={"prepared_draft": draft})
    await t.m.act("submit_action_step", action_id=action["id"], input={"decision": "approve"})
    known = lambda: {s["id"]: s.get("prepared") for s in hero(t, "Бран")["data"]["spellcasting"]["spells"]}  # noqa: E731
    await eventually(lambda: known()["b"] is False, what="заклинания отмечены")

async def test_whole_move(village):
    """Ход игрока целиком: forward, бросок, урон от двух людей, и всё это на листах у всех."""
    t, bran, spark, wolf = village, village.hero("Бран"), village.hero("Искра"), village.npc("Волк")
    await t.m.act("make_element_public", scene_id=t.village, npc_id=wolf, public=True)
    await play(t, {"op": "data.set", "kind": "character", "id": bran, "path": ["state", "resources"],
                   "value": [{"spec_id": "forward", "amount": 1}]})
    await t.a.act("run_scene_action", scene_id=t.village, action_key="perform_move")
    action = (await eventually(lambda: active(t.a), what="форма хода"))[0]["id"]
    now = lambda seat=t.m: seat.one("action", action)["workflow"]  # noqa: E731
    stage = lambda key: eventually(lambda: now()["stageData"]["wizard"]["currentKey"] == key, what=key)  # noqa: E731

    await t.a.act("submit_action_step", action_id=action, input={
        "_stageKey": "perform_move.declare", "move_ids": ["go_aggro"], "stat_id": "str", "consume_bonus_ids": ["resources:0"]})
    await stage("perform_move.aid")
    await t.a.act("submit_action_step", action_id=action, input={"_stageKey": "perform_move.aid", "request_aid": False})
    await stage("perform_move.roll")
    await t.a.act("submit_action_step", action_id=action, input={"_stageKey": "perform_move.roll", "roll_seed": PNG})
    await stage(CHANGES)
    roll = now()["context"]["entry"]["roll"]
    assert len(roll["dice"]) == 2 and roll["total"] == sum(roll["dice"]) + roll["base_modifier"] + 1, "forward вошёл в сумму"
    assert hero(t, "Бран")["data"]["state"]["resources"] == [], "и сгорел"

    def line(key: str, source: str, target: tuple[str, str], formula: str) -> dict:
        return {"id": key, "kind": "damage", "status": "needs_roll", "label": "", "target": {"kind": target[0], "id": target[1], "name": ""},
                "payload": {"source_kind": "character" if source == bran else "npc", "source_id": source, "damage_expr": formula}}

    grant = {"id": "c", "kind": "resource_grant", "status": "draft", "label": "", "target": {"kind": "character", "id": spark, "name": ""},
             "payload": {"spec_id": "forward", "amount": 1}}
    lines = [line("a", bran, ("npc", wolf), "к4+1"), line("b", wolf, ("character", spark), "2"), grant]
    await t.m.act("patch_action_step", action_id=action, input={"_stageKey": CHANGES, "lines": lines})
    found = lambda seat, key: next((row for row in now(seat)["stageData"]["stages"][CHANGES]["lines"] if row["id"] == key), None)  # noqa: E731
    await eventually(lambda: t.b.one("action", action) and found(t.b, "b"), what="Искре бросать урон по себе")
    assert not found(t.a, "b"), "чужой бросок до времени не виден"
    for seat, key in ((t.a, "a"), (t.b, "b")):
        await seat.act("patch_action_step", action_id=action, input={"_stageKey": CHANGES, "commit_roll": {"id": key, "roll_seed": PNG}})
    await eventually(lambda: all(found(t.m, key)["status"] == "rolled" for key in "ab"), what="бросили оба")
    hurt = {key: found(t.m, key)["payload"]["total_final"] for key in "ab"}
    rolls = await eventually(lambda: [r for r in t.m.all("log") if r.get("log_type") == "roll" and "урон" in r["title"]], what="бросок в журнале")
    assert [r["title"] for r in rolls] == ["Бран → Волк · урон к4+1"], "урон «2» без костей броска не даёт"
    before = t.m.one("npc", wolf)["data"]

    await t.m.act("submit_action_step", action_id=action, input={"_stageKey": CHANGES})
    await eventually(lambda: t.m.one("action", action)["status"] == "completed", what="ход закончен")
    await eventually(lambda: t.b.one("player_character", spark)["data"]["hp"] == 20 - hurt["b"], what="рана Искры у неё самой")
    # Рана волка приходит своим object_changes и может отстать от раны Искры.
    await eventually(lambda: t.m.one("npc", wolf)["data"].get("hp_current") == max(0, before["hp"] - hurt["a"]),
                     what="рана Волка у мастера")
    given = t.m.one("player_character", spark)["data"]["state"]["resources"]
    assert [(r["spec_id"], r["amount"], bool(r["id"])) for r in given] == [("forward", 1, True)]
    assert "base64" not in str(now()), "рисунок в ходе не хранится"


async def test_master_hands_out_damage(village):
    t, bran = village, village.hero("Бран")
    await t.m.act("run_scene_action", scene_id=t.village, action_key="issue_changes")
    action = (await eventually(lambda: active(t.m), what="заявки"))[0]["id"]
    line = {"id": "a", "kind": "damage", "status": "needs_roll", "label": "", "target": {"kind": "character", "id": bran, "name": ""},
            "payload": {"source_kind": "world", "source_id": "", "damage_expr": "к6", "ignore_armor": True}}
    await t.m.act("submit_action_step", action_id=action, input={"_stageKey": CHANGES, "lines": [line]})
    await eventually(lambda: "Сначала бросок" in str(t.m.one("action", action)["issues"]), what="без броска не закончить")
    await t.m.act("patch_action_step", action_id=action, input={"_stageKey": CHANGES, "lines": [line]})
    await eventually(lambda: t.a.one("action", action), what="бросок у игрока")
    await t.a.act("patch_action_step", action_id=action, input={"_stageKey": CHANGES, "commit_roll": {"id": "a", "roll_seed": PNG}})
    await t.m.act("submit_action_step", action_id=action, input={"_stageKey": CHANGES})
    await eventually(lambda: hero(t, "Бран")["data"]["hp"] < 20, what="урон прошёл")


async def test_master_gets_editor_fields_over_the_socket(village):
    """Экран за столом спрашивает поля карточек и проверку через сокет, а не по HTTP."""
    t = village

    async def ask(msg_type: str, **data) -> dict:
        request = str(uuid.uuid4())
        await t.m.ws.send(json.dumps({"msg_type": msg_type, "request_id": request, "user_role": "gm", **data}))
        return await eventually(
            lambda: next((m for m in t.m.messages if m.get("request_id") == request), None), what=msg_type)

    answers = await asyncio.gather(*(ask("editor_config", entity=kind, scene_id=t.village) for kind in ("npc", "item", "obstacle", "scene")))
    for answer in answers:
        assert answer["ok"], answer
        assert answer["data"]["config"]["initialData"] is not None
    checked = await ask("validate_entity", entity="npc", data=t.m.one("npc", t.npc("Гоблин"))["data"])
    assert checked["ok"] and [issue["path"] for issue in checked["data"]["issues"]] == ["data.instinct"], checked
