"""Игрок не может действовать за мастера и не видит скрытого."""

from __future__ import annotations

import json
import uuid

import asyncpg
import pytest
from stand import TEST_DB, Person, eventually, pg_dsn
from test_actions import known_actions
from world import comparable, difference

pytestmark = pytest.mark.asyncio


def _everything(seat) -> str:
    return json.dumps([seat.init, seat.messages, list(seat.objects.values())], ensure_ascii=False)


def _where(text: str, node, path: str = "") -> list[str]:
    """Пути к полям, в которых встретился текст."""
    if isinstance(node, dict):
        return [hit for key, value in node.items() for hit in _where(text, value, f"{path}.{key}")]
    if isinstance(node, list):
        return [hit for i, value in enumerate(node) for hit in _where(text, value, f"{path}[{i}]")]
    return [path] if isinstance(node, str) and text in node else []


async def _scene(table):
    village, forest = await table.open_scene("Деревня"), await table.open_scene("Лес")
    for hero in ("Бран", "Искра"):
        await table.m.act("move_character_to_scene", scene_id=village, character_id=table.hero(hero))
    await table.m.act("make_element_public", scene_id=village, npc_id=table.npc("Староста"), public=True)
    await table.m.act("move_to_scene", scene_id=village, npc_id=table.npc("Волк"))
    await table.m.act("move_to_scene", scene_id=village, item_id=table.item("Сундук"))
    await table.settle()
    return village, forest


def _body(table, village: str, forest: str) -> dict:
    """Все поля, какие встречаются у мастерских действий, с настоящими id."""
    bran = table.hero("Бран")
    return {
        "scene_id": village, "to_scene_id": forest, "location_id": table.place("Лес"), "character_id": bran,
        "npc_id": table.npc("Волк"), "item_id": table.item("Сундук"), "entity_type": "npc",
        "entity_id": table.npc("Староста"), "public": True, "is_dead": True, "is_visible": True, "hidden": True,
        "side": "private", "data": {"взлом": 1}, "value": True, "time": "1300-01-01T00:00:00", "slot": None,
        "polygon_id": uuid.uuid4(), "canvas_id": uuid.uuid4(), "overlay_id": uuid.uuid4(), "overlay": {},
        "map_grid": {"cols": 1}, "exposition_id": uuid.uuid4(), "to_character_id": table.hero("Искра"),
        "from_character_id": bran, "currency": "coin", "from_currency": "coin", "to_currency": "coin",
        "amount": 5, "reason": "", "name": "взлом", "container_id": uuid.uuid4(), "to_container_id": uuid.uuid4(),
        "obstacle": {"name": "взлом"}, "npc": {"name": "взлом"}, "item": {"name": "взлом"},
        "location": {"name": "взлом"}, "character": {"id": bran}, "note": {"name": "взлом"},
        "notifications_ids": [], "note_id": uuid.uuid4(), "text": "взлом", "reply_id": uuid.uuid4(),
        "dispatch_id": uuid.uuid4(), "status": "completed", "counter": {"name": "взлом"},
        "counter_id": uuid.uuid4(), "action_key": "common.free_dice_roll", "action_id": uuid.uuid4(), "input": {},
        "observer": {"code": "AAAAAA"}, "code": "AAAAAA", "settings": {"edit_scenario": True}, "kind": "npc",
        "object_id": uuid.uuid4(), "command": "play", "entry_id": str(uuid.uuid4()), "volume": 1.0,
        "position_sec": 1.0, "audio_track_id": uuid.uuid4(), "player_id": table.m.init["players"][0]["id"],
        "color": "#000000",
    }


async def test_player_cannot_act_as_master(table):
    village, forest = await _scene(table)
    body = _body(table, village, forest)
    before = [comparable(seat.objects) for seat in table.seats]
    shell = {k: v for k, v in table.m.init.items()}
    for _, kind in sorted(a for a in known_actions() if a[0] == "master"):
        fields = {k: v for k, v in body.items() if v is not None}
        await table.a.refuse(kind, role="master", **fields)
    await table.settle()
    for seat, old in zip(table.seats, before):
        new = comparable(seat.objects)
        assert new == old, difference(old, new)
    assert table.m.init == shell
    assert not table.a.closed_by_server


