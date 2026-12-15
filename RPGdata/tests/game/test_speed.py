"""Скорость на сценарии размером с настоящий: около 300 объектов, 100 действий подряд.

Время считается от отправки действия мастером до того, как у каждого, кого оно
касается, в копии стола лежит новое тело, а не до подтверждения сервера.
"""

from __future__ import annotations

import asyncio
import statistics
import time

import pytest
from stand import eventually
from world import Table, add_item, add_npc, add_place

pytestmark = pytest.mark.asyncio

CHANGE_P95_SEC = 0.5
MOVE_MAX_SEC = 1.0
# Замер: 19 КБ и 13 строк журнала на два перехода. Запас втрое, весь стол — сотни килобайт.
MOVE_TRAFFIC_BYTES = 60 * 1024
MOVE_CHANGES = 40


async def _fill(table: Table, *, places: int = 40, npcs: int = 90, items: int = 120, notes: int = 50) -> None:
    gm, sid = table.gm, table.prep.id
    story = "Длинное описание, какое пишут в настоящем сценарии. " * 12
    jobs = [add_place(gm, sid, f"Место {i}") for i in range(places)]
    jobs += [add_npc(gm, sid, f"Житель {i}") for i in range(npcs)]
    jobs += [add_item(gm, sid, f"Вещь {i}") for i in range(items)]
    jobs += [gm.post(f"/scenarios/{sid}/notes", {"name": f"Запись {i}", "text": story, "tags": []}) for i in range(notes)]
    for start in range(0, len(jobs), 8):
        await asyncio.gather(*jobs[start:start + 8])


def _report(title: str, took: list[float]) -> float:
    """Печатает разброс (видно с ключом -s) и отдаёт время, в которое уложились 95%."""
    took = sorted(took)
    p95 = took[int(len(took) * 0.95) - 1]
    print(f"\n{title}: {len(took)} шт., середина {statistics.median(took) * 1000:.0f} мс, "
          f"95% до {p95 * 1000:.0f} мс, худшее {took[-1] * 1000:.0f} мс", end="")
    return p95


async def test_hundred_actions_on_a_big_scenario(server):
    table = Table(server)
    try:
        await table.gather()
        await _fill(table)
        await table.start()
        village, forest = await table.open_scene("Деревня"), await table.open_scene("Лес")
        bran, spark, goblin = table.hero("Бран"), table.hero("Искра"), table.npc("Гоблин")
        for hero in (bran, spark):
            await table.m.act("move_character_to_scene", scene_id=village, character_id=hero)
        for scene in (village, forest):
            await table.m.act("make_element_public", scene_id=scene, npc_id=goblin, public=True)
        await table.settle()
        print(f"\nобъектов у мастера: {len(table.m.objects)}", end="")

        async def timed(check, kind: str, **body) -> float:
            began = time.monotonic()
            await table.m.send(kind, **body)
            await eventually(check, what=kind, step=0.005)
            return time.monotonic() - began

        def coins(seat) -> int:
            purse = next((w for w in seat.all("wallet") if w["character_id"] == bran), None)
            return purse["balances"].get("coin", 0) if purse else 0

        changes, moves, traffic, storms = [], [], [], []
        here, there = village, forest
        for i in range(20):
            changes.append(await timed(
                lambda: coins(table.m) == coins(table.a) == i + 1,
                "wallet_adjust", character_id=bran, currency="coin", amount=1))
            for public in (False, True):
                changes.append(await timed(
                    lambda: all((goblin in s.scene(here)["public"]["npc_ids"]) is public for s in table.seats)
                    and all((s.one("npc", goblin) is not None) is public for s in (table.a, table.b)),
                    "make_element_public", scene_id=here, npc_id=goblin, public=public))
            await table.settle()
            before = [(s.fetched_bytes, s.changes, s.snapshots) for s in table.seats]
            for hero, seat in ((bran, table.a), (spark, table.b)):
                moves.append(await timed(
                    lambda: seat.one("scene", there) and not seat.one("scene", here)
                    and seat.one("location", seat.scene(there)["location_id"]) and seat.one("npc", goblin)
                    and hero in table.m.scene(there)["character_ids"],
                    "move_character_to_scene", scene_id=there, character_id=hero))
            await asyncio.sleep(0.4)
            for seat, (fetched, count, snaps) in zip(table.seats, before):
                traffic.append(seat.fetched_bytes - fetched)
                storms.append(seat.changes - count)
                assert seat.snapshots == snaps, "переход не перевыгружает весь стол"
            here, there = there, here
        p95 = _report("изменения", changes)
        _report("переходы", moves)
        print(f"\nна два перехода одному человеку: до {max(traffic) // 1024} КБ, до {max(storms)} изменений в журнале")
        assert p95 < CHANGE_P95_SEC
        assert max(moves) < MOVE_MAX_SEC
        assert max(traffic) < MOVE_TRAFFIC_BYTES and max(storms) < MOVE_CHANGES
        await table.settle()
    finally:
        await table.close()
