"""За столом действуют одновременно: ничья правка не должна пропасть."""

from __future__ import annotations

import asyncio
import uuid

import asyncpg
import pytest
from stand import TEST_DB, eventually, pg_dsn

pytestmark = pytest.mark.asyncio


async def _together(*pending) -> None:
    """Отправить разом и дождаться, что каждое действие принято."""
    sent = await asyncio.gather(*(seat.send(kind, **body) for seat, kind, body in pending))
    for (seat, kind, _), msg_id in zip(pending, sent):
        answer = await seat.ack(msg_id)
        assert answer["ok"], f"{seat.person.name}: {kind} отклонено"


async def _second_window(table):
    """Вторая вкладка мастера: её действия обрабатываются параллельно с первой."""
    seat = await table.gm.sit(table.session_id, "master")
    table.seats.append(seat)
    return seat


async def test_volume_does_not_undo_scene_move(table):
    village = await table.open_scene("Деревня")
    forest = await table.open_scene("Лес")
    window = await _second_window(table)
    bran = table.hero("Бран")
    for step in range(12):
        target = (forest, village)[step % 2]
        await _together(
            (table.m, "move_character_to_scene", {"scene_id": target, "character_id": bran}),
            (window, "audio_command_set_volume", {"volume": 0.1 + step / 20}),
        )
        await table.settle()
        where = [s["id"] for s in table.m.all("scene") if bran in s["character_ids"]]
        assert where == [target], f"шаг {step}: громкость отменила переход"


async def test_two_windows_fill_one_scene(table):
    scene = await table.open_scene("Лес")
    window = await _second_window(table)
    pairs = [("Гоблин", "Меч"), ("Волк", "Факел"), ("Староста", "Сундук")]
    for npc, item in pairs:
        await _together(
            (table.m, "move_to_scene", {"scene_id": scene, "npc_id": table.npc(npc)}),
            (window, "move_to_scene", {"scene_id": scene, "item_id": table.prep_item(item)}),
        )
    await table.settle()
    private = table.m.scene(scene)["private"]
    assert len(private["npc_ids"]) == 3, "NPC, добавленный одновременно с предметом, пропал"
    assert len(private["item_ids"]) == 3, "предмет, добавленный одновременно с NPC, пропал"


async def test_everyone_writes_at_once(table):
    scene = await table.open_scene("Деревня")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=scene, character_id=table.hero(hero))
    note = {"text": "x", "tags": ["task"]}
    for step in range(6):
        await _together(
            (table.a, "dispatch_note", {"note": {"name": f"А{step}", **note}}),
            (table.b, "dispatch_note", {"note": {"name": f"Б{step}", **note}}),
            (table.m, "create_observer", {}),
        )
    await eventually(lambda: len(table.m.init["observers"]) == 6, what="шесть кодов наблюдателя")
    names = await eventually(
        lambda: (lambda n: n if len(n) == 12 else None)(
            sorted(d["note"]["name"] for d in table.m.init["dispatches"])),
        what="все двенадцать сообщений игроков дошли до мастера")
    assert names == sorted([f"А{i}" for i in range(6)] + [f"Б{i}" for i in range(6)])


async def test_money_is_neither_lost_nor_printed(table):
    bran, iskra = table.hero("Бран"), table.hero("Искра")
    for hero in (bran, iskra):
        await table.m.act("wallet_adjust", character_id=hero, currency="coin", amount=100)
    for _ in range(10):
        await _together(
            (table.a, "wallet_transfer", {"to_character_id": iskra, "currency": "coin", "amount": 7}),
            (table.b, "wallet_transfer", {"to_character_id": bran, "currency": "coin", "amount": 3}),
        )
    await table.settle()
    purses = {w["character_id"]: w for w in table.m.all("wallet")}
    amount = lambda hero: purses[hero]["balances"]["coin"]  # noqa: E731
    assert (amount(bran), amount(iskra)) == (60, 140)


async def test_change_committed_late_is_still_delivered(table):
    """Номер в журнале выдан раньше, а запись зафиксирована позже соседней."""
    scene = await table.open_scene("Лес")
    wolf = table.npc("Волк")
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        slow = conn.transaction()
        await slow.start()
        await conn.execute("UPDATE npc SET name = 'Вожак' WHERE id = $1", uuid.UUID(wolf))
        await table.m.act("set_scene_time", scene_id=scene, time="1200-05-01T10:00:00")
        await eventually(lambda: table.m.scene(scene)["datetime"], what="время сцены у мастера")
        await slow.commit()
    finally:
        await conn.close()
    await eventually(lambda: table.m.one("npc", wolf)["name"] == "Вожак", what="поздно записанное имя НПС")