async def test_player_cannot_touch_others(table):
    village, _ = await _scene(table)
    a, m = table.a, table.m
    await m.act("wallet_adjust", character_id=table.hero("Бран"), currency="coin", amount=10)
    note = table.find("note", "Слух")
    await a.refuse("take_item", item_id=table.item("Сундук"))
    await a.refuse("take_item", item_id=table.prep_item("Лук"))
    await a.refuse("drop_item", item_id=table.prep_item("Лук"))
    await a.refuse("edit_note", note_id=note, note={"name": "взлом", "tags": ["task"]})
    await a.refuse("change_note_status", note_id=note, status="pending")
    await a.refuse("note_shown", note_id=note, characters_ids=[table.hero("Искра")])
    await a.refuse("add_message_reply", note_id=note, text="вижу")
    await a.refuse("wallet_transfer", to_character_id=table.hero("Искра"), currency="coin", amount=-5)
    await a.refuse("wallet_transfer", to_character_id=table.hero("Искра"), currency="coin", amount=11)
    await a.refuse("player_replace_character", character_id=table.hero("Искра"))
    chest = next(b["id"] for b in m.all("inventory") if b["owner_id"] == table.hero("Искра"))
    await a.refuse("move_to_container", item_id=table.prep_item("Меч"), to_container_id=chest)


async def test_secrets_never_reach_players(table):
    village, forest = await _scene(table)
    wolf, chest = table.npc("Волк"), table.item("Сундук")
    for target in (forest, village):
        await table.m.act("move_character_to_scene", scene_id=target, character_id=table.hero("Бран"))
        await table.settle()
    for seat in (table.a, table.b):
        text = _everything(seat)
        others = [s.person.email for s in table.seats if s is not seat]
        assert not [w for e in others for w in _where(e, [seat.init, seat.messages, list(seat.objects.values())])]
        assert "тайна" not in text, "описание для мастера ушло игроку"
        assert wolf not in text and "Волк" not in text, "скрытый НПС виден игроку"
        assert chest not in text and "Сундук" not in text, "скрытый предмет виден игроку"
        assert "В лесу неспокойно" not in text, "заметка мастера видна игроку"
        rows = await seat.person.get(
            f"/session/{table.session_id}/objects", params={"ids": f"npc:{wolf},game_item:{chest},scene:{forest}"})
        assert rows == [], "тело скрытого объекта отдаётся по прямому запросу"


async def test_stranger_is_not_let_in(table):
    from stand import Person

    stranger = await Person(table.server, f"Чужой {uuid.uuid4().hex[:6]}").sign_up()
    table.people.append(stranger)
    for path in ("visible", "objects?ids=npc:" + table.npc("Волк")):
        done = await stranger.http.get(f"/session/{table.session_id}/{path}")
        assert done.status_code == 403, done.text
    seat = await stranger.sit(table.session_id, "player")
    assert (await eventually(lambda: seat.refused))["reason"] == "not_member"


async def test_stranger_master_cannot_export_a_scenario(table):
    """Выгрузка содержит тайны мастера: знать id чужого сценария мало."""
    other = await Person(table.server, f"Чужой мастер {uuid.uuid4().hex[:8]}").sign_up(master=True)
    try:
        for scenario_id in (table.prep.id, table.launched_id):
            for kind in ("pdf", "archive"):
                done = await other.http.get(f"/scenarios/{scenario_id}/export/{kind}")
                assert done.status_code == 403, f"{kind}: {done.status_code}"
        assert (await other.http.get(f"/scenarios/{uuid.uuid4()}/export/pdf")).status_code == 404
    finally:
        await other.close()
    own = await table.gm.http.get(f"/scenarios/{table.prep.id}/export/pdf")
    assert own.status_code == 200 and own.content.startswith(b"%PDF"), own.text[:300]


async def test_player_who_is_also_a_master_cannot_export_the_game(table):
    """За этим столом он игрок, хотя у себя и ведёт игры."""
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        await conn.execute('UPDATE "user" SET can_be_master = true WHERE id = $1', uuid.UUID(table.p1.id))
    finally:
        await conn.close()
    for kind in ("pdf", "archive"):
        done = await table.p1.http.get(f"/scenarios/{table.launched_id}/export/{kind}")
        assert done.status_code == 403, f"{kind}: {done.status_code}"
        own = await table.gm.http.get(f"/scenarios/{table.launched_id}/export/{kind}")
        assert own.status_code == 200, own.text[:300]


async def test_lobby_member_reads_card_schema_but_not_the_scenario(table):
    """Схема карточки — поля правил; игроку лобби она нужна до игры. Сам сценарий — нет."""
    stranger = await Person(table.server, f"Чужой {uuid.uuid4().hex[:6]}").sign_up()
    table.people.append(stranger)
    prep = table.prep.id

    member = await table.p1.http.get(f"/scenarios/{prep}/character/schema")
    assert member.status_code == 200, member.text
    assert (await table.p1.http.get(f"/scenarios/{prep}")).status_code == 403, "сценарий игроку закрыт"

    outsider = await stranger.http.get(f"/scenarios/{prep}/character/schema")
    assert outsider.status_code == 403, outsider.text
