"""Внешний API мастера: токены, точечная правка заготовки, комментарии."""

from __future__ import annotations

import io
import uuid
from datetime import datetime, timedelta, timezone

import asyncpg
import httpx
import pytest
import pytest_asyncio
import world
from PIL import Image
from stand import TEST_DB, Person, eventually, pg_dsn

pytestmark = pytest.mark.asyncio

ALL = ["read", "write", "comments"]
ORC = {"name": "Орк", "data": {"hp": 8, "max_hp": 8, "instinct": "Грабить"}}


class Helper:
    """Помощник мастера: ходит только с токеном, без куки."""

    def __init__(self, server, token: str) -> None:
        self.http = httpx.AsyncClient(
            base_url=server.http + "/v1", timeout=30, headers={"Authorization": f"Bearer {token}"})

    async def ok(self, method: str, path: str, **kwargs):
        done = await self.http.request(method, path, **kwargs)
        assert done.status_code < 300, f"{method} {path}: {done.status_code} {done.text[:800]}"
        return done.json()

    async def fails(self, status: int, method: str, path: str, **kwargs):
        done = await self.http.request(method, path, **kwargs)
        assert done.status_code == status, f"{method} {path}: {done.status_code} {done.text[:800]}"
        return done.json().get("detail")


class Desk:
    """Мастер с заготовкой и помощник с токеном."""

    def __init__(self, server) -> None:
        self.server = server
        self.table = world.Table(server)
        self.helpers: list[Helper] = []

    async def ready(self) -> "Desk":
        await self.table.gather()
        self.gm, self.prep = self.table.gm, self.table.prep
        self.base = f"/scenarios/{self.prep.id}"
        self.ai = await self.helper()
        return self

    async def helper(self, scopes=ALL, **extra) -> Helper:
        made = await self.gm.post("/api-tokens", {"name": "Клод", "scopes": scopes, **extra})
        self.token = made
        self.helpers.append(Helper(self.server, made["token"]))
        return self.helpers[-1]

    async def close(self) -> None:
        for helper in self.helpers:
            await helper.http.aclose()
        await self.table.close()


@pytest_asyncio.fixture
async def desk(server):
    before = server.tracebacks()
    desk = Desk(server)
    try:
        yield await desk.ready()
    finally:
        await desk.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()


def picture() -> bytes:
    out = io.BytesIO()
    Image.new("RGB", (4, 4), "red").save(out, "PNG")
    return out.getvalue()


# ── токены ────────────────────────────────────────────────────────────────────

async def test_token_is_shown_once(desk):
    assert desk.token["token"].startswith("rpg_")
    [row] = await desk.gm.get("/api-tokens")
    assert "token" not in row and row["hint"] == desk.token["token"][:10]


async def test_wrong_revoked_and_expired_tokens(desk):
    alien = Helper(desk.server, "rpg_нет-такого".encode().hex())
    desk.helpers.append(alien)
    await alien.fails(401, "GET", "/me")

    await desk.ai.ok("GET", "/me")
    gone = await desk.gm.http.delete(f"/api-tokens/{desk.token['id']}")
    assert gone.status_code == 204
    await desk.ai.fails(401, "GET", "/me")

    late = await desk.helper(days=1)
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        await conn.execute("UPDATE api_token SET expires_at = $1 WHERE id = $2",
                           datetime.now(timezone.utc) - timedelta(minutes=1), uuid.UUID(desk.token["id"]))
    finally:
        await conn.close()
    await late.fails(401, "GET", "/me")


async def test_cookie_does_not_open_the_api_and_token_does_not_open_the_site(desk):
    assert (await desk.gm.http.get("/v1/me")).status_code == 401
    site = httpx.AsyncClient(base_url=desk.server.http, headers={"Authorization": f"Bearer {desk.token['token']}"})
    async with site:
        assert (await site.get("/api-tokens")).status_code in (401, 403)
        assert (await site.get(desk.base)).status_code in (401, 403)


async def test_player_cannot_issue_a_token(desk):
    done = await desk.table.p1.http.post("/api-tokens", json={"name": "x", "scopes": ["read"]})
    assert done.status_code == 403, done.text


