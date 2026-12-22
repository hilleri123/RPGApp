"""Заготовка на Go отвечает как Python.

Один и тот же запрос уходит в дверь на Go и в Python напрямую. Где ответ создаёт
новый объект, сравнивается всё, кроме его id и версии карточки.
"""

from __future__ import annotations

import uuid
from typing import Any
from urllib.parse import quote

import json

import asyncpg
import httpx
import pytest
import stand
import world

pytestmark = [
    pytest.mark.asyncio,
    pytest.mark.skipif(not stand.CORE_BIN.exists(), reason="ядро на Go не собрано"),
]


class Twin:
    """Человек с двумя клиентами: через Go и мимо него, к Python."""

    def __init__(self, person: stand.Person) -> None:
        self.person = person
        self.py = httpx.AsyncClient(base_url=f"http://127.0.0.1:{person.server.python_port}",
                                    cookies=person.http.cookies, timeout=30)

    async def both(self, method: str, path: str, **kwargs: Any) -> tuple[httpx.Response, httpx.Response]:
        go = await self.person.http.request(method, path, **kwargs)
        py = await self.py.request(method, path, **kwargs)
        return go, py

    async def close(self) -> None:
        await self.py.aclose()


def shape(done: httpx.Response, *, fresh: bool = False) -> tuple[int, Any]:
    """Статус и тело для сравнения. fresh — объект новый, его id и версия у каждого свои."""
    if done.status_code == 204 or not done.content:
        return done.status_code, None
    body = done.json()
    if done.status_code == 422 and isinstance(body.get("detail"), list):
        # Pydantic кладёт в ошибку ещё input и ctx; клиент смотрит только на поле и вид ошибки.
        return 422, sorted((tuple(p["loc"]), p["type"]) for p in body["detail"])
    if fresh and isinstance(body, dict):
        body = {k: v for k, v in body.items() if k not in ("id", "card_version")}
    return done.status_code, body


def same(go: httpx.Response, py: httpx.Response, what: str, *, fresh: bool = False) -> None:
    a, b = shape(go, fresh=fresh), shape(py, fresh=fresh)
    assert a == b, f"{what}:\n{differ(a, b)}"


def name(role: str) -> str:
    return f"{role} {uuid.uuid4().hex[:8]}"


