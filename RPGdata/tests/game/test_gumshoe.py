"""Gumshoe за настоящим столом: ход проходит через сервис правил и ложится на карточки."""

from __future__ import annotations

import json

import pytest
import pytest_asyncio
import world
from stand import eventually
from world import PNG, Move, sheet

pytestmark = pytest.mark.asyncio

SHEET = {
    "hit_difficulty": 4, "initial_skills": {"health": 8, "stability": 6, "shooting": 6},
    "skills": {"health": 8, "stability": 6, "shooting": 6, "languages": 3},
    "points": {"investigativeMax": 15, "generalMax": 30}, "injuries": [],
    "tasks": [{"id": "t1", "description": "Найти дневник", "bonus": 2}], "bonuses": [],
}
GHOUL = {"skills": {"health": 2, "scuffling": 4}, "armor": 1, "hitThreshold": 1,
         "attacks": [{"name": "Когти", "attack_dmg": "1d6", "attack_skill": "scuffling"}]}
SAFE = {"investigative_skills": ["languages"], "base_text": "Заперт", "spends": [
    {"name": "Шифр", "cost": 1, "info": "секрет: 1-2-3"}, {"name": "Двойное дно", "cost": 2, "info": "секрет: письмо"}]}


async def case(master, system: str = "gumshoe_with_tasks") -> world.Scenario:
    made = await master.post("/scenarios", {"name": "Дело", "rule_id_str": system, "data": {}})
    out = world.Scenario(id=made["id"])
    base, texts = f"/scenarios/{out.id}", {"description_for_master": "секрет мастера", "description_for_players": ""}
    out.places["деревня"] = await world.add_place(master, out.id, "Деревня")
    npc = await master.post(f"{base}/npcs", form={"name": "Гуль", "data": GHOUL, **texts})
    gun = await master.post(f"{base}/items", form={
        "name": "Револьвер", "data": {"tags": [], "weapon": {"type": "ranged", "damage": "1d6+2"}}, **texts})
    out.npcs["Гуль"], out.items["Револьвер"] = npc["npc"]["id"], gun["item"]["id"]
    for name, items in (("Бран", [gun["item"]["id"]]), ("Искра", [])):
        hero = await master.post(f"{base}/characters", form={
            "name": name, "data": SHEET, "owned_items": [{"item_id": i} for i in items]})
        out.heroes[name] = hero["character"]["id"]
    return out


@pytest_asyncio.fixture
async def cellar(server):
    before = server.tracebacks()
    table = world.Table(server)
    try:
        await table.gather(build=case)
        await table.start()
        table.scene_id = await table.open_scene("Деревня")
        for hero in ("Бран", "Искра"):
            await table.m.act("move_character_to_scene", scene_id=table.scene_id, character_id=table.hero(hero))
        await table.m.act("make_element_public", scene_id=table.scene_id, npc_id=table.npc("Гуль"), public=True)
        await table.settle()
        yield table
    finally:
        await server.rules.recover()
        await table.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()


async def test_player_shoots_monster(cellar):
    t, ghoul = cellar, cellar.npc("Гуль")
    attack = await Move(t, "gumshoe.attack").start(t.a)
    await attack.step(t.a, "attack.roll", target_npc_id=ghoul, weapon_item_id=t.prep_item("Револьвер"),
                      weapon_mode="ranged", skill_points=2)
    await attack.step(t.a, "attack.damage", canvas_seed=PNG)
    await attack.step(t.a, "attack.result", damage_seed=PNG)
    assert sheet(t, "Бран")["skills"]["shooting"] == 6, "до решения мастера ничего не списано"
    await attack.step(t.m, "completed")
    entry = attack.now()["context"]["entry"]
    assert entry["attackerCharacterName"] == "Бран" and entry["damage_total"] == entry["damage_rolls"][0] + 1
    await eventually(lambda: sheet(t, "Бран")["skills"]["shooting"] == 4, what="очки стрельбы")
    body = t.m.one("npc", ghoul)
    assert body["data"]["skills"]["health"] == 2 - entry["damage_total"] and "dead" in body["tags"]
    assert entry["canvas_seed"].startswith("rolls/") or not entry["canvas_seed"].startswith("data:")
    # Строки журнала доходят журналом стола, следом за ходом.
    rolls = lambda: [x for x in t.a.all("log") if x.get("log_type") == "roll" and x.get("action_id") == attack.id]
    await eventually(lambda: len(rolls()) == 2, what="оба броска в журнале")
    await t.settle()


async def test_roll_steps_do_not_reload_the_scenario(cellar, server):
    """Бросок и выбор карточек не меняют: стол не должен ради них перечитывать весь сценарий.

    Раньше каждый шаг хода сбрасывал снимок сценария, и следующий шаг ждал его полной
    загрузки — заготовленный жест подставлялся через секунды.
    """
    t, ghoul = cellar, cellar.npc("Гуль")
    attack = await Move(t, "gumshoe.attack").start(t.a)
    await t.settle()
    loads = lambda: server.log_tail(10**9).count("load_entity_packs_for_session")  # noqa: E731
    before = loads()
    await attack.step(t.a, "attack.roll", target_npc_id=ghoul, weapon_item_id=t.prep_item("Револьвер"),
                      weapon_mode="ranged", skill_points=2)
    await attack.step(t.a, "attack.damage", canvas_seed=PNG)
    await attack.step(t.a, "attack.result", damage_seed=PNG)
    await t.settle()
    assert loads() == before, "шаги броска перечитали сценарий"
    await attack.step(t.m, "completed")
    await eventually(lambda: "dead" in t.m.one("npc", ghoul)["tags"], what="урон по гулю")