async def test_someone_elses_token_and_scenario_are_hidden(desk):
    other = await Person(desk.server, f"Чужой {uuid.uuid4().hex[:8]}").sign_up(master=True)
    try:
        assert (await other.http.delete(f"/api-tokens/{desk.token['id']}")).status_code == 404
        assert (await other.http.get(f"/api-tokens/{desk.token['id']}/changes")).status_code == 404
        theirs = await other.post("/scenarios", {"name": "Чужое", "rule_id_str": "dungeon_world", "data": {}})
    finally:
        await other.close()
    assert theirs["id"] not in [s["id"] for s in await desk.ai.ok("GET", "/scenarios")]
    for method, path in (("GET", ""), ("GET", "/npcs"), ("GET", "/comments"), ("POST", "/npcs")):
        done = await desk.ai.http.request(method, f"/scenarios/{theirs['id']}{path}",
                                          json={"name": "x"} if method == "POST" else None)
        assert done.status_code in (403, 404), f"{method} {path}: {done.status_code}"


async def test_token_is_limited_by_scope_and_scenario(desk):
    reader = await desk.helper(["read"])
    await reader.ok("GET", f"{desk.base}/npcs")
    await reader.fails(403, "POST", f"{desk.base}/npcs", json={"name": "Орк"})
    await reader.fails(403, "GET", f"{desk.base}/comments")

    second = await desk.gm.post("/scenarios", {"name": "Другая", "rule_id_str": "dungeon_world", "data": {}})
    narrow = await desk.helper(scenario_ids=[second["id"]])
    assert [s["id"] for s in await narrow.ok("GET", "/scenarios")] == [second["id"]]
    await narrow.fails(404, "GET", desk.base)


async def test_launched_scenario_is_closed(server):
    desk = Desk(server)
    try:
        await desk.ready()
        await desk.table.start()
        launched = f"/scenarios/{desk.table.launched_id}"
        await desk.ai.fails(403, "GET", f"{launched}/npcs")
        await desk.ai.fails(403, "POST", f"{launched}/npcs", json={"name": "Орк"})
        assert desk.table.launched_id not in [s["id"] for s in await desk.ai.ok("GET", "/scenarios")]
    finally:
        await desk.close()


async def test_launched_scenario_opens_by_its_own_permission(server):
    """С галочкой токен правит живую игру, и правка доходит до стола; заготовка не трогается."""
    desk = Desk(server)
    before = server.tracebacks()
    try:
        await desk.ready()
        table = desk.table
        await table.start()
        # Токен на заготовку открывает и её запущенную копию.
        ai = await desk.helper([*ALL, "launched"], scenario_ids=[desk.prep.id])
        shown = {s["id"]: s for s in await ai.ok("GET", "/scenarios")}
        assert shown[table.launched_id]["launched"] and shown[table.launched_id]["draft_id"] == str(desk.prep.id)
        assert not shown[str(desk.prep.id)]["launched"]

        launched, wolf = f"/scenarios/{table.launched_id}", table.npc("Волк")
        await ai.ok("PATCH", f"{launched}/npcs/{wolf}", json={"name": "Вожак"})
        await eventually(lambda: table.m.one("npc", wolf)["name"] == "Вожак", what="новое имя у мастера")
        orc = await ai.ok("POST", f"{launched}/npcs", json=ORC)
        await eventually(lambda: table.m.one("npc", orc["id"]), what="новый НПС у мастера")
        assert (await ai.ok("GET", f"{desk.base}/npcs?q=Вожак"))["total"] == 0

        read_only = await desk.helper(["read", "launched"])
        await read_only.ok("GET", f"{launched}/npcs")
        await read_only.fails(403, "PATCH", f"{launched}/npcs/{wolf}", json={"name": "Нет"})
    finally:
        await desk.close()
    assert server.tracebacks() == before, server.log_tail()


# ── объекты ───────────────────────────────────────────────────────────────────

