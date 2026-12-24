"""Blades in the Dark и Everyone Is John за настоящим столом: от броска до карточки."""

from __future__ import annotations

from functools import partial

import pytest
import pytest_asyncio
import world
from stand import eventually
from world import PNG, Move, sheet

pytestmark = pytest.mark.asyncio

SCOUNDREL = {"actions": {"prowl": 2, "finesse": 1}, "stress": 0, "traumas": []}
VOICE = {"profession": "Пожарный", "tokens": 5}


async def street(master, system: str, data: dict) -> world.Scenario:
    made = await master.post("/scenarios", {"name": "Улица", "rule_id_str": system, "data": {}})
    out = world.Scenario(id=made["id"])
    out.places["улица"] = await world.add_place(master, out.id, "Улица")
    for name in ("Бран", "Искра"):
        hero = await master.post(f"/scenarios/{out.id}/characters", form={"name": name, "data": data, "owned_items": []})
        out.heroes[name] = hero["character"]["id"]
    return out


async def sit(server, system: str, data: dict):
    before = server.tracebacks()
    table = world.Table(server)
    try:
        await table.gather(build=partial(street, system=system, data=data))
        await table.start()
        table.scene_id = await table.open_scene("Улица")
        for hero in ("Бран", "Искра"):
            await table.m.act("move_character_to_scene", scene_id=table.scene_id, character_id=table.hero(hero))
        await table.settle()
        yield table
    finally:
        await table.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()


@pytest_asyncio.fixture
async def score(server):
    async for table in sit(server, "blades_in_the_dark", SCOUNDREL):
        yield table


@pytest_asyncio.fixture
async def mind(server):
    async for table in sit(server, "everyone_is_john", VOICE):
        yield table


def rolls(seat, move: Move) -> list:
    return [x for x in seat.all("log") if x.get("log_type") == "roll" and x.get("action_id") == move.id]


async def test_scoundrel_sneaks_with_help(score):
    t, bran, spark = score, score.hero("Бран"), score.hero("Искра")
    deed = await Move(t, "blades.roll_action").start(t.a)
    await deed.step(t.a, "gm_set_position_effect", character_id=bran, action="prowl")
    await deed.step(t.m, "player_add_mods", position="risky", effect="standard", consequence_hint="Заметит стража")
    await deed.step(t.a, "assist_confirm", push=True, help=True, helper_character_id=spark)
    await deed.step(t.b, "prerollconfirm", accept_help=True)
    assert sheet(t, "Бран")["stress"] == 0, "до броска ничего не списано"
    await t.a.act("submit_action_step", action_id=deed.id, input={"canvas_seed": PNG})
    await eventually(lambda: deed.now()["stageKey"] in ("mitigate", "wrap_up"), what="бросок")
    roll = deed.now()["context"]["roll"]
    assert len(roll["rolls"]) == 4 and roll["best"] == max(roll["rolls"])
    await eventually(lambda: sheet(t, "Бран")["stress"] == 2 and sheet(t, "Искра")["stress"] == 1, what="стресс")
    if deed.now()["stageKey"] == "mitigate":
        await deed.step(t.a, "resist", choice="resist")
        await deed.step(t.a, "wrap_up", attribute="prowess", canvas_seed=PNG)
        cost = deed.now()["context"]["resist"]["stressCost"]
        await eventually(lambda: sheet(t, "Бран")["stress"] == 2 + cost, what="цена сопротивления")
    await deed.step(t.m, "completed", summary="Прошёл по крыше")
    want = 2 if deed.now()["context"]["resist"] else 1
    await eventually(lambda: len(rolls(t.a, deed)) == want, what="броски в журнале")
    await t.settle()


async def test_voices_fight_for_john(mind):
    t, seats = mind, {mind.hero("Бран"): mind.a, mind.hero("Искра"): mind.b}
    bid = await Move(t, "grudge.roll_initiative").start(t.m)
    await bid.step(t.a, "initiative.bet", spend_tokens=2)
    await bid.step(t.b, "initiative.tie_canvas", spend_tokens=2)
    for again in range(5):  # на d20 тоже бывает поровну, а тот же рисунок даст тот же бросок
        for _ in seats:
            state = bid.now()["context"]
            turn = state["currentIndex"]
            await seats[state["order"][turn]["entityId"]].act("submit_action_step", action_id=bid.id, input={"canvas_seed": PNG + "A" * 4 * again})
            await eventually(lambda n=turn: bid.now()["context"]["currentIndex"] != n, what="очередь бросать")
        first, second = (b["tieResult"] for b in bid.now()["context"]["order"])
        if first != second:
            break
        await bid.step(t.m, "initiative.tie_canvas", action="reroll")
    await bid.step(t.m, "initiative.result", action="confirm")
    await bid.step(t.m, "completed")

    order = bid.now()["context"]["order"]
    winner = max(order, key=lambda b: b["tieResult"])
    leader = seats[winner["entityId"]]

    def charge() -> str | None:
        return (t.m.scene(t.scene_id).get("data") or {}).get("character_id")

    await eventually(lambda: charge() == winner["entityId"], what="кто управляет Джоном")
    await eventually(lambda: sheet(t, winner["name"])["tokens"] == 3, what="ставка списана")

    act = await Move(t, "everyone_is_john.perform_action").start(t.m)
    await act.step(leader, "john.action.gm_review", description="Выломать дверь", spend_tokens=1, has_profession=True)
    await act.step(t.m, "john.action.declare", decision="return", comment="Какую дверь?")
    await act.step(leader, "john.action.gm_review", description="Выломать дверь кухни", spend_tokens=1, has_profession=True)
    await act.step(t.m, "john.action.canvas", decision="approve")
    await act.step(leader, "john.action.result", canvas_seed=PNG)
    entry = act.now()["context"]["entry"]
    assert entry["dice_count"] == len(entry["dice_results"]) == 9 and entry["success"] == (6 in entry["dice_results"])
    await act.step(t.m, "completed")
    if entry["success"]:
        await eventually(lambda: sheet(t, winner["name"])["tokens"] == 2, what="жетон за действие")
        assert charge() == winner["entityId"]
    else:
        await eventually(lambda: not charge(), what="Джон свободен")
    await eventually(lambda: len(rolls(leader, act)) == 1, what="бросок в журнале")
    await t.settle()
