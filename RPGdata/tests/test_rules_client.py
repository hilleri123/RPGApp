"""Клиент сервиса правил: броски, рисунки, обрывы."""

from __future__ import annotations

import json

import httpx
import pytest

from app.rules import client as module
from app.rules.client import RulesClient, RulesUnavailable
from app.services.roll_service import RollSpec, roll_from_seed

pytestmark = pytest.mark.asyncio

PNG = "data:image/png;base64," + "A" * 5000
DONE = {"ok": True, "issues": [], "operations": []}


def client(answer) -> tuple[RulesClient, list[dict]]:
    seen: list[dict] = []

    def handle(request: httpx.Request) -> httpx.Response:
        seen.append(json.loads(request.content))
        done = answer(seen[-1])
        return done if isinstance(done, httpx.Response) else httpx.Response(200, json=done)

    return RulesClient(httpx.MockTransport(handle)), seen


async def test_core_rolls_and_asks_again():
    def answer(request: dict) -> dict:
        seed = request["input"]["roll_seed"]
        if "hit" not in request["rolls"]:
            return {"ok": True, "need": [{"id": "hit", "seed": seed, "expression": "2d6"}]}
        return {**DONE, "workflow": {"context": {"seed": seed, "total": request["rolls"]["hit"]["total"]}}}

    rules, seen = client(answer)
    done = await rules.turn("dungeon_world", "submit", {"actionKey": "x", "input": {"roll_seed": PNG}})

    expected = roll_from_seed(PNG, RollSpec(expression="2d6"))
    assert done["workflow"]["context"] == {"seed": PNG, "total": expected.total}, "рисунок вернулся на место"
    assert len(seen) == 2 and seen[0]["system"] == "dungeon_world" and seen[0]["kind"] == "submit"
    assert all("data:image" not in json.dumps(request) for request in seen), "картинка не уходит в правила"


@pytest.mark.parametrize("answer", [
    lambda _r: httpx.Response(500, json={"detail": "Ошибка в правилах"}),
    lambda _r: httpx.Response(200, text="не JSON"),
    lambda _r: {"ok": True, "need": [{"id": "a", "seed": "s", "expression": "1d6"}]},
], ids=["500", "мусор", "бесконечные броски"])
async def test_broken_rules(answer):
    with pytest.raises(RulesUnavailable):
        await client(answer)[0].turn("dungeon_world", "submit", {"input": {}})


async def test_silent_rules(monkeypatch):
    import asyncio

    async def hang(_request):
        await asyncio.sleep(30)

    monkeypatch.setattr(module, "TURN_SECONDS", 0.05)
    with pytest.raises(RulesUnavailable):
        await RulesClient(httpx.MockTransport(hang)).turn("dungeon_world", "start", {"input": None})


async def test_remembered_answer_outlives_the_service():
    replies = [httpx.Response(200, json={"fields": ["hp"]}), httpx.Response(502)]
    rules, seen = client(lambda _request: replies[min(len(seen), 2) - 1])
    first = await rules.remembered("/card", {"system": "dungeon_world", "kind": "schema", "entity": "npc"})
    first["fields"].append("чужая правка")
    again = await rules.remembered("/card", {"entity": "npc", "kind": "schema", "system": "dungeon_world"})
    assert again == {"fields": ["hp"]} and len(seen) == 2
    with pytest.raises(RulesUnavailable):
        await rules.remembered("/card", {"system": "dungeon_world", "kind": "schema", "entity": "item"})


async def test_buttons_do_not_wait_for_a_stuck_service():
    broken = True
    rules, seen = client(lambda _request: httpx.Response(502) if broken else httpx.Response(200, json={"gm": []}))
    for _ in range(3):
        with pytest.raises(RulesUnavailable):
            await rules.glance("/scene", {})
    assert len(seen) == 1, "после сбоя кнопки не переспрашивают"
    broken = False
    await rules.ask("/card", {})
    assert await rules.glance("/scene", {}) == {"gm": []}, "ответил — снова спрашиваем"