async def test_every_kind_is_listed_and_described(desk):
    about = await desk.ai.ok("GET", desk.base)
    assert about["counts"] == {
        "locations": 3, "npcs": 3, "items": 4, "characters": 2, "notes": 1, "expositions": 0}
    for kind in about["counts"]:
        listed = await desk.ai.ok("GET", f"{desk.base}/{kind}")
        assert listed["total"] == about["counts"][kind]
        shape = await desk.ai.ok("GET", f"{desk.base}/schema/{kind}")
        assert "name" in shape["fields"]
        assert bool(shape["data"]) == (kind in ("locations", "npcs", "items", "characters")), kind
    found = await desk.ai.ok("GET", f"{desk.base}/npcs", params={"q": "гоб"})
    assert [r["name"] for r in found["items"]] == ["Гоблин"]
    await desk.ai.fails(422, "GET", f"{desk.base}/dragons")


async def test_patch_touches_only_given_fields(desk):
    path = f"{desk.base}/npcs/{desk.prep.npcs['Гоблин']}"
    await desk.ai.ok("PUT", f"{path}/images/icon", files={"file": ("a.png", picture(), "image/png")})
    before = await desk.ai.ok("GET", path)
    assert before["icon_url"]
    after = await desk.ai.ok("PATCH", path, json={
        "version": before["version"], "description_for_players": "Мелкий и злой", "add_tags": ["враг"]})
    assert after["description_for_players"] == "<p>Мелкий и злой</p>" and after["tags"] == ["враг"]
    same = ("name", "data", "icon_url", "img_url", "description_for_master")
    assert {k: after[k] for k in same} == {k: before[k] for k in same}
    assert after["version"] != before["version"]
    after = await desk.ai.ok("PATCH", path, json={"remove_tags": ["враг"]})
    assert after["tags"] == []


async def test_stale_version_is_refused(desk):
    npc = desk.prep.npcs["Волк"]
    path = f"{desk.base}/npcs/{npc}"
    seen = await desk.ai.ok("GET", path)
    done = await desk.gm.http.put(path, data={"data": '{"name": "Белый волк", "description_for_master": "",'
                                                      ' "description_for_players": "", "force": true, "data": {"hp": 6}}'})
    assert done.status_code == 200, done.text
    detail = await desk.ai.fails(409, "PATCH", path, json={"version": seen["version"], "name": "Чёрный волк"})
    now = await desk.ai.ok("GET", path)
    assert now["name"] == "Белый волк" and detail["version"] == now["version"]


async def test_data_is_merged_by_key(desk):
    path = f"{desk.base}/characters/{desk.prep.heroes['Бран']}"
    before = await desk.ai.ok("GET", path)
    after = await desk.ai.ok("PATCH", path, json={"data": {"xp": 3}})
    assert after["data"]["xp"] == 3
    assert after["data"]["stats"] == before["data"]["stats"] and after["data"]["hp"] == before["data"]["hp"]


async def test_rules_explain_what_is_missing(desk):
    npcs = f"{desk.base}/npcs"
    detail = await desk.ai.fails(422, "POST", npcs, json={"name": "Орк"})
    assert [i["path"] for i in detail["issues"]] == ["data.instinct"]
    # Гоблина мастер сохранил без инстинкта: менять остальное можно, а испортить готовое — нет.
    goblin = f"{npcs}/{desk.prep.npcs['Гоблин']}"
    assert (await desk.ai.ok("PATCH", goblin, json={"data": {"hp": 4}}))["data"]["hp"] == 4
    await desk.ai.ok("PATCH", goblin, json={"data": {"instinct": "Красть"}})
    await desk.ai.fails(422, "PATCH", goblin, json={"data": {"instinct": None}})


async def test_place_data_does_not_nest(desk):
    path = f"{desk.base}/locations/{desk.prep.places['лес']}"
    await desk.ai.ok("PATCH", path, json={"data": {"map_grid": {"size": 5}}})
    for step in range(3):
        seen = await desk.ai.ok("PATCH", path, json={"data": {"note": step}, "add_tags": [f"т{step}"]})
    assert seen["data"]["map_grid"] == {"size": 5} and seen["data"]["note"] == 2
    assert "data" not in seen["data"].get("data", {}) and seen["tags"] == ["т0", "т1", "т2"]


