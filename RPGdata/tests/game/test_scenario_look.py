"""Картинка и цвет сценария, вид объектов в поиске (комментарии с дев-стенда 25.12)."""

from __future__ import annotations

import uuid

import pytest
from stand import Person
from world import add_npc

pytestmark = pytest.mark.asyncio

PNG = (b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89"
       b"\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")


async def test_scenario_color_and_icon(server):
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    bad = await gm.http.post("/scenarios", json={"name": "Кривой", "color": "красный"})
    assert bad.status_code == 422 and bad.json()["detail"][0]["loc"] == ["body", "color"], bad.text
    sc = await gm.post("/scenarios", {"name": "Тракт", "rule_id_str": "dungeon_world", "color": "#22C55E"})
    assert sc["color"] == "#22c55e" and sc["icon_url"] is None, sc

    async def put(**form):
        files = {"icon": ("icon.png", PNG, "image/png")} if form.pop("icon", False) else None
        return await gm.http.put(f"/scenarios/{sc['id']}", data={"name": "Тракт", **form}, files=files)

    # Правка без поля цвета (старый клиент) цвет не трогает; с картинкой — кладёт её на наш диск.
    done = await put(intro="дорога", icon=True)
    assert done.status_code == 200, done.text
    assert done.json()["color"] == "#22c55e" and done.json()["icon_url"], done.json()
    icon = done.json()["icon_url"]
    assert (await gm.http.get(icon.split("/api", 1)[-1] if "/api" in icon else icon)).status_code == 200

    assert (await put(color="#3B82F6")).json()["color"] == "#3b82f6"
    wrong = await put(color="blue")
    assert wrong.status_code == 422 and wrong.json()["detail"][0]["loc"] == ["body", "color"], wrong.text
    cleared = (await put(color="")).json()
    assert cleared["color"] is None and cleared["icon_url"] == icon, "пустой цвет стирает, картинка остаётся"
    await put(color="#ec4899")

    listed = {s["id"]: s for s in await gm.get("/scenarios?limit=100000")}
    assert listed[sc["id"]]["color"] == "#ec4899" and listed[sc["id"]]["icon_url"] == icon

    # Запущенный сценарий — копия: и цвет, и картинка с ним.
    launched = (await gm.post("/launched-scenarios/launch", {"prep_scenario_id": sc["id"]}))["launched_scenario"]
    assert launched["color"] == "#ec4899" and launched["icon_url"] == icon, launched
    mine = {s["id"]: s for s in await gm.get("/launched-scenarios")}
    assert mine[launched["id"]]["color"] == "#ec4899"


async def test_search_hits_look_like_cards(server):
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    sc = await gm.post("/scenarios", {"name": "Лес", "rule_id_str": "dungeon_world"})
    base = f"/scenarios/{sc['id']}"
    await add_npc(gm, sc["id"], "Волк", icon_url="https://img.example/wolf.svg", img_url="https://img.example/wolf.jpg",
                  tags=["enemy"])
    await gm.post(f"{base}/fronts", {"name": "Волчья стая", "description_for_master": "", "color": "#f44336"})
    hits = {h["name"]: h for h in await gm.get(f"{base}/search?q=вол")}
    wolf, pack = hits["Волк"], hits["Волчья стая"]
    assert wolf["icon_url"] == "https://img.example/wolf.svg" and wolf["img_url"] == "https://img.example/wolf.jpg", wolf
    assert wolf["color"] is None and "enemy" in wolf["tags"], wolf
    assert pack["type"] == "front" and pack["color"] == "#f44336" and pack["img_url"] is None, pack
