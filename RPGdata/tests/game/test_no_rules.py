"""Сценарий без системы правил: диалог создания это позволяет, значит, играть по нему тоже можно."""

from __future__ import annotations

import uuid

import asyncpg
import pytest
from stand import TEST_DB, eventually, pg_dsn
from world import Table

pytestmark = pytest.mark.asyncio


async def test_game_without_rules_goes_to_the_end(server):
    t = Table(server)
    try:
        await t.gather()
        conn = await asyncpg.connect(pg_dsn(TEST_DB))
        try:
            await conn.execute("UPDATE scenario SET rule_id_str = NULL WHERE id = $1", uuid.UUID(t.prep.id))
        finally:
            await conn.close()
        await t.start()
        assert t.m.init and t.a.init and t.b.init
        village = await t.open_scene("Деревня")
        await t.m.act("move_character_to_scene", scene_id=village, character_id=t.hero("Бран"))
        for path in (f"/session/{t.session_id}/visible", f"/scenarios/{t.launched_id}"):
            seen = await t.gm.http.get(path)
            assert seen.status_code == 200, (path, seen.text)
        code = (t.m.init.get("observers") or [{}])[0].get("code")
        if code:
            assert (await t.gm.http.get(f"/session-obs/theme/{code}")).status_code == 200
        done = await t.gm.http.post(f"/session/{t.session_id}/finish", json={"forced": False})
        assert done.status_code == 200, done.text
        await eventually(lambda: any(m.get("msg_type") == "session_finished" for m in t.a.messages), what="конец у игрока")
    finally:
        await t.close()
