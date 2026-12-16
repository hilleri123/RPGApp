"""Фото персонажа во время игры и список шаблонов сценария."""

from __future__ import annotations

import json

import pytest
import world
from stand import eventually

pytestmark = pytest.mark.asyncio

ICON = "https://example.com/bran-icon.png"
PORTRAIT = "https://example.com/bran.png"


async def test_player_changes_photo_during_the_game(table):
    bran = table.hero("Бран")
    done = await table.p1.http.put(
        f"/applications/by-character/{bran}/photos",
        data={"data": json.dumps({"icon_url": ICON, "img_url": PORTRAIT})},
    )
    assert done.status_code == 200, done.text
    assert done.json() == {"icon_url": ICON, "img_url": PORTRAIT}
    for seat in (table.m, table.a):
        await eventually(lambda s=seat: s.one("player_character", bran)["icon_url"] == ICON,
                         what=f"новое фото у {seat.person.name}")
    await table.settle()


async def test_stranger_cannot_change_photo(table):
    bran = table.hero("Бран")
    done = await table.p2.http.put(
        f"/applications/by-character/{bran}/photos", data={"data": json.dumps({"icon_url": ICON})})
    assert done.status_code == 403, done.text


async def test_template_lists_name_their_expositions(server):
    """Шаблоны, которые уже стоят в экспозиции сценария, отдаются вместе с её названием."""
    before = server.tracebacks()
    table = world.Table(server)
    try:
        await table.gather(extras=True)
        for path, name in (("template_items", "Верёвка"), ("template_npcs", "Тролль")):
            rows = await table.gm.get(f"/scenarios/{table.prep.id}/{path}")
            assert [(r["name"], r["exposure_names"]) for r in rows] == [(name, ["Засада"])]
    finally:
        await table.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()