async def test_notes_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    try:
        sid = (await gm.post("/scenarios", {"name": "Заметки", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        base = f"/scenarios/{sid}/notes"
        root = (await gm.post(base, {"name": "Корень", "text": "<p>начало</p>", "tags": []}))["id"]

        # Создание: обычное, с родителем, адресами и строковым числом, с рабочими тегами.
        bodies = {
            "простая": {"name": "Слух", "text": "в лесу", "tags": ["лес"], "is_checked": True},
            "под корнем": {"name": "Ветка", "parent_note_id": root, "sort_order": "3",
                           "icon_url": "https://example.com", "img_url": "http://example.com/a.png",
                           "owner_role": "player", "owner_user_id": player.id,
                           "allowed_character_shown_json": [str(uuid.uuid4())]},
            "только имя": {"name": "Пусто"},
        }
        made: dict[str, str] = {}
        for what, body in bodies.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, what, fresh=True)
            made[what] = go.json()["id"]

        tag = (await gm.post(f"/scenarios/{sid}/tags", {"key": "Порт", "label": "Порт"}))["key"]
        work = {"X-Work-Tags": f"{sid} {quote(tag)},{quote('нет-такого')}"}
        go, py = await twin.both("POST", base, json={"name": "С тегом", "tags": ["свой"]}, headers=work)
        same(go, py, "рабочие теги", fresh=True)
        assert set(go.json()["tags"]) == {"свой", tag}

        # Плохие тела.
        for what, body in {
            "без имени": {"text": "x"},
            "чужая роль": {"name": "x", "owner_role": "бог"},
            "не адрес": {"name": "x", "icon_url": "ftp://x"},
            "не число": {"name": "x", "sort_order": "много"},
            "не id": {"name": "x", "parent_note_id": "нет"},
            "не список": {"name": "x", "tags": "лес"},
            "нет родителя": {"name": "x", "parent_note_id": str(uuid.uuid4())},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, what)
        go, py = await twin.both("POST", base, json=["не объект"])
        same(go, py, "не объект")

        # Чтение: одна заметка с версией, список без версий.
        for what, note in made.items():
            go, py = await twin.both("GET", f"{base}/{note}")
            same(go, py, f"карточка: {what}")
        go, py = await twin.both("GET", base)
        assert go.status_code == py.status_code == 200
        assert sorted(go.json(), key=lambda n: n["id"]) == sorted(py.json(), key=lambda n: n["id"])
        for what, path in {"нет заметки": f"{base}/{uuid.uuid4()}", "не id": f"{base}/abc"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)

        # Правка: версия прочитанного, циклы, частичная правка.
        branch = made["под корнем"]
        card = await gm.get(f"{base}/{branch}")
        for what, body in {
            "старая версия": {"name": "x", "card_version": "0000000000000000"},
            "сама себе родитель": {"name": "x", "parent_note_id": branch},
            "цикл": {"name": "x", "card_version": card["card_version"]},
            "без имени": {"text": "x"},
        }.items():
            if what == "цикл":
                # Корень под веткой: ветка уже под корнем.
                go, py = await twin.both("PUT", f"{base}/{root}", json={"name": "Корень", "parent_note_id": branch})
            else:
                go, py = await twin.both("PUT", f"{base}/{branch}", json=body)
            same(go, py, what)

        go = await gm.http.put(f"{base}/{branch}", json={"name": "Ветка 2", "card_version": card["card_version"],
                                                         "tags": ["новый"], "icon_url": None})
        assert go.status_code == 200, go.text
        py = await twin.py.get(f"{base}/{branch}")
        assert go.json() == py.json(), "Python читает то, что записал Go"
        assert go.json()["text"] is None and go.json()["parent_note_id"] == root, "неприсланное не тронуто"
        go, py = await twin.both("PUT", f"{base}/{made['простая']}", json={"name": "Слух", "sort_order": 7})
        same(go, py, "правка без версии")
        for what, path in {"нет заметки": f"{base}/{uuid.uuid4()}"}.items():
            go, py = await twin.both("PUT", path, json={"name": "x"})
            same(go, py, what)

        # Права: чужой мастер, игрок, нет сценария.
        for who, person in {"чужой мастер": stranger, "игрок": guest}.items():
            for method, path, body in (("GET", base, None), ("GET", f"{base}/{root}", None),
                                       ("POST", base, {"name": "x"}), ("PUT", f"{base}/{root}", {"name": "x"}),
                                       ("DELETE", f"{base}/{root}", None)):
                go, py = await person.both(method, path, json=body)
                same(go, py, f"{who}: {method} {path}")
        go, py = await twin.both("GET", f"/scenarios/{uuid.uuid4()}/notes")
        same(go, py, "нет сценария")

        # Удаление: оба отвечают 204, второй раз — 404.
        go = await gm.http.delete(f"{base}/{made['только имя']}")
        py = await twin.py.delete(f"{base}/{made['простая']}")
        assert go.status_code == py.status_code == 204
        go, py = await twin.both("DELETE", f"{base}/{made['только имя']}")
        same(go, py, "удалённая")
    finally:
        for person in (twin, stranger, guest):
            await person.close()
        for person in (gm, other, player):
            await person.close()


async def test_counters_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        prep = await world.build_scenario(gm)
        sid = prep.id
        base = f"/scenarios/{sid}/counters"
        hero = prep.heroes["Бран"]
        front = await gm.post(f"/scenarios/{sid}/fronts", {"name": "Культ"})
        front_tag = next(t["key"] for t in await gm.get(f"/scenarios/{sid}/tags") if t["kind"] == "front")

        made: dict[str, str] = {}
        for what, body in {
            "простой": {"name": "Тревога", "value": 2, "min_value": 0, "max_value": 5},
            "у героя": {"name": "Раны", "character_id": hero, "value": "3", "description": "x"},
            "во фронте": {"name": "Часы", "tags": [front_tag]},
            "за пределами": {"name": "Не зажат", "value": 9, "max_value": 3},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, what, fresh=True)
            made[what] = go.json()["id"]

        members = {(m["entity_type"], m["entity_id"])
                   for m in (await gm.get(f"/scenarios/{sid}/fronts/{front['id']}"))["members"]}
        assert ("counter", made["во фронте"]) in members

        for what, body in {
            "чужой герой": {"name": "x", "character_id": str(uuid.uuid4())},
            "без имени": {"value": 1},
            "дробь": {"name": "x", "value": 1.5},
            "null": {"name": "x", "value": None},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, what)

        alarm = made["простой"]
        for what in made:
            go, py = await twin.both("GET", f"{base}/{made[what]}")
            same(go, py, f"карточка: {what}")
        go, py = await twin.both("GET", base)
        assert sorted(go.json(), key=lambda c: c["id"]) == sorted(py.json(), key=lambda c: c["id"])

        # Правка значения зажимается и пишет историю; сдвиг тоже.
        card = await gm.get(f"{base}/{alarm}")
        done = await gm.http.put(f"{base}/{alarm}", json={"name": "Тревога", "value": 12,
                                                          "card_version": card["card_version"]})
        assert done.status_code == 200 and done.json()["value"] == 5, done.text
        assert done.json() == (await twin.py.get(f"{base}/{alarm}")).json()
        go, py = await twin.both("PUT", f"{base}/{alarm}", json={"name": "x", "card_version": card["card_version"]})
        same(go, py, "старая версия")
        go = await gm.http.post(f"{base}/{alarm}/adjust", json={"delta": -2, "comment": "  тише "})
        py = await twin.py.post(f"{base}/{alarm}/adjust", json={"delta": -1, "comment": " "})
        assert (go.status_code, py.status_code) == (200, 200)
        assert go.json()["value"] == 3 and py.json()["value"] == 2
        go, py = await twin.both("POST", f"{base}/{alarm}/adjust", json={"delta": "много"})
        same(go, py, "сдвиг не числом")
        go, py = await twin.both("GET", f"{base}/{alarm}/history")
        same(go, py, "история")
        assert [h["comment"] for h in go.json()] == [None, "тише", None]
        for query in ("?limit=1", "?limit=0", "?limit=201", "?limit=abc"):
            go, py = await twin.both("GET", f"{base}/{alarm}/history{query}")
            same(go, py, f"история {query}")

        # Тег фронта сняли — счётчик вышел из фронта.
        clock = made["во фронте"]
        go = await gm.http.put(f"{base}/{clock}", json={"name": "Часы", "tags": []})
        assert go.status_code == 200, go.text
        members = {(m["entity_type"], m["entity_id"])
                   for m in (await gm.get(f"/scenarios/{sid}/fronts/{front['id']}"))["members"]}
        assert ("counter", clock) not in members

        go = await gm.http.delete(f"{base}/{clock}")
        py = await twin.py.delete(f"{base}/{made['у героя']}")
        assert go.status_code == py.status_code == 204
        go, py = await twin.both("DELETE", f"{base}/{clock}")
        same(go, py, "удалённый")
    finally:
        await twin.close()
        await gm.close()


async def test_scenario_tags_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        sid = (await gm.post("/scenarios", {"name": "Теги", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        base = f"/scenarios/{sid}/tags"
        body = {"key": "Sea Port", "label": " Порт "}
        go, py = await twin.both("POST", base, json=body)
        assert (go.status_code, py.status_code) == (201, 201), go.text + py.text
        assert (go.json()["key"], py.json()["key"]) == ("sea_port", "sea_port_2")
        strip = lambda d: {k: v for k, v in d.items() if k not in ("id", "key")}  # noqa: E731
        assert strip(go.json()) == strip(py.json())
        port = go.json()
        go, py = await twin.both("POST", base, json={"key": "", "label": "Кириллица"})
        assert strip(go.json()) == strip(py.json()) and go.status_code == py.status_code == 201

        for what, body in {
            "фронт": {"key": "a", "label": "a", "kind": "front"},
            "без подписи": {"key": "a"},
            "чужой вид": {"key": "a", "label": "a", "kind": "x"},
            "вид null": {"key": "a", "label": "a", "kind": None},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, what)

        front = await gm.post(f"/scenarios/{sid}/fronts", {"name": "Культ"})
        go, py = await twin.both("GET", base)
        same(go, py, "список")
        front_tag = next(t for t in go.json() if t["kind"] == "front")

        # Сбор тегов с объектов: свои ключи попадают в пул, фронтовые и местность — нет.
        note = await gm.post(f"/scenarios/{sid}/notes", {"name": "x", "tags": ["рынок", "front_x", "loc:forest", "", "sea_port"]})
        await gm.post(f"/scenarios/{sid}/counters", {"name": "x", "tags": ["b", "рынок"]})
        go = await gm.http.post(f"{base}/import-from-entities")
        py = await twin.py.post(f"{base}/import-from-entities")
        assert go.status_code == py.status_code == 200, go.text
        assert sorted(go.json(), key=lambda t: t["id"]) == sorted(py.json(), key=lambda t: t["id"])
        assert {"рынок", "b"} <= {t["key"] for t in go.json()}

        # Переименование переписывает теги объектов.
        go = await gm.http.patch(f"{base}/{port['id']}", json={"key": "Harbor", "label": "Гавань", "description": None})
        assert go.status_code == 200, go.text
        assert go.json() == next(t for t in (await twin.py.get(base)).json() if t["id"] == port["id"])
        assert "harbor" in (await twin.py.get(f"/scenarios/{sid}/notes/{note['id']}")).json()["tags"]
        market = next(t for t in await gm.get(base) if t["key"] == "рынок")
        for what, (path, body) in {
            "занятый ключ": (f"{base}/{market['id']}", {"key": "harbor"}),
            "ключ фронта": (f"{base}/{front_tag['id']}", {"key": "другой"}),
            "нет тега": (f"{base}/{uuid.uuid4()}", {"label": "x"}),
            "не id": (f"{base}/abc", {"label": "x"}),
            "подпись null": (f"{base}/{market['id']}", {"label": None, "color": "#f00"}),
        }.items():
            go, py = await twin.both("PATCH", path, json=body)
            same(go, py, what)

        # Удаление снимает тег с объектов; тег фронта так не удалить.
        go, py = await twin.both("DELETE", f"{base}/{front_tag['id']}")
        same(go, py, "тег фронта")
        go = await gm.http.delete(f"{base}/{market['id']}")
        assert go.status_code == 204
        assert "рынок" not in (await twin.py.get(f"/scenarios/{sid}/notes/{note['id']}")).json()["tags"]
        go, py = await twin.both("DELETE", f"{base}/{market['id']}")
        same(go, py, "удалённый")
    finally:
        await twin.close()
        await gm.close()


async def test_todos_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        sid = (await gm.post("/scenarios", {"name": "Комментарии", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        base = f"/scenarios/{sid}/todos"
        note = await gm.post(f"/scenarios/{sid}/notes", {"name": "Слух"})
        made: dict[str, str] = {}
        for what, body in {
            "простой": {"element_type": "scenario", "text": "Добавить финал"},
            "к заметке": {"element_type": "note", "element_id": note["id"], "element_name": "Слух",
                          "text": "Расширить", "priority": "high", "page_url": "/scenarios/x"},
            "низкий": {"element_type": "npc", "text": "Имя", "priority": "low", "note": "потом"},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            assert go.status_code == py.status_code == 201, go.text + py.text
            strip = {"id", "created_at", "updated_at"}
            assert {k: v for k, v in go.json().items() if k not in strip} == \
                   {k: v for k, v in py.json().items() if k not in strip}, what
            made[what] = go.json()["id"]

        for what, body in {
            "чужой вид": {"element_type": "дракон", "text": "x"},
            "без текста": {"element_type": "npc"},
            "чужая важность": {"element_type": "npc", "text": "x", "priority": "срочно"},
            "длинный адрес": {"element_type": "npc", "text": "x", "page_url": "x" * 2001},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, what)

        # Ссылки на сделанное: живые объекты с именами, удалённые пропадают.
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            todo = uuid.UUID(made["к заметке"])
            await conn.execute("INSERT INTO scenario_todo_link (id, todo_id, entity_kind, entity_id, created_at) "
                               "VALUES ($1, $2, 'notes', $3, now()), ($4, $2, 'npcs', $5, now())",
                               uuid.uuid4(), todo, uuid.UUID(note["id"]), uuid.uuid4(), uuid.uuid4())
        finally:
            await conn.close()

        for query in ("", "?is_done=false", "?priority=high", "?element_type=note", f"?element_id={note['id']}",
                      "?skip=1&limit=1", "?is_done=может", "?priority=x", "?limit=abc"):
            go, py = await twin.both("GET", base + query)
            same(go, py, f"список {query}")
        for what in made:
            go, py = await twin.both("GET", f"{base}/{made[what]}")
            same(go, py, f"комментарий: {what}")
        go = (await gm.http.get(f"{base}/{made['к заметке']}")).json()
        assert [link["name"] for link in go["links"]] == ["Слух"]

        # Отметка «сделано» запоминает кто; повторное нажатие снимает.
        first = made["простой"]
        go = await gm.http.post(f"{base}/{first}/done")
        assert go.status_code == 200 and go.json()["is_done"] and go.json()["done_by"] == gm.name, go.text
        assert go.json() == (await twin.py.get(f"{base}/{first}")).json()
        py = await twin.py.post(f"{base}/{first}/done")
        assert not py.json()["is_done"] and py.json()["done_at"] is None
        go = await gm.http.patch(f"{base}/{first}", json={"is_done": True, "answer": "игнор", "text": "Финал"})
        assert go.json()["is_done"] and go.json()["text"] == "Финал" and go.json()["answer"] is None
        assert go.json() == (await twin.py.get(f"{base}/{first}")).json()
        go = await gm.http.patch(f"{base}/{first}", json={"is_done": False})
        assert go.json()["done_by"] is None
        for what, body in {"чужая важность": {"priority": "x"}, "не да/нет": {"is_done": "может"}}.items():
            go, py = await twin.both("PATCH", f"{base}/{first}", json=body)
            same(go, py, what)
        for what, (method, path) in {
            "нет комментария": ("GET", f"{base}/{uuid.uuid4()}"),
            "нет для правки": ("PATCH", f"{base}/{uuid.uuid4()}"),
            "нет для отметки": ("POST", f"{base}/{uuid.uuid4()}/done"),
        }.items():
            go, py = await twin.both(method, path, json={} if method == "PATCH" else None)
            same(go, py, what)

        go = await gm.http.delete(f"{base}/{made['низкий']}")
        assert go.status_code == 204
        go, py = await twin.both("DELETE", f"{base}/{made['низкий']}")
        same(go, py, "удалённый")
    finally:
        await twin.close()
        await gm.close()


async def test_fronts_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        prep = await world.build_scenario(gm)
        sid = prep.id
        base = f"/scenarios/{sid}/fronts"
        go, py = await twin.both("POST", base, json={"name": " Культ ", "description_for_master": "x",
                                                     "icon_url": "https://example.com"})
        assert go.status_code == py.status_code == 201, go.text + py.text
        drop = {"id", "tag_id", "tag_key"}
        assert {k: v for k, v in go.json().items() if k not in drop} == \
               {k: v for k, v in py.json().items() if k not in drop}
        assert (go.json()["tag_key"], py.json()["tag_key"]) == ("front", "front_2")
        cult, other = go.json()["id"], py.json()["id"]
        for what, body in {"без имени": {}, "цвет null": {"name": "x", "color": None},
                           "не адрес": {"name": "x", "icon_url": "нет"}}.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, what)

        # Участники: по одному, пачкой, снятие; теги объектов идут следом.
        npc, item = prep.npcs["Гоблин"], prep.items["Меч"]
        done = await gm.http.post(f"{base}/{cult}/members", json={"entity_type": "npc", "entity_id": npc})
        assert done.status_code == 200, done.text
        done = await gm.http.post(f"{base}/{cult}/members/bulk", json={"members": [
            {"entity_type": "item", "entity_id": item}, {"entity_type": "location", "entity_id": prep.places["лес"]}]})
        assert done.status_code == 200, done.text
        for what, (path, body) in {
            "чужой вид": (f"{base}/{cult}/members", {"entity_type": "note", "entity_id": npc}),
            "нет объекта": (f"{base}/{cult}/members", {"entity_type": "npc", "entity_id": str(uuid.uuid4())}),
            "не тот вид": (f"{base}/{cult}/members", {"entity_type": "item", "entity_id": npc}),
            "пачка с ошибкой": (f"{base}/{cult}/members/bulk", {"members": [{"entity_type": "x"}]}),
            "пачка не список": (f"{base}/{cult}/members/bulk", {"members": 5}),
            "нет фронта": (f"{base}/{uuid.uuid4()}/members", {"entity_type": "npc", "entity_id": npc}),
        }.items():
            go, py = await twin.both("POST", path, json=body)
            same(go, py, what)

        # Вики: только заметки master_wiki, дерево с потомками.
        wiki = await gm.post(f"/scenarios/{sid}/notes", {"name": "Вики", "tags": ["master_wiki"]})
        await gm.post(f"/scenarios/{sid}/notes", {"name": "Б", "parent_note_id": wiki["id"], "sort_order": 2})
        await gm.post(f"/scenarios/{sid}/notes", {"name": "А", "parent_note_id": wiki["id"], "sort_order": 2})
        plain = await gm.post(f"/scenarios/{sid}/notes", {"name": "Просто"})
        done = await gm.http.post(f"{base}/{cult}/wiki-notes", json={"note_id": wiki["id"], "sort_order": 1})
        assert done.status_code == 200 and done.json()["wiki_note_count"] == 3, done.text
        assert [n["note_name"] for n in done.json()["wiki_tree"]] == ["Вики", "А", "Б"]
        for what, body in {"не вики": {"note_id": plain["id"]}, "нет заметки": {"note_id": str(uuid.uuid4())},
                           "без заметки": {}}.items():
            go, py = await twin.both("POST", f"{base}/{cult}/wiki-notes", json=body)
            same(go, py, what)

        go, py = await twin.both("GET", f"{base}/{cult}")
        same(go, py, "фронт")
        go, py = await twin.both("GET", base)
        same(go, py, "список")
        front = go.json() and (await gm.get(f"{base}/{cult}"))
        npcs = {n["id"]: n for n in await gm.get(f"/scenarios/{sid}/npcs")}
        assert front["tag_key"] in npcs[npc]["tags"]

        go = await gm.http.patch(f"{base}/{cult}", json={"name": "Секта", "color": "#000000", "icon_url": None})
        assert go.status_code == 200 and go.json() == (await twin.py.get(f"{base}/{cult}")).json(), go.text
        member = next(m for m in front["members"] if m["entity_id"] == npc)
        go = await gm.http.delete(f"{base}/{cult}/members/{member['id']}")
        assert go.status_code == 200 and npc not in {m["entity_id"] for m in go.json()["members"]}
        npcs = {n["id"]: n for n in await gm.get(f"/scenarios/{sid}/npcs")}
        assert front["tag_key"] not in (npcs[npc]["tags"] or [])
        link = front["wiki_notes"][0]["id"]
        for what, path in {"нет участника": f"{base}/{cult}/members/{uuid.uuid4()}",
                           "нет ссылки": f"{base}/{cult}/wiki-notes/{uuid.uuid4()}"}.items():
            go, py = await twin.both("DELETE", path)
            same(go, py, what)
        go = await gm.http.delete(f"{base}/{cult}/wiki-notes/{link}")
        assert go.status_code == 200 and go.json()["wiki_notes"] == []

        # Удаление фронта снимает его тег с объектов и убирает тег из пула.
        go = await gm.http.delete(f"{base}/{cult}")
        assert go.status_code == 204
        tags = {t["key"] for t in await gm.get(f"/scenarios/{sid}/tags")}
        assert front["tag_key"] not in tags
        items = {i["id"]: i for i in await gm.get(f"/scenarios/{sid}/items")}
        assert front["tag_key"] not in (items[item].get("tags") or [])
        py = await twin.py.delete(f"{base}/{other}")
        assert py.status_code == 204
        go, py = await twin.both("DELETE", f"{base}/{cult}")
        same(go, py, "удалённый")
    finally:
        await twin.close()
        await gm.close()


def masked(value: Any) -> Any:
    """Без id и версий: у двух новых объектов они свои. Стопки в контейнере идут по id строки,
    поэтому у двойников их порядок случаен — сравниваем по имени."""
    if isinstance(value, dict):
        return {k: ("…" if k in ("id", "owner_id", "card_version", "item_id") else masked(v)) for k, v in value.items()}
    if isinstance(value, list):
        out = [masked(v) for v in value]
        if all(isinstance(v, dict) and "name" in v for v in out):
            out.sort(key=lambda v: json.dumps(v, sort_keys=True, ensure_ascii=False))
        return out
    return value


def form(body: dict) -> dict:
    return {"data": json.dumps(body)}


async def test_npcs_and_items_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        prep = await world.build_scenario(gm)
        sid = prep.id
        npcs, items = f"/scenarios/{sid}/npcs", f"/scenarios/{sid}/items"

        # Предметы: по одному на каждую сторону, с одинаковыми полями.
        made: dict[str, tuple[str, str]] = {}
        for what, body in {
            "нож": {"name": "Нож", "description_for_master": "острый", "data": {"weight": 1}, "tags": ["оружие"]},
            "кошель": {"name": "Кошель", "quest_html_mark": "<b>!</b>", "icon_url": "https://example.com"},
            "камень": {"name": "Камень"},
        }.items():
            go, py = await twin.both("POST", items, data=form(body))
            assert go.status_code == py.status_code == 200, go.text + py.text
            assert masked(go.json()) == masked(py.json()), what
            made[what] = (go.json()["item"]["id"], py.json()["item"]["id"])

        # Правила не приняли карточку — без force ничего не записано, ответ тот же.
        go, py = await twin.both("POST", npcs, data=form({"name": "Торговец", "data": {"hp": 5}}))
        same(go, py, "карточка не прошла правила")

        # НПС с вещами: новые ложатся в основной контейнер.
        go = await gm.http.post(npcs, data=form({"name": "Торговец", "force": True, "data": {"hp": 5}, "tags": ["рынок"],
                                                 "owned_items": [{"item_id": made["нож"][0]}, {"item_id": made["кошель"][0]}]}))
        py = await twin.py.post(npcs, data=form({"name": "Торговец", "force": True, "data": {"hp": 5}, "tags": ["рынок"],
                                                 "owned_items": [{"item_id": made["нож"][1]}, {"item_id": made["кошель"][1]}]}))
        assert go.status_code == py.status_code == 200, go.text + py.text
        # Python отвечает на создание старым видом НПС (контейнеры ещё не перечитаны), Go — свежим.
        stale = {"containers", "owned_items"}
        assert masked({k: v for k, v in go.json()["npc"].items() if k not in stale}) == \
               masked({k: v for k, v in py.json()["npc"].items() if k not in stale})
        assert masked(go.json()["npc"]) == masked((await twin.py.get(f"{npcs}/{py.json()['npc']['id']}")).json()
                                                  | {"card_version": None})
        trader, twin_trader = go.json()["npc"]["id"], py.json()["npc"]["id"]
        assert {i["name"] for i in go.json()["npc"]["owned_items"]} == {"Нож", "Кошель"}
        assert go.json()["npc"]["containers"][0]["name"] == "Снаряжение"

        # Картинка файлом.
        go = await gm.http.post(npcs, data=form({"name": "С портретом", "force": True}),
                                files={"img_file": ("face.png", b"\x89PNG fake", "image/png")})
        assert go.status_code == 200, go.text
        url = go.json()["npc"]["img_url"]
        assert f"/media/npc/img/{go.json()['npc']['id']}_" in url and url.endswith(".png")
        assert list((server.media / "npc" / "img").glob(f"{go.json()['npc']['id']}_*.png"))

        for what, data in {"без имени": form({"data": {}}), "не объект data": form({"name": "x", "data": 5}),
                           "без формы": {}}.items():
            go, py = await twin.both("POST", npcs, data=data)
            if what == "без формы":
                same(go, py, what)
            else:
                assert go.status_code == 422, (what, go.text)  # Python здесь падает с 500
        for what, body in {"годный": {"name": "x", "data": {"hp": 3}}, "пустой": {"name": "x"},
                           "теги": {"name": "x", "tags": ["a"], "data": {"hp": "много"}}}.items():
            go, py = await twin.both("POST", f"{npcs}/validate", json=body)
            same(go, py, f"проверка {what}")

        # Чтение: карточка с контейнерами, список с заготовками сцен, предметы с владельцами.
        go, py = await twin.both("GET", f"{npcs}/{trader}")
        same(go, py, "карточка НПС")
        go, py = await twin.both("GET", npcs)
        same(go, py, "список НПС")
        go, py = await twin.both("GET", f"{npcs}?skip=1&limit=2")
        same(go, py, "кусок списка")
        go, py = await twin.both("GET", items)
        same(go, py, "список предметов")
        owners = {i["name"]: i["owner"] for i in go.json() if i["id"] in (made["нож"][0], made["камень"][0])}
        assert owners["Нож"]["type"] == "npc" and owners["Камень"] is None
        for what in made:
            go, py = await twin.both("GET", f"{items}/{made[what][0]}")
            same(go, py, f"карточка {what}")

        # Правка: версия прочитанного, вещи по списку, картинка без адреса пропадает.
        card = (await gm.http.get(f"{npcs}/{trader}")).json()
        body = {"name": "Купец", "force": True, "card_version": card["card_version"], "data": {"hp": 6},
                "owned_items": [{"item_id": made["нож"][0]}, {"item_id": made["камень"][0]}],
                "description_for_master": None}
        go = await gm.http.put(f"{npcs}/{trader}", data=form(body))
        assert go.status_code == 200, go.text
        assert go.json()["npc"] == (await twin.py.get(f"{npcs}/{trader}")).json() | {"card_version": None}
        assert go.json()["card_version"] == (await twin.py.get(f"{npcs}/{trader}")).json()["card_version"]
        assert {i["name"] for i in go.json()["npc"]["owned_items"]} == {"Нож", "Камень"}
        go, py = await twin.both("PUT", f"{npcs}/{trader}", data=form(body))
        same(go, py, "старая версия")
        go, py = await twin.both("PUT", f"{npcs}/{uuid.uuid4()}", data=form({"name": "x"}))
        same(go, py, "нет НПС")

        # Предмет с вложением; вложение чужого — 409 у обоих.
        bag = made["кошель"][0]
        go = await gm.http.put(f"{items}/{bag}", data=form({"name": "Кошель", "contained_items": [
            {"item_id": made["камень"][0], "take_from_other_owner": True}]}))
        assert go.status_code == 200, go.text
        assert go.json()["item"] == (await twin.py.get(f"{items}/{bag}")).json() | {"card_version": None}
        go, py = await twin.both("GET", items)
        same(go, py, "владельцы после вложения")
        go, py = await twin.both("PUT", f"{items}/{made['нож'][1]}", data=form({"name": "Нож", "contained_items": [
            {"item_id": made["камень"][0]}]}))
        same(go, py, "чужое вложение")
        go, py = await twin.both("PUT", f"{items}/{made['нож'][1]}", data=form({"name": "Нож", "contained_items": [
            {"item_id": str(uuid.uuid4())}]}))
        same(go, py, "нет вложения")
        go, py = await twin.both("POST", f"{items}/{made['камень'][0]}/reset-owner")
        same(go, py, "сброс владельца")

        # Удаление.
        go = await gm.http.delete(f"{npcs}/{trader}")
        py = await twin.py.delete(f"{npcs}/{twin_trader}")
        assert go.json() == py.json() == {"ok": True}
        go, py = await twin.both("DELETE", f"{npcs}/{trader}")
        same(go, py, "удалённый НПС")
        go = await gm.http.delete(f"{items}/{made['нож'][0]}")
        py = await twin.py.delete(f"{items}/{made['нож'][1]}")
        assert go.json() == py.json() == {"ok": True}
        go, py = await twin.both("GET", items)
        same(go, py, "предметы после удаления")

        # Чужой предмет в руки НПС без согласия — 409 (Python при этом успевает создать НПС).
        stone = made["камень"][1]
        await gm.http.put(f"{npcs}/{twin_trader}", data=form({"name": "x", "force": True}))
        held = await gm.http.post(npcs, data=form({"name": "Держатель", "force": True, "owned_items": [{"item_id": stone}]}))
        assert held.status_code == 200, held.text
        go, py = await twin.both("POST", npcs, data=form({"name": "Вор", "force": True, "owned_items": [{"item_id": stone}]}))
        same(go, py, "чужой предмет")
    finally:
        await twin.close()
        await gm.close()


async def test_characters_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        prep = await world.build_scenario(gm)
        sid = prep.id
        base, items = f"/scenarios/{sid}/characters", f"/scenarios/{sid}/items"
        swords = []
        for _ in range(2):
            done = await gm.http.post(items, data=form({"name": "Шпага"}))
            swords.append(done.json()["item"]["id"])
        body = {"name": "Мира", "short_desc": "воровка", "story": "<p>с юга</p>", "force": True,
                "data": {"hp": 8}, "tags": ["герой"], "location_id": prep.places["лес"], "bound_user_id": gm.id}
        go = await gm.http.post(base, data=form(body | {"owned_items": [{"item_id": swords[0]}]}))
        py = await twin.py.post(base, data=form(body | {"owned_items": [{"item_id": swords[1]}]}))
        assert go.status_code == py.status_code == 200, go.text + py.text
        stale = {"containers", "owned_items"}
        assert masked({k: v for k, v in go.json()["character"].items() if k not in stale}) == \
               masked({k: v for k, v in py.json()["character"].items() if k not in stale})
        mira, twin_mira = go.json()["character"]["id"], py.json()["character"]["id"]
        assert masked(go.json()["character"]) == masked((await twin.py.get(f"{base}/{twin_mira}")).json()
                                                        | {"card_version": None})

        go, py = await twin.both("POST", base, data=form({"name": "Без правил", "data": {"hp": "x"}}))
        same(go, py, "карточка не прошла правила")
        go, py = await twin.both("POST", f"{base}/validate", json={"name": "x", "data": {"hp": 3}})
        same(go, py, "проверка")
        go, py = await twin.both("GET", base)
        same(go, py, "список")
        go, py = await twin.both("GET", f"{base}?limit=1&skip=1")
        same(go, py, "кусок списка")
        go, py = await twin.both("GET", f"{base}/{mira}")
        same(go, py, "карточка")
        go, py = await twin.both("GET", f"{base}/{uuid.uuid4()}")
        same(go, py, "нет персонажа")

        card = (await gm.http.get(f"{base}/{mira}")).json()
        update = {"name": "Мира Тень", "force": True, "card_version": card["card_version"], "data": {"hp": 7},
                  "short_desc": None, "owned_items": []}
        go = await gm.http.put(f"{base}/{mira}", data=form(update))
        assert go.status_code == 200, go.text
        fresh = (await twin.py.get(f"{base}/{mira}")).json()
        assert go.json()["character"] == fresh | {"card_version": None}
        assert go.json()["card_version"] == fresh["card_version"]
        assert go.json()["character"]["short_desc"] == "воровка" and go.json()["character"]["owned_items"] == []
        go, py = await twin.both("PUT", f"{base}/{mira}", data=form(update))
        same(go, py, "старая версия")

        # Удаление: персонаж уходит из сценария; второй раз — 404.
        go = await gm.http.delete(f"{base}/{mira}")
        py = await twin.py.delete(f"{base}/{twin_mira}")
        assert go.json() == py.json() == {"ok": True}
        go, py = await twin.both("DELETE", f"{base}/{mira}")
        same(go, py, "удалённый")
        go, py = await twin.both("GET", base)
        same(go, py, "список после удаления")
    finally:
        await twin.close()
        await gm.close()


def differ(go: Any, py: Any) -> str:
    """Построчная разница двух тел для сообщения об ошибке."""
    import difflib
    lines = [json.dumps(x, sort_keys=True, ensure_ascii=False, indent=1).splitlines() for x in (go, py)]
    return "\n".join(difflib.unified_diff(lines[0], lines[1], "Go", "Python", n=2, lineterm=""))


def unordered(value: Any) -> Any:
    """Списки объектов без порядка и без версии: связи Python читает в порядке строк в базе."""
    if isinstance(value, dict):
        return {k: unordered(v) for k, v in value.items() if k != "card_version"}
    if isinstance(value, list):
        out = [unordered(v) for v in value]
        if all(isinstance(v, dict) for v in out):
            out.sort(key=lambda v: json.dumps(v, sort_keys=True, ensure_ascii=False))
        return out
    return value


def unplaced(value: Any) -> Any:
    """masked и без ссылок на саму локацию: у двойников она своя."""
    if isinstance(value, dict):
        return {k: ("…" if k in ("location_id", "source_location_id", "story_beat_id") else unplaced(v)) for k, v in masked(value).items()}
    if isinstance(value, list):
        return [unplaced(v) for v in value]
    return value


async def test_locations_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        prep = await world.build_scenario(gm)
        sid = prep.id
        base = f"/scenarios/{sid}/locations"

        # Шаблонный НПС, доступный сценарию напрямую, и трек для заготовки сцены.
        template, track = uuid.uuid4(), uuid.uuid4()
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            await conn.execute("INSERT INTO npc (id, name, tags, data) VALUES ($1, 'Бандит', '[\"template\", \"enemy\"]', '{}')",
                               template)
            await conn.execute("INSERT INTO scenario_template_entity_link (id, scenario_id, entity_kind, entity_id) "
                               "VALUES ($1, $2, 'npc', $3)", uuid.uuid4(), uuid.UUID(sid), template)
            await conn.execute("INSERT INTO audio_track (id, name, url, tags) VALUES ($1, 'Ветер', '/media/audio/wind.mp3', '[]')",
                               track)
        finally:
            await conn.close()

        def card(**extra: Any) -> dict:
            return {
                "name": "Застава", "description_for_master": "тайна", "description_for_players": "ворота",
                "force": True, "data": {}, "tags": ["граница", "loc:building"], "is_start": True,
                "icon_url": "https://example.com", "map_width": 800, "map_height": 600,
                "map_grid": {"cols": 10, "rows": 8, "cell_w": 80},
                "excalidraw_map_json": {"elements": [], "appState": {"zoom": 1.5}},
                "map_objects": [
                    {"name": "Башня", "source_location_id": sid, "color": "#ff0000", "alpha": 1,
                     "polygon_list": [{"x": 0, "y": 0}, {"x": 10.5, "y": 0}, {"x": 10, "y": 10}]},
                    {"name": "Двор", "source_location_id": sid, "color": "#00ff00", "is_line": True,
                     "target_location_id": prep.places["лес"], "polygon_list": [{"x": 1, "y": 2}]},
                ],
                "sublocations": [{"name": "Казарма", "kind": "room"}, {"name": "Подвал", "kind": "dungeon"},
                                 {"name": "Склад"}],
                "scene_exposures": [
                    {"name": "Дозор", "order_num": 0, "npc_ids": [prep.npcs["Волк"], prep.npcs["Гоблин"]],
                     "item_ids": [prep.items["Меч"], prep.items["Факел"]],
                     "template_npc_ids": [{"id": str(template), "qty": 3}],
                     "obstacles": [{"name": "Запертая дверь", "data": {"dc": 12}}],
                     "audio_ids": [{"audio_track_id": str(track), "volume": 0.8}]},
                    {"name": "Ночь", "order_num": 1},
                ],
                **extra,
            }

        # Создание у каждой стороны своё; сравниваем с тем, что Python перечитывает.
        go, py = await twin.both("POST", base, data=form(card()))
        assert go.status_code == py.status_code == 200, go.text + py.text
        here, there = go.json()["location"]["id"], py.json()["location"]["id"]
        reread = (await twin.py.get(f"{base}/{there}")).json()
        a, b = unplaced(go.json()["location"]), unplaced(
            {k: v for k, v in reread.items() if k not in ("data", "sublocations")} | {"card_version": None})
        assert a == b, differ(a, b)
        assert {k: v for k, v in go.json().items() if k != "location"} == \
               {k: v for k, v in py.json().items() if k != "location"}

        # Чтение одного и того же: тела и версии совпадают.
        go, py = await twin.both("GET", f"{base}/{there}")
        assert go.status_code == 200 and unordered(go.json()) == unordered(py.json()), \
            differ(unordered(go.json()), unordered(py.json()))
        for what, path in {"карточка": f"{base}/{here}", "список": base,
                           "кусок": f"{base}?skip=1&limit=2", "чужой номер": f"{base}?limit=abc",
                           "нет такой": f"{base}/{uuid.uuid4()}", "кривой id": f"{base}/xyz"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        loc = (await gm.http.get(f"{base}/{here}")).json()
        assert loc["data"]["map_grid"]["cols"] == 10 and loc["map_type"] == "excalidraw"
        assert {s["name"]: s["kind"] for s in loc["sublocations"]} == {"Казарма": "room", "Подвал": "dungeon", "Склад": None}
        guard = loc["scene_exposures"][0]
        assert guard["template_npc_links"][0]["qty"] == 3 and guard["audio_tracks"][0]["volume"] == 0.8

        # Правка: версия прочитанного; заготовки по id, подлокации переименованы и сменили вид.
        subs = [{"id": s["id"], "name": s["name"] + "!", **({"kind": "room"} if s["name"] == "Склад" else {})}
                for s in loc["sublocations"] if s["name"] != "Подвал"]
        body = card(card_version=loc["card_version"], name="Застава 2", map_grid=None, sublocations=subs,
                    scene_exposures=[{"id": guard["id"], "name": "Дозор", "order_num": 0, "npc_ids": [prep.npcs["Староста"]],
                                      "template_npc_ids": [{"id": str(template)}, {"id": str(template), "qty": 2}]}],
                    description_for_players="открытые ворота", is_start=None)
        go = await gm.http.put(f"{base}/{here}", data=form(body))
        assert go.status_code == 200, go.text
        fresh = (await twin.py.get(f"{base}/{here}")).json()
        assert go.json()["card_version"] == fresh["card_version"]
        assert go.json()["location"] == {k: v for k, v in fresh.items() if k not in ("data", "sublocations")} | \
               {"card_version": None}
        assert fresh["data"]["map_grid"]["cols"] == 10 and fresh["is_start"] is True
        assert sorted(s["name"] for s in fresh["sublocations"]) == ["Казарма!", "Склад!"]
        go, py = await twin.both("PUT", f"{base}/{here}", data=form(body))
        same(go, py, "старая версия")

        # Ошибки: нет локации, нет родителя, чужой вид, неизвестный вид, нет НПС, чужая заготовка.
        for what, path, extra in [
            ("нет локации", f"{base}/{uuid.uuid4()}", {}),
            ("нет родителя", f"{base}/{there}", {"parent_location_id": str(uuid.uuid4())}),
            ("вид не к месту", f"{base}/{there}", {"sublocations": [{"name": "Мир", "kind": "world"}]}),
            ("неизвестный вид", f"{base}/{there}", {"sublocations": [{"name": "Х", "kind": "замок"}]}),
            ("нет НПС", f"{base}/{there}", {"scene_exposures": [{"name": "x", "npc_ids": [str(uuid.uuid4())]}]}),
            ("нет шаблона", f"{base}/{there}", {"scene_exposures": [{"name": "x", "template_npc_ids": [{"id": prep.npcs["Волк"]}]}]}),
            ("чужая заготовка", f"{base}/{there}", {"scene_exposures": [{"id": guard["id"], "name": "x"}]}),
            ("пустое препятствие", f"{base}/{there}", {"scene_exposures": [{"name": "x", "obstacles": [{"name": " "}]}]}),
        ]:
            go, py = await twin.both("PUT", path, data=form(card(**extra)))
            same(go, py, what)
        for what, body in {"годная": card(), "без описаний": {"name": "x"}}.items():
            go, py = await twin.both("POST", f"{base}/validate", json=body)
            same(go, py, f"проверка {what}")

        # Подлокации с карты.
        cut = {"items": [{"name": "Колодец", "polygon": [{"x": 1, "y": 1}], "description_for_master": "глубокий"},
                         {"name": "Ворота", "polygon": []}]}
        go = await gm.http.post(f"{base}/{here}/sublocation-from-map", json=cut)
        py = await twin.py.post(f"{base}/{there}/sublocation-from-map", json=cut)
        assert go.status_code == py.status_code == 200, go.text + py.text
        # Двойник не переименован: имя родителя у сторон разное.
        a, b = ([masked(x) | {"parent_location_id": None, "parent_location_name": None} for x in r.json()["created"]]
                for r in (go, py))
        assert a == b, differ(a, b)
        go, py = await twin.both("POST", f"{base}/{here}/sublocation-from-map", json={"items": [{"name": "x"}]})
        same(go, py, "без контура")

        go, py = await twin.both("GET", base)
        same(go, py, "список после правок")

        # Удаление: вложенные места остаются без родителя.
        go = await gm.http.delete(f"{base}/{here}")
        py = await twin.py.delete(f"{base}/{there}")
        assert go.status_code == py.status_code == 204, go.text + py.text
        go, py = await twin.both("DELETE", f"{base}/{here}")
        same(go, py, "удалённая")
        go, py = await twin.both("GET", base)
        same(go, py, "список после удаления")
    finally:
        await twin.close()
        await gm.close()


async def test_story_beats_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        prep = await world.build_scenario(gm)
        sid = prep.id
        base = f"/scenarios/{sid}/story_beats"

        def card(**extra: Any) -> dict:
            return {"name": "Засада", "order_num": 2, "text_for_master": "гоблины ждут", "tags": ["бой"],
                    "img_url": "https://example.com/a.png", "location_ids": [prep.places["лес"]],
                    "npc_ids": [prep.npcs["Гоблин"]], "data": {"x": 1},
                    "scene_exposures": [{"name": "Кусты", "npc_ids": [prep.npcs["Гоблин"]], "item_ids": [prep.items["Лук"]],
                                         "obstacles": [{"name": "Овраг"}]}], **extra}

        go, py = await twin.both("POST", base, data=form(card()))
        assert go.status_code == py.status_code == 200, go.text + py.text
        here, there = go.json()["story_beat"]["id"], py.json()["story_beat"]["id"]
        a, b = (unplaced(x) for x in (go.json(), py.json()))
        assert a == b, differ(a, b)
        first = (await gm.http.post(base, data=form({"name": "Начало", "order_num": 0}))).json()["story_beat"]["id"]

        for what, path in {"узел": f"{base}/{here}", "двойник": f"{base}/{there}", "список": base,
                           "кусок": f"{base}?skip=1&limit=1", "нет такого": f"{base}/{uuid.uuid4()}"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)

        # Правка: пустое не трогает старое, родитель, повтор той же локации у Go не падает.
        body = card(name="Засада!", text_for_master=None, img_url=None, parent_story_beat_id=first, location_ids=[],
                    npc_ids=[], scene_exposures=[])
        go, py = await twin.both("PUT", f"{base}/{here}", data=form(body))
        assert go.status_code == 200, go.text
        assert go.json()["story_beat"] == (await twin.py.get(f"{base}/{here}")).json()
        assert go.json()["story_beat"]["text_for_master"] == "гоблины ждут"
        again = await gm.http.put(f"{base}/{here}", data=form(card()))
        assert again.status_code == 200, again.text

        for what, path, extra in [
            ("нет узла", f"{base}/{uuid.uuid4()}", {}),
            ("нет локации", f"{base}/{there}", {"location_ids": [str(uuid.uuid4())]}),
            ("нет НПС", f"{base}/{there}", {"location_ids": [], "npc_ids": [str(uuid.uuid4())]}),
            ("чужая заготовка", f"{base}/{there}", {"location_ids": [], "npc_ids": [],
                                                   "scene_exposures": [{"id": str(uuid.uuid4()), "name": "x"}]}),
        ]:
            go, py = await twin.both("PUT", path, data=form(card(**extra)))
            same(go, py, what)
        for what, body in {"годный": card(), "без имени": {"order_num": 1}, "кривой порядок": {"name": "x", "order_num": "a"}}.items():
            go, py = await twin.both("POST", f"{base}/validate", json=body)
            same(go, py, f"проверка {what}")

        go = await gm.http.delete(f"{base}/{first}")
        py = await twin.py.delete(f"{base}/{there}")
        assert go.json() == py.json() == {"ok": True}
        go, py = await twin.both("DELETE", f"{base}/{first}")
        same(go, py, "удалённый")
        go, py = await twin.both("GET", base)
        same(go, py, "список после удаления")
        assert go.json()[0]["parent_story_beat_id"] is None
    finally:
        await twin.close()
        await gm.close()


async def test_scenarios_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    try:
        prep = await world.build_scenario(gm)

        # Создание: у каждой стороны свой сценарий. created у Python — время запуска процесса.
        body = {"name": "Порт", "data": {"a": 1}, "intro": "туман", "max_players": "4", "rule_id_str": "dungeon_world",
                "scenario_starts_at": "2027-01-05T18:00:00+03:00"}
        # С icon_url Python падает с 500 (пишет в базу HttpUrl, а не строку), Go сохраняет адрес.
        go = await gm.http.post("/scenarios", json=body | {"icon_url": "https://example.com"})
        assert go.status_code == 200 and go.json()["icon_url"] == "https://example.com/", go.text
        go, py = await twin.both("POST", "/scenarios", json=body)
        assert go.status_code == py.status_code == 200, go.text + py.text
        a, b = ({k: v for k, v in masked(r.json()).items() if k != "created"} for r in (go, py))
        assert a == b, differ(a, b)
        made = go.json()["id"]
        for what, bad in {"без имени": {"data": {}}, "кривая дата": {"name": "x", "scenario_starts_at": "вчера"},
                          "не объект": [1], "кривой адрес": {"name": "x", "icon_url": "ftp://x"}}.items():
            go, py = await twin.both("POST", "/scenarios", json=bad)
            same(go, py, f"создание {what}")
        go, py = await guest.both("POST", "/scenarios", json=body)
        same(go, py, "игрок создаёт")

        # Чтение: карточка со счётчиками и наборами, список со своими правами.
        for what, path in {"новый": f"/scenarios/{made}", "заготовка": f"/scenarios/{prep.id}",
                           "нет такого": f"/scenarios/{uuid.uuid4()}", "кривой id": "/scenarios/xyz",
                           "список": "/scenarios", "со слэшем": "/scenarios/", "по правилам": "/scenarios?rule_id_str=dungeon_world&limit=500",
                           "кривой лимит": "/scenarios?limit=abc"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        go, py = await stranger.both("GET", f"/scenarios/{prep.id}")
        same(go, py, "чужой сценарий")
        go, py = await stranger.both("GET", "/scenarios?limit=500")
        same(go, py, "чужой список")
        go, py = await guest.both("GET", "/scenarios")
        same(go, py, "игрок читает список")

        # Правка формой: пустые поля — None, правка ставит отметку (второй раз в ту же минуту — нет).
        edit = {"name": "Порт 2", "intro": "", "max_players": "", "rule_id_str": "dungeon_world",
                "scenario_starts_at": "2027-02-01T10:00:00Z"}
        go, py = await twin.both("PUT", f"/scenarios/{made}", data=edit)
        same(go, py, "правка")
        assert go.json()["intro"] is None and go.json()["max_players"] is None and go.json()["edited_at"]
        for what, who, path, data in [
            ("без имени", twin, f"/scenarios/{made}", {"intro": "x"}),
            ("кривое число", twin, f"/scenarios/{made}", {"name": "x", "max_players": "много"}),
            ("кривая дата", twin, f"/scenarios/{made}", {"name": "x", "scenario_starts_at": "потом"}),
            ("нет такого", twin, f"/scenarios/{uuid.uuid4()}", {"name": "x"}),
            ("чужой", stranger, f"/scenarios/{made}", {"name": "x"}),
        ]:
            go, py = await who.both("PUT", path, data=data)
            same(go, py, f"правка {what}")

        # Наборы шаблонов: привязать, перепривязать, чужие правила, отвязать.
        pack, foreign = uuid.uuid4(), uuid.uuid4()
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            await conn.execute("INSERT INTO entity_pack (id, rule_id_str, name) VALUES ($1, 'dungeon_world', 'Звери'), "
                               "($2, 'gumshoe', 'Улики')", pack, foreign)
        finally:
            await conn.close()
        links = f"/scenarios/{made}/template_sets"
        for what, who, method, path in [
            ("привязка", twin, "POST", f"{links}/{pack}?order_num=3"),
            ("выключить", twin, "POST", f"{links}/{pack}?enabled=false&order_num=1"),
            ("кривой флаг", twin, "POST", f"{links}/{pack}?enabled=может"),
            ("чужие правила", twin, "POST", f"{links}/{foreign}"),
            ("нет набора", twin, "POST", f"{links}/{uuid.uuid4()}"),
            ("чужой сценарий", stranger, "POST", f"{links}/{pack}"),
            ("чужой отвязывает", stranger, "DELETE", f"{links}/{pack}"),
            ("нет связи", twin, "DELETE", f"{links}/{foreign}"),
        ]:
            go, py = await who.both(method, path)
            same(go, py, what)
        go, py = await twin.both("POST", f"{links}/{pack}?order_num=2")
        go, py = await twin.both("GET", f"/scenarios/{made}")
        same(go, py, "после привязки")
        assert str(pack) in go.json()["linked_template_set_ids"]
        go = await gm.http.delete(f"{links}/{pack}")
        py = await twin.py.delete(f"{links}/{pack}")
        assert go.json() == {"ok": True} and py.status_code == 404
    finally:
        for t in (twin, stranger, guest):
            await t.close()
        for p in (gm, other, player):
            await p.close()


async def test_pack_templates_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        pack = uuid.uuid4()
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            await conn.execute("INSERT INTO entity_pack (id, rule_id_str, name) VALUES ($1, 'dungeon_world', 'Звери')", pack)
        finally:
            await conn.close()
        base = f"/template_sets/{pack}"

        # Предметы, НПС с вещами и персонажи — по одному на каждую сторону.
        made: dict[str, tuple[str, str]] = {}
        for what, path, body in [
            ("меч", "items", {"name": "Меч", "data": {"weight": 2}, "tags": ["оружие"], "quest_html_mark": "<i>!</i>",
                              "icon_url": "https://example.com"}),
            ("щит", "items", {"name": "Щит"}),
            ("волк", "npcs", {"name": "Волк", "force": True, "data": {"hp": 5}, "description_for_master": "серый"}),
            ("герой", "characters", {"name": "Герой", "force": True, "short_desc": "смелый", "data": {}}),
        ]:
            go, py = await twin.both("POST", f"{base}/{path}", data=form(body))
            assert go.status_code == py.status_code == 200, go.text + py.text
            a, b = masked(go.json()), masked(py.json())
            assert a == b, f"{what}\n{differ(a, b)}"
            key = {"items": "item", "npcs": "npc", "characters": "character"}[path]
            made[what] = (go.json()[key]["id"], py.json()[key]["id"])
            assert "template" in go.json()[key]["tags"]

        go, py = await twin.both("POST", f"{base}/npcs", data=form({"name": "Без силы", "data": {"hp": 5}}))
        same(go, py, "карточка не прошла правила")
        for what, path, body in [("годный", "npcs", {"name": "x", "data": {"hp": 3}}), ("пустой", "items", {"name": "x"}),
                                 ("без имени", "characters", {"data": {}})]:
            go, py = await twin.both("POST", f"{base}/{path}/validate", json=body)
            same(go, py, f"проверка {what}")

        # Вещи шаблона: чужие из набора — 409, не из набора — 400.
        sword, shield = made["меч"], made["щит"]
        go = await gm.http.put(f"{base}/npcs/{made['волк'][0]}", data=form(
            {"name": "Волк", "force": True, "data": {"hp": 6}, "owned_items": [{"item_id": sword[0]}]}))
        py = await twin.py.put(f"{base}/npcs/{made['волк'][1]}", data=form(
            {"name": "Волк", "force": True, "data": {"hp": 6}, "owned_items": [{"item_id": sword[1]}]}))
        assert go.status_code == py.status_code == 200, go.text + py.text
        # Python отвечает на правку старым списком вещей (связи остались в сессии); сверяем с перечитанным.
        reread = (await twin.py.get(f"{base}/npcs/{made['волк'][1]}")).json()
        a, b = masked(go.json()["npc"]), masked(reread)
        assert a == b, differ(a, b)
        assert [i["name"] for i in go.json()["npc"]["owned_items"]] == ["Меч"]
        for what, links in {"чужой": [{"item_id": sword[0]}], "не из набора": [{"item_id": str(uuid.uuid4())}]}.items():
            go, py = await twin.both("PUT", f"{base}/characters/{made['герой'][1]}", data=form(
                {"name": "Герой", "force": True, "owned_items": links}))
            same(go, py, f"вещи {what}")
        go = await gm.http.put(f"{base}/items/{shield[0]}", data=form({"name": "Щит", "contained_items": [
            {"item_id": sword[0], "take_from_other_owner": True}]}))
        py = await twin.py.put(f"{base}/items/{shield[1]}", data=form({"name": "Щит", "contained_items": [
            {"item_id": sword[1], "take_from_other_owner": True}]}))
        reread = (await twin.py.get(f"{base}/items/{shield[1]}")).json()
        a, b = masked(go.json()["item"]), masked(reread)
        assert a == b, differ(a, b)

        for what, path in {"НПС": f"{base}/npcs", "предметы": f"{base}/items", "персонажи": f"{base}/characters",
                           "кусок": f"{base}/items?skip=1&limit=2", "волк": f"{base}/npcs/{made['волк'][0]}",
                           "щит": f"{base}/items/{shield[1]}", "герой": f"{base}/characters/{made['герой'][0]}",
                           "нет шаблона": f"{base}/npcs/{uuid.uuid4()}", "кривой id": f"{base}/items/xyz",
                           "нет набора": f"/template_sets/{uuid.uuid4()}/npcs"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)

        for what in ("волк", "герой", "меч"):
            path = {"волк": "npcs", "герой": "characters", "меч": "items"}[what]
            go = await gm.http.delete(f"{base}/{path}/{made[what][0]}")
            py = await twin.py.delete(f"{base}/{path}/{made[what][1]}")
            assert go.json() == py.json() == {"ok": True}, what
            go, py = await twin.both("DELETE", f"{base}/{path}/{made[what][0]}")
            same(go, py, f"удалённый {what}")
        go, py = await twin.both("GET", f"{base}/items")
        same(go, py, "предметы после удаления")
    finally:
        await twin.close()
        await gm.close()


async def test_entity_packs_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger = Twin(gm), Twin(other)
    rule = f"правила-{uuid.uuid4().hex[:8]}"
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        # Наборы: создание (пустые теги выкидываются), плохие тела, список, чтение, правка.
        go, py = await twin.both("POST", f"/rules/{rule}/entity_packs",
                                 json={"name": "Звери", "rule_id_str": "любые", "tags": ["лес", ""]})
        same(go, py, "новый набор", fresh=True)
        packs = go.json()["id"], py.json()["id"]
        for what, body in {"без имени": {"rule_id_str": rule}, "без правил": {"name": "x"},
                           "теги не список": {"name": "x", "rule_id_str": rule, "tags": "лес"},
                           "имя числом": {"name": 5, "rule_id_str": rule}}.items():
            go, py = await twin.both("POST", f"/rules/{rule}/entity_packs", json=body)
            same(go, py, what)
        go, py = await twin.both("GET", f"/rules/{rule}/entity_packs")
        assert go.status_code == py.status_code == 200
        assert sorted(go.json(), key=lambda p: p["id"]) == sorted(py.json(), key=lambda p: p["id"])
        assert len(go.json()) == 2
        for what, path in {"набор": f"/entity_packs/{packs[0]}", "нет набора": f"/entity_packs/{uuid.uuid4()}",
                           "кривой id": "/entity_packs/xyz", "пустые правила": "/rules/нет/entity_packs"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        for what, body in {"пустое имя": {"name": "  "}, "имя": {"name": "  Птицы "}, "теги": {"tags": ["небо", ""]},
                           "ничего": {}, "null": {"name": None, "tags": None}, "теги не список": {"tags": 1}}.items():
            go = await gm.http.patch(f"/entity_packs/{packs[0]}", json=body)
            py = await twin.py.patch(f"/entity_packs/{packs[1]}", json=body)
            same(go, py, f"правка: {what}", fresh=True)
        go, py = await twin.both("PATCH", f"/entity_packs/{uuid.uuid4()}", json={"name": "x"})
        same(go, py, "правка без набора")

        # Шаблоны: свои правила, в наборе, ничей, не шаблон, привязанный к сценарию, чужие правила.
        sid = (await gm.post("/scenarios", {"name": "Шаблоны", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        ids = {k: uuid.uuid4() for k in ("свой", "в наборе", "ничей", "не шаблон", "в сценарии", "чужой", "меч")}
        for what, tags, data, scenario in [
            ("свой", ["template", "зверь"], {"rule_id_str": f" {rule} "}, None),
            ("в наборе", ["template"], {}, None),
            ("ничей", ["template"], None, None),
            ("не шаблон", [], {"rule_id_str": rule}, None),
            ("в сценарии", ["template"], {"rule_id_str": rule}, sid),
            ("чужой", ["template"], {"rule_id_str": "dungeon_world"}, None),
        ]:
            await conn.execute("INSERT INTO npc (id, name, tags, data, scenario_id) VALUES ($1, $2, $3, $4, $5)",
                               ids[what], f"Зверь {what}", json.dumps(tags),
                               None if data is None else json.dumps(data), scenario)
        await conn.execute("""INSERT INTO game_item (id, name, tags, data) VALUES ($1, 'Меч', '["template"]', $2)""",
                           ids["меч"], json.dumps({"rule_id_str": rule}))
        for pack in packs:
            await conn.execute("""INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id)
                                  VALUES ($1, $2, 'npc', $3)""", uuid.uuid4(), uuid.UUID(pack), ids["в наборе"])

        for what, path in {"НПС правил": f"/rules/{rule}/template_entities/npc",
                           "поиск": f"/rules/{rule}/template_entities/npc?search=%20набор",
                           "кусок": f"/rules/{rule}/template_entities/npc?skip=1&limit=1",
                           "предметы": f"/rules/{rule}/template_entities/game_item",
                           "кривой вид": f"/rules/{rule}/template_entities/монстр",
                           "кривой skip": f"/rules/{rule}/template_entities/npc?skip=много",
                           "в набор": f"/entity_packs/{packs[0]}/browse_template_entities/npc",
                           "в набор без набора": f"/entity_packs/{uuid.uuid4()}/browse_template_entities/npc"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        listed = {n["name"] for n in (await gm.get(f"/rules/{rule}/template_entities/npc"))}
        assert listed == {"Зверь в наборе"}  # правила в data сравниваются без обрезки пробелов

        # Добавление в набор: свой — можно, второй раз — нет, остальные — каждый со своей причиной.
        for what, body in {"свой": {"entity_kind": "npc", "entity_id": str(ids["свой"])},
                           "свой ещё раз": {"entity_kind": "npc", "entity_id": str(ids["свой"])},
                           "в наборе": {"entity_kind": "npc", "entity_id": str(ids["в наборе"])},
                           "ничей": {"entity_kind": "npc", "entity_id": str(ids["ничей"])},
                           "не шаблон": {"entity_kind": "npc", "entity_id": str(ids["не шаблон"])},
                           "в сценарии": {"entity_kind": "npc", "entity_id": str(ids["в сценарии"])},
                           "чужой": {"entity_kind": "npc", "entity_id": str(ids["чужой"])},
                           "нет такого": {"entity_kind": "player_character", "entity_id": str(uuid.uuid4())},
                           "кривой вид": {"entity_kind": "монстр", "entity_id": str(ids["свой"])},
                           "без id": {"entity_kind": "npc"}}.items():
            go = await gm.http.post(f"/entity_packs/{packs[0]}/members", json=body)
            py = await twin.py.post(f"/entity_packs/{packs[1]}/members", json=body)
            same(go, py, f"в набор: {what}")
        go, py = await twin.both("POST", f"/entity_packs/{uuid.uuid4()}/members",
                                 json={"entity_kind": "npc", "entity_id": str(ids["свой"])})
        same(go, py, "в набор без набора")
        go = await gm.http.get(f"/entity_packs/{packs[0]}/browse_template_entities/npc")
        py = await twin.py.get(f"/entity_packs/{packs[1]}/browse_template_entities/npc")
        same(go, py, "в набор после добавления")
        assert go.json() == []

        # Шаблоны сценария: по сценарию на сторону, правила — те же.
        scenarios = []
        for _ in range(2):
            made = (await gm.post("/scenarios", {"name": "Свои шаблоны", "rule_id_str": "dungeon_world", "data": {}}))["id"]
            await conn.execute("UPDATE scenario SET rule_id_str = $2 WHERE id = $1", uuid.UUID(made), rule)
            scenarios.append(made)
        go = await gm.http.get(f"/scenarios/{scenarios[0]}/browse_template_entities/npc")
        py = await twin.py.get(f"/scenarios/{scenarios[1]}/browse_template_entities/npc")
        same(go, py, "шаблоны для сценария")
        for what, body in {"свой": {"entity_kind": "npc", "entity_id": str(ids["свой"]), "order_num": 2},
                           "выключить": {"entity_kind": "npc", "entity_id": str(ids["свой"]), "enabled": False},
                           "в наборе": {"entity_kind": "npc", "entity_id": str(ids["в наборе"])},
                           "предмет": {"entity_kind": "game_item", "entity_id": str(ids["меч"])},
                           "ничей": {"entity_kind": "npc", "entity_id": str(ids["ничей"])},
                           "чужой": {"entity_kind": "npc", "entity_id": str(ids["чужой"])},
                           "не шаблон": {"entity_kind": "npc", "entity_id": str(ids["не шаблон"])},
                           "кривой вид": {"entity_kind": "монстр", "entity_id": str(ids["свой"])},
                           "порядок строкой": {"entity_kind": "npc", "entity_id": str(ids["в наборе"]),
                                               "order_num": "x"}}.items():
            go = await gm.http.post(f"/scenarios/{scenarios[0]}/template_entities", json=body)
            py = await twin.py.post(f"/scenarios/{scenarios[1]}/template_entities", json=body)
            same(go, py, f"к сценарию: {what}")
        links = await conn.fetch("""SELECT scenario_id::text, entity_kind, entity_id, enabled, order_num
                                    FROM scenario_template_entity_link WHERE scenario_id = ANY($1::uuid[])
                                    ORDER BY entity_kind, entity_id""", [uuid.UUID(s) for s in scenarios])
        assert [tuple(r)[1:] for r in links if r[0] == scenarios[0]] == [tuple(r)[1:] for r in links if r[0] == scenarios[1]]
        assert len(links) == 6
        go = await gm.http.get(f"/scenarios/{scenarios[0]}/browse_template_entities/npc")
        py = await twin.py.get(f"/scenarios/{scenarios[1]}/browse_template_entities/npc")
        same(go, py, "шаблоны для сценария после привязки")
        assert [n["name"] for n in go.json()] == ["Зверь свой"]  # выключенная связь не прячет шаблон

        for what, (person, method, path, body) in {
            "чужой смотрит": (stranger, "GET", f"/scenarios/{scenarios[0]}/browse_template_entities/npc", None),
            "чужой привязывает": (stranger, "POST", f"/scenarios/{scenarios[0]}/template_entities",
                                  {"entity_kind": "npc", "entity_id": str(ids["свой"])}),
            "чужой отвязывает": (stranger, "DELETE", f"/scenarios/{scenarios[0]}/template_entities/npc/{ids['свой']}", None),
            "нет сценария": (twin, "GET", f"/scenarios/{uuid.uuid4()}/browse_template_entities/npc", None),
            "привязка без сценария": (twin, "POST", f"/scenarios/{uuid.uuid4()}/template_entities",
                                      {"entity_kind": "npc", "entity_id": str(ids["свой"])}),
            "сценарий без правил": (twin, "GET", f"/scenarios/{sid}/browse_template_entities/npc", None),
            "кривой id": (twin, "DELETE", f"/scenarios/{scenarios[0]}/template_entities/npc/xyz", None),
        }.items():
            if what == "сценарий без правил":
                await conn.execute("UPDATE scenario SET rule_id_str = NULL WHERE id = $1", uuid.UUID(sid))
            go, py = await person.both(method, path, **({"json": body} if body is not None else {}))
            same(go, py, what)

        for scenario in scenarios:
            for kind, entity in (("npc", ids["свой"]), ("npc", uuid.uuid4())):
                go = await gm.http.delete(f"/scenarios/{scenario}/template_entities/{kind}/{entity}")
                assert go.status_code == 200 and go.json() == {"ok": True}, go.text
        left = await conn.fetchval("""SELECT count(*) FROM scenario_template_entity_link
                                      WHERE scenario_id = ANY($1::uuid[]) AND entity_id = $2""", [uuid.UUID(s) for s in scenarios], ids["свой"])
        assert left == 0
    finally:
        await conn.close()
        await twin.close()
        await stranger.close()
        await gm.close()
        await other.close()


async def test_name_packs_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    try:
        # Наборы: создание с обрезкой имени, плохие тела, чтение, правка.
        go, py = await twin.both("POST", "/name_packs", json={"name": "  Эльфы ", "tags": ["лес", ""]})
        same(go, py, "новый набор", fresh=True)
        packs = go.json()["id"], py.json()["id"]
        for what, body in {"пустое имя": {"name": " "}, "без имени": {}, "теги null": {"name": "x", "tags": None},
                           "имя числом": {"name": 1}}.items():
            go, py = await twin.both("POST", "/name_packs", json=body)
            same(go, py, what)
        go, py = await guest.both("GET", "/name_packs")
        same(go, py, "игрок")
        go, py = await twin.both("GET", "/name_packs")
        assert go.status_code == py.status_code == 200
        assert sorted(go.json(), key=lambda p: p["id"]) == sorted(py.json(), key=lambda p: p["id"])
        for what, path in {"набор": f"/name_packs/{packs[0]}", "нет набора": f"/name_packs/{uuid.uuid4()}",
                           "кривой id": "/name_packs/xyz", "записи без набора": f"/name_packs/{uuid.uuid4()}/entries"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        for what, body in {"пустое имя": {"name": ""}, "имя": {"name": " Гномы"}, "теги": {"tags": []},
                           "null": {"name": None, "tags": None}}.items():
            go = await gm.http.patch(f"/name_packs/{packs[0]}", json=body)
            py = await twin.py.patch(f"/name_packs/{packs[1]}", json=body)
            same(go, py, f"правка: {what}", fresh=True)

        # Записи: одиночные, пачкой, плохие.
        entries: dict[str, tuple[str, str]] = {}
        for what, body in {"имя": {"text": " Арвен ", "description": "  "},
                           "фамилия": {"text": "Звездная", "part_kind": "family", "tags": ["npc"],
                                       "description": " дом ", "sort_order": "3"},
                           "полное": {"text": "Леголас"}}.items():
            go = await gm.http.post(f"/name_packs/{packs[0]}/entries", json=body)
            py = await twin.py.post(f"/name_packs/{packs[1]}/entries", json=body)
            assert go.status_code == py.status_code == 200, go.text + py.text
            a, b = ({k: v for k, v in x.json().items() if k not in ("id", "pack_id")} for x in (go, py))
            assert a == b, f"{what}\n{differ(a, b)}"
            entries[what] = go.json()["id"], py.json()["id"]
        for what, body in {"пусто": {"text": " "}, "чужая часть": {"text": "x", "part_kind": "title"},
                           "без текста": {}, "кривой порядок": {"text": "x", "sort_order": "много"}}.items():
            go = await gm.http.post(f"/name_packs/{packs[0]}/entries", json=body)
            py = await twin.py.post(f"/name_packs/{packs[1]}/entries", json=body)
            same(go, py, f"запись: {what}")
        go, py = await twin.both("POST", f"/name_packs/{uuid.uuid4()}/entries", json={"text": "x"})
        same(go, py, "запись без набора")
        for what, body in {"пачка": {"lines": "Элронд\r\n  \nГаладриэль\u2028Келеборн "},
                           "пачка фамилий": {"lines": "Лесной", "part_kind": "family", "tags": ["character"]},
                           "пустая пачка": {"lines": " \n "}, "чужая часть": {"lines": "x", "part_kind": "x"},
                           "без строк": {}}.items():
            go = await gm.http.post(f"/name_packs/{packs[0]}/entries/bulk", json=body)
            py = await twin.py.post(f"/name_packs/{packs[1]}/entries/bulk", json=body)
            same(go, py, what)
        go = await gm.http.get(f"/name_packs/{packs[0]}/entries")
        py = await twin.py.get(f"/name_packs/{packs[1]}/entries")
        a, b = ([{k: v for k, v in e.items() if k not in ("id", "pack_id")} for e in x.json()] for x in (go, py))
        assert a == b, differ(a, b)
        assert len(a) == 7

        for what, body in {"текст": {"text": " Арвен Ундомиэль", "description": " дочь ", "sort_order": 9},
                           "часть": {"part_kind": "nickname", "tags": ["npc", ""]},
                           "пустой текст": {"text": ""}, "чужая часть": {"part_kind": "x"},
                           "стереть описание": {"description": ""}, "null": {"sort_order": None}}.items():
            go = await gm.http.patch(f"/name_packs/{packs[0]}/entries/{entries['имя'][0]}", json=body)
            py = await twin.py.patch(f"/name_packs/{packs[1]}/entries/{entries['имя'][1]}", json=body)
            a, b = shape(go), shape(py)
            if isinstance(a[1], dict) and "pack_id" in a[1]:
                a, b = ((s, {k: v for k, v in d.items() if k not in ("id", "pack_id")}) for s, d in (a, b))
            assert a == b, f"{what}\n{differ(a, b)}"
        go, py = await twin.both("PATCH", f"/name_packs/{packs[1]}/entries/{entries['имя'][0]}", json={"text": "x"})
        same(go, py, "запись из другого набора")

        # Наборы в сценарии и имена для генератора.
        scenarios = [(await gm.post("/scenarios", {"name": "Имена", "rule_id_str": "dungeon_world", "data": {}}))["id"]
                     for _ in range(2)]
        for what, query in {"включить": "?order_num=2", "выключить": "?enabled=no", "снова": "?enabled=true",
                            "кривой флаг": "?enabled=может"}.items():
            go = await gm.http.post(f"/scenarios/{scenarios[0]}/name_packs/{packs[0]}{query}")
            py = await twin.py.post(f"/scenarios/{scenarios[1]}/name_packs/{packs[1]}{query}")
            same(go, py, f"к сценарию: {what}")
        go = await gm.http.get(f"/scenarios/{scenarios[0]}/name_generators/pack_entries")
        py = await twin.py.get(f"/scenarios/{scenarios[1]}/name_generators/pack_entries")
        same(go, py, "имена сценария")
        assert len(go.json()["entries"]) == 7
        for what, (person, method, path) in {
            "чужой привязывает": (stranger, "POST", f"/scenarios/{scenarios[0]}/name_packs/{packs[0]}"),
            "чужой отвязывает": (stranger, "DELETE", f"/scenarios/{scenarios[0]}/name_packs/{packs[0]}"),
            "игрок читает имена": (guest, "GET", f"/scenarios/{scenarios[0]}/name_generators/pack_entries"),
            "нет сценария": (twin, "POST", f"/scenarios/{uuid.uuid4()}/name_packs/{packs[0]}"),
            "нет набора": (twin, "POST", f"/scenarios/{scenarios[0]}/name_packs/{uuid.uuid4()}"),
            "имена без сценария": (twin, "GET", f"/scenarios/{uuid.uuid4()}/name_generators/pack_entries"),
        }.items():
            go, py = await person.both(method, path)
            same(go, py, what)

        for what in ("имя", "полное"):
            go = await gm.http.delete(f"/name_packs/{packs[0]}/entries/{entries[what][0]}")
            py = await twin.py.delete(f"/name_packs/{packs[1]}/entries/{entries[what][1]}")
            assert go.json() == py.json() == {"ok": True}
        go = await gm.http.delete(f"/scenarios/{scenarios[0]}/name_packs/{packs[0]}")
        py = await twin.py.delete(f"/scenarios/{scenarios[1]}/name_packs/{packs[1]}")
        assert go.json() == py.json() == {"ok": True}
        go = await gm.http.get(f"/scenarios/{scenarios[0]}/name_generators/pack_entries")
        py = await twin.py.get(f"/scenarios/{scenarios[1]}/name_generators/pack_entries")
        assert go.json() == py.json() == {"entries": []}
    finally:
        await twin.close()
        await stranger.close()
        await guest.close()
        await gm.close()
        await other.close()
        await player.close()


async def test_search_and_mentions_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        sid = (await gm.post("/scenarios", {"name": "Поиск", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        sc = uuid.UUID(sid)
        long = "Начало " + "слово " * 30 + "<b>Дракон</b>&nbsp;спит   в\nпещере " + "хвост " * 30
        ids: dict[str, uuid.UUID] = {k: uuid.uuid4() for k in ("бит", "город", "подвал", "волк", "меч", "герой",
                                                                 "заметка", "счётчик", "чужой", "пусто", "100%")}
        await conn.execute("""INSERT INTO story_beat (id, scenario_id, name, order_num, tags, text_for_master)
                              VALUES ($1, $2, 'Логово дракона', 1, '["сюжет"]', $3)""", ids["бит"], sc, long)
        await conn.execute("""INSERT INTO location (id, scenario_id, name, tags, description_for_players)
                              VALUES ($1, $2, 'Город', '["loc:village", "юг"]', '<p>Тут бывал дракон</p>'),
                                     ($3, $2, 'Подвал', '["loc:room"]', NULL)""", ids["город"], sc, ids["подвал"])
        await conn.execute("""INSERT INTO npc (id, scenario_id, name, tags, description_for_master)
                              VALUES ($1, $2, 'Волк', '["юг", "зверь"]', 'боится ДРАКОНА'),
                                     ($3, $2, 'Пусто', '[]', '<p></p>'),
                                     ($4, $2, 'Скидка 100%', '[]', NULL)""", ids["волк"], sc, ids["пусто"], ids["100%"])
        await conn.execute("""INSERT INTO game_item (id, scenario_id, name, tags, description_for_players)
                              VALUES ($1, $2, 'Драконий меч', '["юг"]', 'острый &amp; длинный')""", ids["меч"], sc)
        await conn.execute("""INSERT INTO player_character (id, name, tags, story) VALUES ($1, 'Герой', '[]', 'видел дракона'),
                              ($2, 'Чужой дракон', '[]', NULL)""", ids["герой"], ids["чужой"])
        await conn.execute("INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'native')",
                           ids["герой"], sc)
        await conn.execute("""INSERT INTO note (id, scenario_id, name, tags, text) VALUES ($1, $2, 'дракон_заметка', '[]', 'x')""",
                           ids["заметка"], sc)
        await conn.execute("""INSERT INTO counter (id, scenario_id, name, value, tags, description)
                              VALUES ($1, $2, 'Ярость', 0, '[]', 'дракон злится')""", ids["счётчик"], sc)
        await gm.post(f"/scenarios/{sid}/fronts", {"name": "Драконы", "description_for_master": "летят"})

        base = f"/scenarios/{sid}"
        for what, path in {
            "дракон": "/search?q=дракон", "со слэшем": "/search/?q=%20Дракон%20", "пусто": "/search?q=%20",
            "теги": "/search?tags=юг", "теги и слово": "/search?q=дракон&tags=юг,%20", "типы": "/search?q=дракон&types=npc,location",
            "чужие типы": "/search?q=дракон&types=бог", "предел": "/search?q=дракон&limit=2", "ноль": "/search?q=дракон&limit=0",
            "кривой предел": "/search?q=дракон&limit=много", "процент": "/search?q=100%25", "подчерк": "/search?q=_",
            "вид локации": "/search?q=город", "упоминания": "/mentions?q=дракон",
            "упоминания по видам": "/mentions?q=дракон&types=NPC,%20item,бог", "упоминания чужих": "/mentions?q=дракон&types=бог",
            "упоминания предел": "/mentions?q=дракон&limit=3", "упоминания без слова": "/mentions",
        }.items():
            go, py = await twin.both("GET", base + path)
            same(go, py, what)
        hits = (await gm.get(f"{base}/search?q=дракон"))
        assert {h["name"] for h in hits} >= {"Логово дракона", "Волк", "Герой", "Драконы", "Ярость"}
        assert "Чужой дракон" not in {h["name"] for h in hits}

        refs = [{"kind": "npc", "id": str(ids["волк"])}, {"kind": "character", "id": str(ids["герой"])},
                {"kind": "character", "id": str(ids["чужой"])}, {"kind": "front", "id": str(ids["волк"])},
                {"kind": "npc", "id": str(ids["волк"])}, {"kind": "location", "id": str(ids["подвал"])},
                {"kind": "item", "id": str(uuid.uuid4())}]
        for what, body in {"ссылки": {"refs": refs}, "пусто": {}, "null": {"refs": None},
                           "кривой id": {"refs": [{"kind": "npc", "id": "x"}]}, "без вида": {"refs": [{"id": str(ids["волк"])}]},
                           "не список": {"refs": "npc"}}.items():
            go, py = await twin.both("POST", f"{base}/mentions/resolve", json=body)
            same(go, py, f"сборка: {what}")
        for what, (person, method, path, body) in {
            "чужой ищет": (stranger, "GET", f"{base}/search?q=дракон", None),
            "игрок ищет": (guest, "GET", f"{base}/search?q=дракон", None),
            "игрок собирает": (guest, "POST", f"{base}/mentions/resolve", {"refs": refs}),
            "чужой собирает": (stranger, "POST", f"{base}/mentions/resolve", {"refs": refs}),
            "нет сценария": (twin, "GET", f"/scenarios/{uuid.uuid4()}/mentions?q=x", None),
        }.items():
            go, py = await person.both(method, path, **({"json": body} if body is not None else {}))
            same(go, py, what)
    finally:
        await conn.close()
        await twin.close()
        await stranger.close()
        await guest.close()
        await gm.close()
        await other.close()
        await player.close()
