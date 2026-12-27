"""Тема оформления сценария: заготовка → лобби → копия → стол и экран наблюдателя, архив."""

from __future__ import annotations

import uuid

import httpx
import pytest
import world
from stand import Person, eventually

pytestmark = pytest.mark.asyncio


async def put(gm: Person, scenario: str, **form):
    return await gm.http.put(f"/scenarios/{scenario}", data={"name": "Тракт", "rule_id_str": "dungeon_world", **form})


async def test_scenario_theme_is_stored(server):
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    try:
        for wrong in ("Готика", "a b", "x" * 33, "<script>"):
            bad = await gm.http.post("/scenarios", json={"name": "Кривой", "theme": wrong})
            assert bad.status_code == 422 and bad.json()["detail"][0]["loc"] == ["body", "theme"], bad.text
        plain = await gm.post("/scenarios", {"name": "Обычный", "rule_id_str": "dungeon_world"})
        assert plain["theme"] is None, plain
        sc = await gm.post("/scenarios", {"name": "Тракт", "rule_id_str": "dungeon_world", "theme": "gothic"})
        assert sc["theme"] == "gothic", sc

        # Правка без поля темы (старый клиент) её не трогает, пустая стирает, кривая не проходит.
        assert (await put(gm, sc["id"])).json()["theme"] == "gothic"
        wrong = await put(gm, sc["id"], theme="Не Тема")
        assert wrong.status_code == 422 and wrong.json()["detail"][0]["loc"] == ["body", "theme"], wrong.text
        assert (await put(gm, sc["id"], theme="")).json()["theme"] is None
        assert (await put(gm, sc["id"], theme="neon", color="#3b82f6")).json()["theme"] == "neon"
        assert (await put(gm, sc["id"], color="")).json()["theme"] == "neon", "цвет темы не касается"

        packed = await gm.http.get(f"/scenarios/{sc['id']}/export/archive")
        assert packed.status_code == 200, packed.text
        await gm.http.delete(f"/scenarios/{sc['id']}")
        back = await gm.http.post("/scenarios/import/archive", files={"file": ("x.zip", packed.content, "application/zip")})
        assert back.status_code == 200 and back.json()["imported"], back.text
        assert (await gm.get(f"/scenarios/{back.json()['id']}"))["theme"] == "neon"
    finally:
        await gm.close()


async def test_table_wears_scenario_theme(server):
    table = await world.Table(server).gather()
    stranger = await Person(server, f"Чужой {uuid.uuid4().hex[:6]}").sign_up()
    try:
        assert (await put(table.gm, table.prep.id, theme="steampunk")).status_code == 200
        lobby = (await table.gm.post("/lobby", {"name": "Проба", "max_players": 4}))["id"]
        gm = await table.gm.lobby(lobby, "master")
        await gm.send("select_scenario", scenario_id=table.prep.id)
        await eventually(lambda: gm.state["scenario"]["theme"] == "steampunk", what="тема видна в лобби")
        await gm.close()
        # Тему сменили после выбора сценария: лобби хранит слепок, но тему показывает нынешнюю.
        assert (await put(table.gm, table.prep.id, theme="noir")).status_code == 200
        gm = await table.gm.lobby(lobby, "master")
        await eventually(lambda: gm.state["scenario"]["theme"] == "noir", what="новая тема в лобби")
        await gm.close()
        assert (await put(table.gm, table.prep.id, theme="steampunk")).status_code == 200

        await table.start()
        for person in (table.gm, table.p1):
            assert await person.get(f"/session/{table.session_id}/theme") == {"theme": "steampunk"}
        denied = await stranger.http.get(f"/session/{table.session_id}/theme")
        assert denied.status_code == 403, denied.text
        assert (await table.gm.http.get(f"/session/{uuid.uuid4()}/theme")).status_code == 404

        # Экран наблюдателя входит по коду, без учётной записи.
        await table.m.act("create_observer")
        code = await eventually(lambda: table.m.init["observers"], what="код наблюдателя")
        async with httpx.AsyncClient(base_url=server.http, timeout=30) as nobody:
            seen = await nobody.get(f"/session-obs/theme/{code[0]['code']}")
            assert seen.status_code == 200 and seen.json() == {"theme": "steampunk"}, seen.text
            assert (await nobody.get("/session-obs/theme/NOPE42")).status_code == 404
            assert (await nobody.get(f"/session/{table.session_id}/theme")).status_code == 401
    finally:
        await stranger.close()
        await table.close()
