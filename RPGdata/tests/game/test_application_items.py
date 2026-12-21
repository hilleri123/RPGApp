"""Предметы в заявке: игрок пишет пожелание, мастер выдаёт копии шаблонов."""

from __future__ import annotations

import asyncpg
import pytest
import world
from stand import TEST_DB, pg_dsn

pytestmark = pytest.mark.asyncio


async def _inventory(character_id: str) -> list[tuple[str, str, int]]:
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        rows = await conn.fetch(
            """SELECT g.id::text, g.name, ii.qty FROM inventory_item ii
               JOIN inventory i ON i.id = ii.inventory_id
               JOIN game_item g ON g.id = ii.item_id
               WHERE i.character_id = $1::uuid ORDER BY g.name""",
            character_id,
        )
        return [(r["id"], r["name"], r["qty"]) for r in rows]
    finally:
        await conn.close()


async def test_master_grants_template_copies_and_takes_them_back(server):
    before = server.tracebacks()
    table = world.Table(server)
    try:
        await table.gather(extras=True)
        rope = table.prep.templates["item"]
        app = await table.p1.post("/applications", {
            "rule_id_str": "dungeon_world", "name": "Лучник", "data": {},
            "reviewer_id": table.gm.id, "items_wish": "Верёвку и что-нибудь от волков",
        })
        assert app["items_wish"] == "Верёвку и что-нибудь от волков"
        hero = app["player_character_id"]

        # Игроку выдавать нечем: такой ручки у него нет.
        denied = await table.p1.http.post(f"/master/applications/{app['id']}/grant-item", json={"item_id": rope})
        assert denied.status_code == 403, denied.text

        first = await table.gm.post(f"/master/applications/{app['id']}/grant-item", {"item_id": rope})
        second = await table.gm.post(f"/master/applications/{app['id']}/grant-item", {"item_id": rope})
        assert first["item"]["name"] == second["item"]["name"] == "Верёвка"
        copy = first["item_id"]
        assert copy != rope and second["item_id"] == copy, "одинаковые копии ложатся в одну стопку"

        # Шаблон остался в наборе, у персонажа — своя стопка из двух.
        templates = await table.gm.get(f"/scenarios/{table.prep.id}/template_items")
        assert [r["id"] for r in templates] == [rope]
        assert await _inventory(hero) == [(copy, "Верёвка", 2)]

        seen = await table.gm.get(f"/master/applications/{app['id']}")
        assert {g["item"]["name"] for g in seen["granted_items"]} == {"Верёвка"}
        assert seen["items_wish"] == "Верёвку и что-нибудь от волков"

        gone = await table.gm.http.delete(f"/master/applications/{app['id']}/grant-item/{first['id']}")
        assert gone.status_code == 204, gone.text
        assert await _inventory(hero) == [(copy, "Верёвка", 1)]

        # Одобрение не плодит повторных копий.
        await table.gm.post(f"/master/applications/{app['id']}/approve-and-create")
        assert await _inventory(hero) == [(copy, "Верёвка", 1)]

        gone = await table.gm.http.delete(f"/master/applications/{app['id']}/grant-item/{second['id']}")
        assert gone.status_code == 204, gone.text
        assert await _inventory(hero) == []
    finally:
        await table.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()