async def test_bad_input_is_explained(desk):
    npcs = f"{desk.base}/npcs"
    await desk.ai.fails(422, "POST", npcs, json={"tags": []})
    await desk.ai.fails(422, "POST", npcs, json={"name": "  "})
    assert "story" in await desk.ai.fails(422, "POST", npcs, json={"name": "Орк", "story": "не для NPC"})
    await desk.ai.fails(422, "POST", npcs, json={"name": "Орк", "выдумка": 1})
    place = desk.prep.places
    await desk.ai.fails(422, "PATCH", f"{desk.base}/locations/{place['лес']}",
                        json={"parent_location_id": place["пещера"]})
    await desk.ai.fails(422, "PATCH", f"{desk.base}/locations/{place['лес']}",
                        json={"parent_location_id": str(uuid.uuid4())})
    await desk.ai.fails(415, "PUT", f"{npcs}/{desk.prep.npcs['Гоблин']}/images/icon",
                        files={"file": ("a.png", b"<script>", "image/png")})
    assert (await desk.ai.ok("GET", desk.base))["counts"]["npcs"] == 3


async def test_text_is_cleaned(desk):
    note = await desk.ai.ok("POST", f"{desk.base}/notes", json={
        "name": "Письмо", "text": '<p onclick="x()">Иди <strong>в лес</strong></p><script>alert(1)</script>'
                                  '<a href="javascript:x()">тут</a><img src=x onerror=x()>'})
    assert note["text"] == "<p>Иди <strong>в лес</strong></p><a>тут</a>"


async def test_items_have_owners(desk):
    sword = f"{desk.base}/items/{desk.prep.items['Меч']}"
    bran, goblin = desk.prep.heroes["Бран"], desk.prep.npcs["Гоблин"]
    assert (await desk.ai.ok("GET", sword))["owner"] == {"kind": "characters", "id": bran}
    moved = await desk.ai.ok("PATCH", sword, json={"owner": {"kind": "npcs", "id": goblin}})
    assert moved["owner"] == {"kind": "npcs", "id": goblin}
    assert (await desk.ai.ok("PATCH", sword, json={"name": "Острый меч"}))["owner"] == moved["owner"]
    assert (await desk.ai.ok("PATCH", sword, json={"owner": None}))["owner"] is None
    made = await desk.ai.ok("POST", f"{desk.base}/items", json={
        "name": "Щит", "owner": {"kind": "characters", "id": bran}})
    assert made["owner"] == {"kind": "characters", "id": bran}


async def test_exposition_is_made_and_seen_by_the_master(desk):
    made = await desk.ai.ok("POST", f"{desk.base}/expositions", json={
        "name": "Засада", "location_id": desk.prep.places["лес"],
        "npc_ids": [desk.prep.npcs["Гоблин"], desk.prep.npcs["Волк"]], "item_ids": [desk.prep.items["Факел"]]})
    path = f"{desk.base}/expositions/{made['id']}"
    less = await desk.ai.ok("PATCH", path, json={"npc_ids": [desk.prep.npcs["Волк"]]})
    assert less["npc_ids"] == [desk.prep.npcs["Волк"]] and less["item_ids"] == [desk.prep.items["Факел"]]
    await desk.ai.fails(422, "PATCH", path, json={"npc_ids": [str(uuid.uuid4())]})
    assert (await desk.ai.ok("GET", path))["npc_ids"] == less["npc_ids"]


async def test_new_objects_survive_the_start_of_the_game(server):
    desk = Desk(server)
    before = server.tracebacks()
    try:
        await desk.ready()
        for kind, body in (("npcs", ORC), ("items", {"name": "Щит"}), ("characters", {"name": "Новый", "data": world.HERO}),
                           ("locations", {"name": "Брод"}), ("notes", {"name": "Весть", "text": "Гонец"})):
            await desk.ai.ok("POST", f"{desk.base}/{kind}", json=body)
        await desk.ai.ok("POST", f"{desk.base}/expositions", json={
            "name": "Встреча", "location_id": desk.prep.places["лес"], "npc_ids": [desk.prep.npcs["Волк"]]})
        await desk.table.start()
        names = {n["name"] for n in await desk.gm.get(f"/scenarios/{desk.table.launched_id}/npcs")}
        assert "Орк" in names
    finally:
        await desk.close()
    assert server.tracebacks() == before, server.log_tail()