async def test_clue_is_secret_until_bought(cellar):
    t = cellar
    await t.m.act("create_obstacle", scene_id=t.scene_id, obstacle={"name": "Сейф", "data": SAFE})
    safe = (await eventually(lambda: t.m.scene(t.scene_id)["private"]["obstacles"], what="сейф"))[0]["id"]
    await t.m.act("make_element_public", scene_id=t.scene_id, obstacle_id=safe, public=True)
    search = await Move(t, "gumshoe.investigate_obstacle").start(t.m)
    await search.step(t.m, "spend_loop", character_id=t.hero("Бран"), obstacle_id=safe)
    await t.settle()
    assert "секрет" not in json.dumps([b for b in t.a.objects.values()], ensure_ascii=False)
    await search.step(t.a, "gm_confirm", action="request_spend", clue_spend_name="Шифр", skill_name="languages")
    await search.step(t.m, "spend_loop", decision="approve")
    seen = await eventually(lambda: t.a.one("action", search.id)["workflow"]["context"]["entry"]["spend_records"], what="улика")
    assert seen[0]["info"] == "секрет: 1-2-3"
    assert "письмо" not in json.dumps([b for b in t.a.objects.values()], ensure_ascii=False)
    await search.step(t.a, "investigate.result", action="finish")
    await search.step(t.m, "completed")
    await eventually(lambda: sheet(t, "Бран")["skills"]["languages"] == 2, what="очки языков")
    clues = t.m.scene(t.scene_id)["public"]["obstacles"][0]["data"]["spends"]
    assert [c["purchased_by"] for c in clues] == [[t.p1.id], []] and clues[1]["info"] == "секрет: письмо"


async def test_terror_and_contest(cellar):
    t, bran, spark = cellar, cellar.hero("Бран"), cellar.hero("Искра")
    fear = await Move(t, "gumshoe.terrify").start(t.m)
    await fear.step(t.m, "terrify.roll", damage=2, selected_ids=[bran, spark])
    await fear.step(t.a, "terrify.roll", seeds={bran: PNG}, spentStability={bran: 1})
    await fear.step(t.b, "terrify.result", seeds={spark: PNG}, spentStability={})
    await fear.step(t.m, "completed")
    a, b = fear.now()["context"]["targets"]
    await eventually(lambda: sheet(t, "Бран")["skills"]["stability"] == 5 - a["stability_loss"], what="самообладание")
    assert sheet(t, "Искра")["skills"]["stability"] == 6 - b["stability_loss"]

    duel = await Move(t, "gumshoe.contest").start(t.m)
    await duel.step(t.m, "contest.spend", skill_id="shooting", side_a_character_id=bran, side_b_npc_id=t.npc("Гуль"))
    await duel.step(t.a, "contest.spend", skill_points=6)
    await duel.step(t.m, "contest.roll", skill_points=0)
    await duel.step(t.a, "contest.roll", canvas_seed=PNG)
    await duel.step(t.m, "contest.result", canvas_seed=PNG)
    await duel.step(t.m, "completed", round_winner="draw", final_winner="draw", action="finish")
    await eventually(lambda: sheet(t, "Бран")["skills"]["shooting"] == 0, what="очки состязания")


async def test_dialog_and_task(cellar):
    t, bran = cellar, cellar.hero("Бран")
    talk = await Move(t, "gumshoe.npc_dialog").start(t.m)
    await talk.step(t.m, "dialog_loop", character_ids=[bran], npc_ids=[t.npc("Гуль")])
    await talk.step(t.m, "gm_confirm_spend", action="request_spend", character_id=bran, skill_name="languages", cost=2)
    await talk.step(t.a, "dialog_loop", decision="approve")
    await talk.step(t.m, "npc_dialog.result", action="finish")
    await talk.step(t.m, "completed")
    await eventually(lambda: sheet(t, "Бран")["skills"]["languages"] == 1, what="очки разговора")

    task = await Move(t, "gumshoe.task_bonus").start(t.a)
    await task.step(t.a, "gm_confirm", task_id="t1")
    assert not t.b.one("action", task.id), "задания тайные"
    await task.step(t.m, "task_bonus.request", decision="approve", comment="")
    await task.step(t.a, "completed", action="close")
    await eventually(lambda: [b["bonus"] for b in sheet(t, "Бран")["bonuses"]] == [2], what="бонус за задание")


async def test_pdf_of_scenario(cellar):
    t, path = cellar, f"/scenarios/{cellar.prep.id}/export/pdf"

    async def pdf() -> bytes:
        done = await t.gm.http.get(path)
        assert done.status_code == 200 and done.content.startswith(b"%PDF"), done.text[:300]
        return done.content

    full = await pdf()
    t.server.rules.down = True
    assert len(await pdf()) < len(full), "без правил PDF выходит, но без блоков карточек"
