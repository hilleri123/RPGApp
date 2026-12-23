"""Отметка последней правки: по ней список сценариев ставит свежие наверх."""

from __future__ import annotations

from datetime import datetime, timezone

import asyncpg
import pytest
import world
from stand import TEST_DB, pg_dsn

pytestmark = pytest.mark.asyncio

OLD = datetime(2020, 1, 1, tzinfo=timezone.utc)


async def _sql(query: str, *args):
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        return await conn.fetchval(query, *args)
    finally:
        await conn.close()


async def test_prep_edit_is_marked_and_launched_copy_is_not(table):
    prep = table.prep.id
    launched = str(await _sql("SELECT scenario_id FROM game_session WHERE id = $1::uuid", table.session_id))
    assert launched != prep

    for sid in (prep, launched):
        await _sql("UPDATE scenario SET edited_at = $2 WHERE id = $1::uuid", sid, OLD)

    await world.add_npc(table.gm, prep, "Мельник")
    await world.add_npc(table.gm, launched, "Мельник")

    # Страница берётся до проверки прав, а заготовок на стенде за сотню: просим все.
    listed = {s["id"]: s for s in await table.gm.get("/scenarios?limit=100000")}
    assert listed[prep]["edited_at"] > "2021", "правка заготовки отмечена"
    assert listed[prep]["created"]
    assert str(await _sql("SELECT edited_at FROM scenario WHERE id = $1::uuid", launched)).startswith("2020"), \
        "игра и правки запущенной копии заготовку свежей не делают"