async def test_changes_are_journaled(desk):
    path = f"{desk.base}/npcs/{desk.prep.npcs['Гоблин']}"
    await desk.ai.ok("PATCH", path, json={"name": "Вожак"})
    await desk.ai.ok("PATCH", path, json={"name": "Вожак"})  # ничего не поменялось — и записи нет
    [change] = await desk.gm.get(f"/api-tokens/{desk.token['id']}/changes")
    assert (change["action"], change["before"], change["after"]) == (
        "update", {"name": "Гоблин"}, {"name": "Вожак"})


# ── комментарии ───────────────────────────────────────────────────────────────

async def test_comment_goes_from_master_to_helper_and_back(desk):
    todos = f"{desk.base}/todos"
    made = await desk.gm.post(todos, {
        "text": "Добавь сюда орка", "element_type": "location", "element_id": desk.prep.places["лес"],
        "element_name": "Лес", "priority": "high", "page_url": f"/scenarios/{desk.prep.id}?tab=locations"})
    done = await desk.gm.http.post(f"{todos}/{made['id']}/screenshot",
                                   files={"file": ("s.png", picture(), "image/png")})
    assert done.status_code == 200 and done.json()["screenshot_url"], done.text

    [task] = await desk.ai.ok("GET", f"{desk.base}/comments")
    assert task["about"] == {"kind": "locations", "id": desk.prep.places["лес"], "name": "Лес"}
    shot = await desk.ai.http.get(f"{desk.base}/comments/{task['id']}/screenshot")
    assert shot.status_code == 200 and shot.content == picture()

    orc = await desk.ai.ok("POST", f"{desk.base}/npcs", json=ORC)
    finish = f"{desk.base}/comments/{task['id']}/done"
    await desk.ai.fails(422, "POST", finish, json={"links": [{"kind": "npcs", "id": str(uuid.uuid4())}]})
    assert len(await desk.ai.ok("GET", f"{desk.base}/comments")) == 1, "неудачное закрытие ничего не меняет"
    await desk.ai.ok("POST", finish, json={"answer": "Сделал орка", "links": [{"kind": "npcs", "id": orc["id"]}]})
    assert await desk.ai.ok("GET", f"{desk.base}/comments") == []

    [seen] = await desk.gm.get(todos)
    assert seen["is_done"] and seen["answer"] == "Сделал орка" and seen["done_by"] == "Клод"
    assert seen["links"] == [{"kind": "npcs", "id": orc["id"], "name": "Орк", "location_id": None}]

    back = await desk.gm.http.patch(f"{todos}/{made['id']}", json={"is_done": False, "note": "Поменьше ростом"})
    assert back.status_code == 200 and back.json()["done_by"] is None, back.text
    [task] = await desk.ai.ok("GET", f"{desk.base}/comments")
    assert task["note"] == "Поменьше ростом" and task["links"], "прошлая работа видна"


async def test_answer_keeps_the_comment_open(desk):
    made = await desk.gm.post(f"{desk.base}/todos", {"text": "Сделай страшнее", "element_type": "scenario"})
    await desk.ai.ok("POST", f"{desk.base}/comments/{made['id']}/answer", json={"answer": "Кого именно?"})
    [task] = await desk.ai.ok("GET", f"{desk.base}/comments")
    assert task["answer"] == "Кого именно?" and not task["is_done"]


async def test_scenario_with_comments_survives_export_and_import(desk):
    await desk.gm.post(f"{desk.base}/todos", {"text": "Перенеси меня", "element_type": "note",
                                              "page_url": "/scenarios/x"})
    archive = await desk.gm.http.get(f"{desk.base}/export/archive")
    assert archive.status_code == 200, archive.text[:500]
    gone = await desk.gm.http.delete(desk.base)  # имеющийся сценарий импорт не трогает
    assert gone.status_code < 300, gone.text[:500]
    done = await desk.gm.http.post("/scenarios/import/archive",
                                   files={"file": ("a.zip", archive.content, "application/zip")})
    assert done.status_code < 300 and done.json()["imported"], done.text[:500]
    [task] = await desk.ai.ok("GET", f"{desk.base}/comments")
    assert task["text"] == "Перенеси меня" and task["page_url"] is None
