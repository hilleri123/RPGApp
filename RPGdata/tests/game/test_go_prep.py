"""Заготовка на Go отвечает как Python.

Один и тот же запрос уходит в дверь на Go и в Python напрямую. Где ответ создаёт
новый объект, сравнивается всё, кроме его id и версии карточки.
"""

from __future__ import annotations

import uuid
from typing import Any
from urllib.parse import quote

import asyncio
import base64
import hashlib
import json
import re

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


async def test_location_library_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    mark = uuid.uuid4().hex[:6]
    try:
        async def scenario(person: stand.Person, title: str, rule: str | None = "dungeon_world") -> uuid.UUID:
            made = uuid.UUID((await person.post("/scenarios", {"name": title, "rule_id_str": "dungeon_world", "data": {}}))["id"])
            if rule != "dungeon_world":
                await conn.execute("UPDATE scenario SET rule_id_str = $2 WHERE id = $1", made, rule)
            return made

        source = await scenario(gm, f"Места {mark}")
        alien = await scenario(other, f"Чужие места {mark}")
        loc = {k: uuid.uuid4() for k in ("город", "таверна", "рынок", "подвал", "лес", "чужой")}
        for key, sc, parent, tags, data, text in [
            ("город", source, None, ["template", "loc:village", "start", "юг"], {"hp": 1, "rule_id_str": "старые"},
             f"<p>Большой  {mark}</p>\n<b>город</b> &amp; порт"),
            ("таверна", source, "город", ["loc:building"], None, None),
            ("рынок", source, "город", ["юг"], {}, ""),
            ("подвал", source, "таверна", ["loc:room", "template"], None, None),
            ("лес", source, None, ["loc:wilds", "юг"], {"x": 2}, f"тёмный {mark}"),
            ("чужой", alien, None, ["template"], None, f"чужой {mark}"),
        ]:
            await conn.execute("""INSERT INTO location (id, scenario_id, parent_location_id, name, tags, data,
                                  description_for_master, description_for_players, is_shown, is_start, icon_url, map_url,
                                  map_width, map_height)
                                  VALUES ($1, $2, $3, $4, $5, $6, $7, $8, true, $9, $10, NULL, 100, 50)""",
                               loc[key], sc, loc[parent] if parent else None, f"{key.capitalize()} {mark}", json.dumps(tags),
                               None if data is None else json.dumps(data), text, "для игроков",
                               key == "город", "https://example.com/i.png" if key == "город" else "")
        for target, color in (("таверна", "red"), ("лес", "green"), (None, "blue")):
            await conn.execute("""INSERT INTO map_object_polygon (id, name, source_location_id, target_location_id,
                                  is_shown, is_filled, color, polygon_list, internal_id)
                                  VALUES ($1, $2, $3, $4, true, false, $5, '[[0, 0], [1, 1]]', 7)""",
                               uuid.uuid4(), f"Путь {color}", loc["город"], loc[target] if target else None, color)

        for what, path in {
            "виды": "/location_library/kinds", "всё": f"/location_library?q={mark}", "пробелы": f"/location_library?q=%20{mark}%20",
            "шаблоны": f"/location_library?q={mark}&templates_only=true", "виды и теги": f"/location_library?q={mark}&kinds=city,room,бог&tags=юг",
            "старый вид": f"/location_library?q={mark}&kinds=village", "сценарий": f"/location_library?scenario_id={source}",
            "чужой сценарий": f"/location_library?scenario_id={alien}", "правила": f"/location_library?q={mark}&rule_id_str=dungeon_world",
            "чужие правила": f"/location_library?q={mark}&rule_id_str=нет", "предел": f"/location_library?q={mark}&limit=2",
            "ноль": f"/location_library?q={mark}&limit=0", "кривой предел": "/location_library?limit=x",
            "кривой сценарий": "/location_library?scenario_id=x", "кривой флаг": "/location_library?templates_only=может",
        }.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        names = {h["name"] for h in await gm.get(f"/location_library?q={mark}")}
        assert f"Чужой {mark}" not in names and f"Город {mark}" in names
        for what, path in {"игрок": "/location_library", "игрок виды": "/location_library/kinds"}.items():
            go, py = await guest.both("GET", path)
            same(go, py, what)

        # Перенос: в сценарий тех же правил, без подлокаций, под свою локацию, в чужие правила.
        async def tree(sc: uuid.UUID) -> list:
            rows = await conn.fetch("""SELECT l.name, p.name AS parent, l.tags::text, l.data::text, l.is_start, l.is_shown,
                                       l.description_for_master, l.icon_url, l.map_width
                                       FROM location l LEFT JOIN location p ON p.id = l.parent_location_id
                                       WHERE l.scenario_id = $1 ORDER BY l.name""", sc)
            polys = await conn.fetch("""SELECT s.name, t.name, m.name, m.color, m.polygon_list::text, m.internal_id, m.is_filled
                                        FROM map_object_polygon m JOIN location s ON s.id = m.source_location_id
                                        LEFT JOIN location t ON t.id = m.target_location_id
                                        WHERE s.scenario_id = $1 ORDER BY m.name""", sc)
            # JSON сравнивается разобранным: Python пишет его с пробелами и \\u-экранами, Go — сжато.
            parsed = lambda row, cols: tuple(json.loads(v) if i in cols and v is not None else v for i, v in enumerate(row))
            return [parsed(r, (2, 3)) for r in rows] + [parsed(p, (4,)) for p in polys]

        for what, rule, body in [
            ("всё дерево", "dungeon_world", {"source_location_id": str(loc["город"])}),
            ("без подлокаций", "dungeon_world", {"source_location_id": str(loc["город"]), "include_children": False}),
            ("другие правила", "другие", {"source_location_id": str(loc["город"])}),
            ("без правил", None, {"source_location_id": str(loc["лес"])}),
        ]:
            targets = [await scenario(gm, f"Куда {mark}", rule) for _ in range(2)]
            go = await gm.http.post(f"/scenarios/{targets[0]}/locations/import", json=body)
            py = await twin.py.post(f"/scenarios/{targets[1]}/locations/import", json=body)
            assert go.status_code == py.status_code == 201, what + go.text + py.text
            assert len(go.json()["created_ids"]) == len(py.json()["created_ids"]), what
            assert go.json()["location_id"] == go.json()["created_ids"][0]
            a, b = await tree(targets[0]), await tree(targets[1])
            assert a == b, f"{what}\n{differ(a, b)}"
        assert len(a) == 1
        # Под свою локацию: в каждой цели — свой родитель.
        targets = [await scenario(gm, f"Под {mark}") for _ in range(2)]
        parents = []
        for t in targets:
            parents.append(uuid.uuid4())
            await conn.execute("INSERT INTO location (id, scenario_id, name, tags, is_shown, is_start) VALUES ($1, $2, 'Мир', '[]', false, false)",
                               parents[-1], t)
        go = await gm.http.post(f"/scenarios/{targets[0]}/locations/import",
                                json={"source_location_id": str(loc["таверна"]), "parent_location_id": str(parents[0])})
        py = await twin.py.post(f"/scenarios/{targets[1]}/locations/import",
                                json={"source_location_id": str(loc["таверна"]), "parent_location_id": str(parents[1])})
        assert go.status_code == py.status_code == 201, go.text + py.text
        a, b = await tree(targets[0]), await tree(targets[1])
        assert a == b, differ(a, b)

        for what, (person, sc, body) in {
            "чужой родитель": (twin, targets[0], {"source_location_id": str(loc["лес"]), "parent_location_id": str(parents[1])}),
            "нет родителя": (twin, targets[0], {"source_location_id": str(loc["лес"]), "parent_location_id": str(uuid.uuid4())}),
            "нет локации": (twin, targets[0], {"source_location_id": str(uuid.uuid4())}),
            "из чужого сценария": (twin, targets[0], {"source_location_id": str(loc["чужой"])}),
            "без источника": (twin, targets[0], {}),
            "кривой флаг": (twin, targets[0], {"source_location_id": str(loc["лес"]), "include_children": "может"}),
            "в чужой сценарий": (stranger, targets[0], {"source_location_id": str(loc["чужой"])}),
            "нет сценария": (twin, uuid.uuid4(), {"source_location_id": str(loc["лес"])}),
        }.items():
            go, py = await person.both("POST", f"/scenarios/{sc}/locations/import", json=body)
            same(go, py, what)
        assert (await tree(targets[0])) == (await tree(targets[1]))
    finally:
        await conn.close()
        await twin.close()
        await stranger.close()
        await guest.close()
        await gm.close()
        await other.close()
        await player.close()


async def test_audio_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, guest = Twin(gm), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    mark = uuid.uuid4().hex[:6]
    import re

    def track(body: Any) -> Any:
        """Свой id и адрес файла у каждой стороны; адрес сверяем по виду."""
        if isinstance(body, (list, tuple)):
            return type(body)(track(b) for b in body)
        if isinstance(body, dict):
            # Заготовки трека (presets) есть только у Go: музыку переделали, их проверяет test_music.py.
            out = {k: track(v) for k, v in body.items() if k not in ("id", "audio_track_id", "presets")}
            if isinstance(out.get("url"), str):
                out["url"] = re.sub(r"/audio/[0-9a-f-]{36}_\d+", "/audio/ID_TS", out["url"])
            return out
        return body

    try:
        made: dict[str, tuple[str, str]] = {}
        for what, files, query in [
            ("песня", {"file": ("bard.mp3", b"ID3 fake", "audio/mpeg")}, f"?name=Бард {mark}&description=лютня"),
            ("по имени файла", {"file": (f"rain-{mark}.OGG", b"OggS", "application/octet-stream")}, ""),
        ]:
            go = await gm.http.post(f"/audio{query}", files=files)
            py = await twin.py.post(f"/audio{query}", files=files)
            assert go.status_code == py.status_code == 201, go.text + py.text
            a, b = track(go.json()), track(py.json())
            assert a == b, f"{what}\n{differ(a, b)}"
            made[what] = go.json()["id"], py.json()["id"]
        for what, kwargs in {"не музыка": {"files": {"file": ("a.png", b"PNG", "image/png")}},
                             "без файла": {"data": {"x": "1"}}}.items():
            go, py = await twin.both("POST", "/audio", **kwargs)
            same(go, py, what)

        song = made["песня"]
        for what, body in {"имя": {"name": f"Бард {mark} 2"}, "теги": {"tags": ["таверна", mark]},
                           "null": {"name": None, "description": None, "tags": None}, "теги не список": {"tags": "x"}}.items():
            go = await gm.http.patch(f"/audio/{song[0]}", json=body)
            py = await twin.py.patch(f"/audio/{song[1]}", json=body)
            assert track(shape(go)) == track(shape(py)), what
        for what, path in {"поиск": f"/audio?search={mark}", "тег": f"/audio?tag={mark}", "кусок": f"/audio?search={mark}&limit=1&offset=1",
                           "минус": "/audio?limit=-1", "кривой": "/audio?offset=x", "трек": f"/audio/{song[0]}",
                           "нет трека": f"/audio/{uuid.uuid4()}", "кривой id": "/audio/xyz"}.items():
            go, py = await guest.both("GET", path)
            a, b = shape(go), shape(py)
            if go.status_code == 200:
                # Заготовки трека (presets) есть только у Go, их проверяет test_music.py.
                tracks = a[1] if isinstance(a[1], list) else [a[1]]
                assert all(t.pop("presets") == [] for t in tracks), what
            assert a == b, f"{what}:\n{differ(a, b)}"
        assert len((await gm.get(f"/audio?search={mark}"))) == 4

        # Музыка заготовки сцены: по заготовке на сторону.
        sid = uuid.UUID((await gm.post("/scenarios", {"name": "Музыка", "rule_id_str": "dungeon_world", "data": {}}))["id"])
        exposures = [uuid.uuid4(), uuid.uuid4()]
        place = uuid.uuid4()
        await conn.execute("INSERT INTO location (id, scenario_id, name, tags, is_shown, is_start) VALUES ($1, $2, 'Зал', '[]', false, false)",
                           place, sid)
        for e in exposures:
            await conn.execute("""INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, location_id)
                                  VALUES ($1, $2, 'Сцена', 0, '[]', $3)""", e, sid, place)
        rain = made["по имени файла"]

        async def links(exposure: uuid.UUID) -> list:
            rows = await conn.fetch("""SELECT t.name, a.volume, a.loop, a.fade_in, a.fade_out, a.order_num
                                       FROM scene_exposure_audio a JOIN audio_track t ON t.id = a.audio_track_id
                                       WHERE a.scene_exposure_id = $1 ORDER BY a.order_num, t.name""", exposure)
            return [tuple(r) for r in rows]

        # Python пишет связь, но отвечает 500: ответ лениво читает трек в async-сессии (MissingGreenlet).
        # Поэтому успешные случаи сверяются по базе, а ответ Go — по смыслу.
        for what, body in [("песня", lambda i: {"audio_track_id": song[i], "volume": 1, "loop": False, "order_num": "2"}),
                           ("дождь", lambda i: {"audio_track_id": rain[i]}),
                           ("ещё раз", lambda i: {"audio_track_id": rain[i], "fade_in": 0.5, "order_num": 1})]:
            go = await gm.http.post(f"/audio/exposure/{exposures[0]}", json=body(0))
            py = await twin.py.post(f"/audio/exposure/{exposures[1]}", json=body(1))
            assert go.status_code == 201 and py.status_code == 500, what + go.text
            assert go.json()["audio_track_id"] == body(0)["audio_track_id"] == go.json()["audio_track"]["id"]
            assert await links(exposures[0]) == await links(exposures[1]), what
        assert go.json()["fade_in"] == 0.5 and go.json()["volume"] == 0.5 and go.json()["order_num"] == 1
        for what, body in [("нет трека", lambda i: {"audio_track_id": str(uuid.uuid4())}),
                           ("без трека", lambda i: {"volume": 1}),
                           ("кривая громкость", lambda i: {"audio_track_id": song[i], "volume": "x"})]:
            go = await gm.http.post(f"/audio/exposure/{exposures[0]}", json=body(0))
            py = await twin.py.post(f"/audio/exposure/{exposures[1]}", json=body(1))
            same(go, py, what)
        go = await gm.http.get(f"/audio/exposure/{exposures[0]}")
        assert [(l["audio_track"]["name"], l["order_num"]) for l in go.json()] == [(f"rain-{mark}.OGG", 1), (f"Бард {mark} 2", 2)]
        go = await gm.http.patch(f"/audio/exposure/{exposures[0]}/{song[0]}",
                                 json={"audio_track_id": song[0], "volume": 0.25, "fade_out": 3})
        py = await twin.py.patch(f"/audio/exposure/{exposures[1]}/{song[1]}",
                                 json={"audio_track_id": song[1], "volume": 0.25, "fade_out": 3})
        assert go.status_code == 200 and py.status_code == 500 and go.json()["fade_out"] == 3
        assert await links(exposures[0]) == await links(exposures[1])
        go = await gm.http.patch(f"/audio/exposure/{exposures[0]}/{song[0]}", json={"loop": "может"})
        py = await twin.py.patch(f"/audio/exposure/{exposures[1]}/{song[1]}", json={"loop": "может"})
        same(go, py, "кривая правка")
        for what, (method, path) in {"правка без связи": ("PATCH", f"/audio/exposure/{exposures[0]}/{uuid.uuid4()}"),
                                     "снять без связи": ("DELETE", f"/audio/exposure/{exposures[0]}/{uuid.uuid4()}")}.items():
            go, py = await twin.both(method, path, **({"json": {"audio_track_id": song[0]}} if method == "PATCH" else {}))
            same(go, py, what)
        go = await gm.http.delete(f"/audio/exposure/{exposures[0]}/{rain[0]}")
        py = await twin.py.delete(f"/audio/exposure/{exposures[1]}/{rain[1]}")
        assert go.status_code == py.status_code == 204

        # Удаление трека снимает его и с заготовок.
        for i, person in ((0, gm.http), (1, twin.py)):
            done = await person.delete(f"/audio/{song[i]}")
            assert done.status_code == 204, done.text
        go, py = await twin.both("GET", f"/audio/exposure/{exposures[0]}")
        assert go.json() == py.json() == []
        assert await links(exposures[1]) == []
        go, py = await twin.both("DELETE", f"/audio/{song[0]}")
        same(go, py, "удалённый")
    finally:
        await conn.close()
        await twin.close()
        await guest.close()
        await gm.close()
        await player.close()


async def test_rule_editor_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger = Twin(gm), Twin(other)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await server.rules.recover()
        sid = (await gm.post("/scenarios", {"name": "Редактор", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        gs = (await gm.post("/scenarios", {"name": "Сыщики", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        await conn.execute("UPDATE scenario SET rule_id_str = 'gumshoe' WHERE id = $1", uuid.UUID(gs))
        bare = (await gm.post("/scenarios", {"name": "Без правил", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        await conn.execute("UPDATE scenario SET rule_id_str = NULL WHERE id = $1", uuid.UUID(bare))
        pack, old, lost = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        await conn.execute("""INSERT INTO entity_pack (id, rule_id_str, name) VALUES ($1, 'dungeon_world', 'Звери'),
                              ($2, 'старые', 'Старый'), ($3, 'старые', 'Ничей')""", pack, old, lost)
        await conn.execute("""INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num)
                              VALUES ($1, $2, $3, true, 0)""", uuid.uuid4(), uuid.UUID(gs), old)
        names = (await gm.post("/name_packs", {"name": "Эльфы"}))["id"]
        await gm.post(f"/name_packs/{names}/entries/bulk", {"lines": "Арвен\nЛеголас", "tags": ["эльф"]})
        await gm.http.post(f"/scenarios/{sid}/name_packs/{names}")

        go, py = await twin.both("GET", "/rulesystems")
        same(go, py, "системы")
        paths = {}
        for entity in ("character", "npc", "item", "location"):
            paths |= {f"схема {entity}": ("GET", f"/scenarios/{sid}/{entity}/schema", None),
                      f"лист {entity}": ("POST", f"/scenarios/{sid}/{entity}/init", {}),
                      f"варианты {entity}": ("POST", f"/scenarios/{sid}/{entity}/options",
                                             {"data": {"playbook_id": "fighter", "level": "2"}, "scene_id": "s1", "x": None})}
        paths |= {
            "схема сыщика": ("GET", f"/scenarios/{gs}/character/schema", None),
            "config": ("POST", f"/scenarios/{sid}/npc/config", None),
            "без правил": ("POST", f"/scenarios/{bare}/npc/init", {}),
            "без тела": ("POST", f"/scenarios/{sid}/character/options", None),
            "не словарь": ("POST", f"/scenarios/{sid}/character/options", [1]),
            "нет сценария": ("GET", f"/scenarios/{uuid.uuid4()}/npc/schema", None),
            "набор схема": ("GET", f"/template_sets/{pack}/npc/schema", None),
            "набор варианты": ("POST", f"/template_sets/{pack}/character/options", {"level": 3, "extra": {"k": 1}}),
            "набор config": ("POST", f"/template_sets/{pack}/item/config", {}),
            "нет набора": ("GET", f"/template_sets/{uuid.uuid4()}/npc/schema", None),
            "нет набора init": ("POST", f"/template_sets/{uuid.uuid4()}/npc/init", {}),
            "старые правила init": ("POST", f"/template_sets/{lost}/npc/init", {}),
            "ничей набор": ("GET", f"/template_sets/{lost}/npc/schema", None),
            "правила схема": ("GET", "/rules/gumshoe/schema/npc", None),
            "правила варианты": ("POST", "/rules/dungeon_world/options/character", {"playbook_id": "thief"}),
            "правила лист": ("POST", "/rules/dungeon_world/init/item", None),
            "правила config": ("GET", "/rules/dungeon_world/editor-config/npc", None),
            "нет правил": ("GET", "/rules/нет/schema/npc", None),
        }
        for what, (method, path, body) in paths.items():
            go, py = await twin.both(method, path, **({"json": body} if body is not None else {}))
            same(go, py, what)
            if "schema" in path and go.status_code == 200:
                assert go.headers["etag"] == py.headers["etag"], what
                assert go.headers["cache-control"] == py.headers["cache-control"]
        schema = await gm.http.get(f"/scenarios/{sid}/npc/schema")
        assert [e["name"] for e in schema.json()["nameGenerators"]["entries"] if e.get("source") == "pack"] == ["Арвен", "Леголас"]
        again = await gm.http.get(f"/scenarios/{sid}/npc/schema", headers={"If-None-Match": schema.headers["etag"]})
        assert again.status_code == 304 and again.headers["etag"] == schema.headers["etag"]

        # Старые правила набора чинятся по сценарию, где он подключён.
        go = await gm.http.get(f"/template_sets/{old}/npc/schema")
        assert go.status_code == 200, go.text
        assert await conn.fetchval("SELECT rule_id_str FROM entity_pack WHERE id = $1", old) == "gumshoe"
        py = await twin.py.get(f"/template_sets/{old}/npc/schema")
        assert go.json() == py.json()

        for what, path in {"чужой схема": f"/scenarios/{sid}/npc/schema", "чужой лист": f"/scenarios/{sid}/npc/init"}.items():
            method = "GET" if path.endswith("schema") else "POST"
            go, py = await stranger.both(method, path)
            same(go, py, what)
        anon = httpx.AsyncClient(base_url=gm.http.base_url, timeout=30)
        try:
            for path in (f"/template_sets/{pack}/npc/schema", "/rules/gumshoe/schema/npc"):
                assert (await anon.get(path)).status_code == 401
            assert (await anon.get("/rulesystems")).status_code == 200
        finally:
            await anon.aclose()
    finally:
        await conn.close()
        await twin.close()
        await stranger.close()
        await gm.close()
        await other.close()


async def test_images_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        png = ("map.png", b"\x89PNG fake", "image/png")
        for folder in ("general", "maps"):
            go = await gm.http.post(f"/images/{folder}", files={"file": png})
            py = await twin.py.post(f"/images/{folder}", files={"file": png})
            assert go.status_code == py.status_code == 200, go.text + py.text
            for url in (go.json(), py.json()):
                assert f"/media/{folder}/" in url and url.endswith(".png"), url
        for what, kwargs in {"не картинка": {"files": {"file": ("a.mp3", b"ID3", "audio/mpeg")}},
                             "без файла": {"data": {"x": "1"}}}.items():
            go, py = await twin.both("POST", "/images/general", **kwargs)
            same(go, py, what)
        for field in ("icon", "image", "map", "general", "maps", "что-то"):
            go, py = await twin.both("GET", f"/images/{field}")
            same(go, py, f"галерея {field}")
        assert len((await gm.get("/images/map"))) >= 2
    finally:
        await twin.close()
        await gm.close()


async def test_todo_screenshot_answers_like_python(server):
    import base64
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger = Twin(gm), Twin(other)
    try:
        sid = (await gm.post("/scenarios", {"name": "Дела", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        todos = [(await gm.post(f"/scenarios/{sid}/todos", {"element_type": "scene", "text": "Поправить"}))["id"] for i in range(2)]
        pixel = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
        gif = b"GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"
        for what, files in {"png": {"file": ("shot.txt", pixel, "text/plain")}, "gif": {"file": ("a.png", gif, "image/png")}}.items():
            go = await gm.http.post(f"/scenarios/{sid}/todos/{todos[0]}/screenshot", files=files)
            py = await twin.py.post(f"/scenarios/{sid}/todos/{todos[1]}/screenshot", files=files)
            assert go.status_code == py.status_code == 200, what + go.text + py.text
            a, b = go.json(), py.json()
            for body in (a, b):
                assert body["screenshot_url"].endswith("." + what) and "/todo/screenshot/" in body["screenshot_url"]
            strip = lambda d: {k: v for k, v in d.items() if k not in ("id", "screenshot_url", "text", "created_at", "updated_at", "card_version")}
            assert strip(a) == strip(b), differ(strip(a), strip(b))
        for what, (person, path, kwargs) in {
            "не картинка": (twin, f"/scenarios/{sid}/todos/{todos[0]}/screenshot", {"files": {"file": ("x.png", b"\x89PNG fake", "image/png")}}),
            "без файла": (twin, f"/scenarios/{sid}/todos/{todos[0]}/screenshot", {"data": {"a": "1"}}),
            "нет дела": (twin, f"/scenarios/{sid}/todos/{uuid.uuid4()}/screenshot", {"files": {"file": ("x.png", pixel, "image/png")}}),
            "чужой": (stranger, f"/scenarios/{sid}/todos/{todos[0]}/screenshot", {"files": {"file": ("x.png", pixel, "image/png")}}),
        }.items():
            go, py = await person.both("POST", path, **kwargs)
            same(go, py, what)
    finally:
        await twin.close()
        await stranger.close()
        await gm.close()
        await other.close()


async def test_scenario_template_lists_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, guest = Twin(gm), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        sid = uuid.UUID((await gm.post("/scenarios", {"name": "Шаблоны", "rule_id_str": "dungeon_world", "data": {}}))["id"])
        packs = [uuid.uuid4(), uuid.uuid4(), uuid.uuid4()]
        await conn.execute("""INSERT INTO entity_pack (id, rule_id_str, name) VALUES ($1, 'dungeon_world', 'Первый'),
                              ($2, 'dungeon_world', 'Второй'), ($3, 'dungeon_world', 'Выключенный')""", *packs)
        for i, pack in enumerate(packs):
            await conn.execute("""INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num)
                                  VALUES ($1, $2, $3, $4, $5)""", uuid.uuid4(), sid, pack, i < 2, i)
        ids = {k: uuid.uuid4() for k in ("волк", "медведь", "прямой", "выкл", "не шаблон", "меч", "герой", "занятый")}
        for key, tags, data in [("волк", ["template", "зверь"], {"hp": 5, "w": 1.5}), ("медведь", ["template"], None),
                                ("прямой", ["template"], {}), ("выкл", ["template"], {}), ("не шаблон", [], {})]:
            await conn.execute("""INSERT INTO npc (id, name, tags, data, description_for_master, icon_url)
                                  VALUES ($1, $2, $3, $4, 'тайна', NULL)""", ids[key], key.capitalize(), json.dumps(tags),
                               None if data is None else json.dumps(data))
        await conn.execute("""INSERT INTO game_item (id, name, tags, data, quest_html_mark) VALUES ($1, 'Меч', '["template"]', '{"w": 2}', '<b>!</b>')""", ids["меч"])
        await conn.execute("""INSERT INTO player_character (id, name, tags, data, story) VALUES ($1, 'Герой', '["template"]', '{}', 'жил'),
                              ($2, 'Занятый', '["template"]', '{}', NULL)""", ids["герой"], ids["занятый"])
        await conn.execute("INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'native')", ids["занятый"], sid)
        for pack, kind, key in [(packs[0], "npc", "волк"), (packs[1], "npc", "волк"), (packs[1], "npc", "медведь"),
                                (packs[2], "npc", "выкл"), (packs[0], "game_item", "меч"), (packs[1], "player_character", "герой"),
                                (packs[0], "player_character", "занятый"), (packs[0], "npc", "не шаблон")]:
            await conn.execute("INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id) VALUES ($1, $2, $3, $4)",
                               uuid.uuid4(), pack, kind, ids[key])
        await conn.execute("""INSERT INTO scenario_template_entity_link (id, scenario_id, entity_kind, entity_id, enabled, order_num)
                              VALUES ($1, $2, 'npc', $3, true, 0), ($4, $2, 'npc', $5, true, 1)""",
                           uuid.uuid4(), sid, ids["прямой"], uuid.uuid4(), ids["волк"])
        place, exposure = uuid.uuid4(), uuid.uuid4()
        await conn.execute("INSERT INTO location (id, scenario_id, name, tags, is_shown, is_start) VALUES ($1, $2, 'Лес', '[]', false, false)", place, sid)
        await conn.execute("INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, location_id) VALUES ($1, $2, 'Засада', 0, '[]', $3)",
                           exposure, sid, place)
        await conn.execute("INSERT INTO scene_exposure_template_npc (id, scene_exposure_id, template_npc_id, qty) VALUES ($1, $2, $3, 2)",
                           uuid.uuid4(), exposure, ids["волк"])

        base = f"/scenarios/{sid}"
        for what, path in {"НПС": "/template_npcs", "предметы": "/template_items", "персонажи": "/template_characters",
                           "кусок": "/template_npcs?skip=1&limit=1", "с конца": "/template_npcs?skip=-2", "кривой": "/template_npcs?limit=x",
                           "пустой": "/template_items?skip=5"}.items():
            go, py = await twin.both("GET", base + path)
            same(go, py, what)
        npcs = {n["name"]: n for n in await gm.get(base + "/template_npcs")}
        assert set(npcs) == {"Волк", "Медведь", "Прямой"}
        assert npcs["Волк"]["exposure_names"] == ["Засада"] and npcs["Волк"]["can_unlink"]
        go, py = await guest.both("GET", base + "/template_npcs")
        same(go, py, "игрок")
        go, py = await twin.both("GET", f"/scenarios/{uuid.uuid4()}/template_npcs")
        same(go, py, "нет сценария")
    finally:
        await conn.close()
        await twin.close()
        await guest.close()
        await gm.close()
        await player.close()


async def test_profile_answers_like_python(server):
    mark = uuid.uuid4().hex[:6]
    gm = await stand.Person(server, name(f"мастер {mark}")).sign_up(master=True)
    player = await stand.Person(server, name(f"игрок {mark}")).sign_up()
    boss = await stand.Person(server, name(f"админ {mark}")).sign_up()
    twin, me, chief = Twin(gm), Twin(player), Twin(boss)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        pid, gid = uuid.UUID(player.id), uuid.UUID(gm.id)

        # Пользователи: список и карточка только админу.
        for what, path in {"поиск": f"/users?q={mark}", "со слешем": f"/users/?q=%20{mark}%20", "кусок": f"/users?q={mark}&skip=1&limit=1",
                           "мимо": "/users?q=нет-такого-человека", "кривой": "/users?skip=x", "карточка": f"/users/{player.id}",
                           "нет человека": f"/users/{uuid.uuid4()}", "не id": "/users/abc"}.items():
            go, py = await chief.both("GET", path)
            same(go, py, what)
            go, py = await me.both("GET", path)
            same(go, py, f"не админ: {what}")
        go, py = await me.both("GET", "/users/me")
        same(go, py, "я")

        # Группы: свои видит сам, чужие — только админ.
        group = uuid.uuid4()
        await conn.execute("INSERT INTO master_group (id, name) VALUES ($1, $2)", group, f"Группа {mark}")
        await conn.execute("""INSERT INTO user_master_group (user_id, master_group_id, permission) VALUES ($1, $3, 'read'),
                              ($2, $3, 'write')""", pid, gid, group)
        for who, client in {"сам": me, "чужой": twin, "админ": chief}.items():
            go, py = await client.both("GET", f"/users/{player.id}/groups")
            alike(go, py, f"группы: {who}")
        go, py = await chief.both("GET", f"/users/{uuid.uuid4()}/groups")
        same(go, py, "группы: нет человека")
        go, py = await me.both("GET", "/users/abc/groups")
        same(go, py, "группы: не id")

        # Сыгранные игры: запущенные сценарии, вечера без участия, вечер без сценария, свой сценарий.
        async def scenario(title: str, owner: uuid.UUID) -> uuid.UUID:
            sid = uuid.UUID((await gm.post("/scenarios", {"name": title, "rule_id_str": "dungeon_world", "data": {}}))["id"])
            await conn.execute("UPDATE scenario SET user_id = $2 WHERE id = $1", sid, owner)
            return sid
        first, second, mine, empty = (await scenario("Первый", gid), await scenario("Второй", gid),
                                      await scenario("Свой", pid), await scenario("Пустой", gid))
        hero, rogue = uuid.uuid4(), uuid.uuid4()
        await conn.execute("""INSERT INTO player_character (id, name, short_desc, img_url, icon_url, bound_user_id)
                              VALUES ($1, 'Мира', 'воровка', 'http://x/a.png', '', $3), ($2, 'Аран', NULL, NULL, NULL, $3)""",
                           hero, rogue, pid)
        await conn.execute("""INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'native'),
                              ($1, $3, 'native'), ($4, $3, 'native')""", hero, first, second, rogue)
        for sid, character, color in [(first, hero, "#ff0000"), (mine, None, "#00ff00"), (empty, None, "#0000ff")]:
            await conn.execute("""INSERT INTO launched_scenario_player (id, launched_scenario_id, user_id, character_id, color)
                                  VALUES ($1, $2, $3, $4, $5)""", uuid.uuid4(), sid, pid, character, color)
        evenings = [("Вечер 1", first, gid, "2026-01-01T10:00:00+00", False, {"name": "Мира"}),
                    ("Вечер 2", first, gid, "2026-02-01T10:00:00.123456+00", True, {"name": ""}),
                    ("", second, gid, "2026-01-15T10:00:00+00", False, {"name": "Аран"}),
                    (None, None, gid, None, False, None),
                    ("Сам веду", mine, pid, "2026-03-01T10:00:00+00", False, {"name": "x"}),
                    ("Свой сценарий", mine, gid, "2026-01-20T10:00:00+00", False, {})]
        sessions = []
        for title, launched, master, at, active, snapshot in evenings:
            sess = uuid.uuid4()
            sessions.append(sess)
            await conn.execute("""INSERT INTO game_session (id, name, launched_scenario_id, master_id, created_at, is_active, status)
                                  VALUES ($1, $2, $3, $4, $5::text::timestamptz, $6, 'active')""", sess, title, launched, master, at, active)
            await conn.execute("""INSERT INTO player (id, user_id, game_session_id, character_snapshot)
                                  VALUES ($1, $2, $3, $4::json)""", uuid.uuid4(), pid, sess,
                               None if snapshot is None else json.dumps(snapshot))
        for what, path in {"игры": "/users/me/played-games", "персонажи": "/users/me/characters"}.items():
            go, py = await me.both("GET", path)
            same(go, py, what)
            go, py = await chief.both("GET", path)
            same(go, py, f"пусто: {what}")
        games = (await player.get("/users/me/played-games"))["items"]
        # Вечер, где игрок сам мастер, не в счёт; пустой сценарий — в конце, рядом с вечером без даты.
        assert [g["name"] for g in games] == ["Первый", "Свой", "Второй", "Пустой", "Игра"], games

        # Броски: фильтры, статистика, чужой бросок, картинка seed.
        seed = server.media / "rolls" / f"{mark}.png"
        seed.parent.mkdir(parents=True, exist_ok=True)
        seed.write_bytes(b"\x89PNG\r\n\x1a\nseed")
        rolls = [uuid.uuid4() for _ in range(5)]
        for i, (roll, user, kind, total, ref, meta) in enumerate([
            (rolls[0], pid, "dice.roll", 7, f"/rolls/{mark}.png", '{"a": 1}'),
            (rolls[1], pid, "move", 10, None, "{}"),
            (rolls[2], pid, "move", None, "rolls/нет-файла.png", "{}"),
            (rolls[3], pid, "check", 4, None, "{}"),
            (rolls[4], gid, "dice.roll", 3, None, "{}"),
        ]):
            await conn.execute("""INSERT INTO roll_record (id, session_id, user_id, roll_kind, title, dice, total, seed_image_ref,
                                  meta, created_at) VALUES ($1, $2, $3, $4, 'Бросок', '[3, 4]', $5, $6, $7::json,
                                  '2026-01-01T10:00:00+00'::timestamptz + make_interval(mins => $8))""",
                               roll, sessions[i % 2], user, kind, total, ref, meta, i)
        for what, path in {"все": "/users/me/rolls", "кусок": "/users/me/rolls?skip=1&limit=2", "вид": "/users/me/rolls?roll_kind=move",
                           "сессия": f"/users/me/rolls?session_id={sessions[1]}", "кривая сессия": "/users/me/rolls?session_id=x",
                           "ноль": "/users/me/rolls?limit=0&skip=-3", "много": "/users/me/rolls?limit=999",
                           "бросок": f"/users/me/rolls/{rolls[0]}", "без картинки": f"/users/me/rolls/{rolls[1]}",
                           "чужой": f"/users/me/rolls/{rolls[4]}", "нет броска": f"/users/me/rolls/{uuid.uuid4()}",
                           "не id": "/users/me/rolls/abc", "seed без файла": f"/users/me/rolls/{rolls[2]}/seed",
                           "seed нет": f"/users/me/rolls/{rolls[1]}/seed", "seed чужой": f"/users/me/rolls/{rolls[4]}/seed"}.items():
            go, py = await me.both("GET", path)
            same(go, py, what)
        go, py = await me.both("GET", f"/users/me/rolls/{rolls[0]}/seed")
        assert go.status_code == py.status_code == 200 and go.content == py.content == seed.read_bytes()
        assert go.headers["content-type"] == py.headers["content-type"] == "image/png"
        stats = (await player.get("/users/me/rolls"))["stats"]
        assert stats == {"total_rolls": 4, "by_kind": {"dice.roll": 1, "move": 2, "check": 1},
                         "avg_total": 7.0, "with_seed_image": 2}, stats
    finally:
        await conn.close()
        for t in (twin, me, chief):
            await t.close()
        for p in (gm, player, boss):
            await p.close()


async def test_api_tokens_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    def token(body: Any) -> Any:
        """Свой id, секрет и время у каждой стороны."""
        if isinstance(body, list):
            return [token(b) for b in body]
        if isinstance(body, dict):
            return {k: (v[:4] if k in ("token", "hint") else bool(v) if k in ("created_at", "expires_at") else v)
                    for k, v in body.items() if k != "id"}
        return body

    try:
        sid = (await gm.post("/scenarios", {"name": "Токены", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        alien = (await other.post("/scenarios", {"name": "Чужой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        made = []
        for what, body in {
            "обычный": {"name": " Клод ", "scopes": ["write", "read", "read"]},
            "на сценарий": {"name": "Узкий", "scopes": ["comments"], "scenario_ids": [sid], "days": None},
            "на год": {"name": "Год", "scopes": ["launched", "read"], "days": "365", "scenario_ids": None},
        }.items():
            go, py = await twin.both("POST", "/api-tokens", json=body)
            assert go.status_code == py.status_code == 201, go.text + py.text
            a, b = go.json(), py.json()
            assert token(a) == token(b), f"{what}:\n{differ(token(a), token(b))}"
            assert a["token"].startswith("rpg_") and len(a["token"]) == len(b["token"]) and a["hint"] == a["token"][:10]
            made.append((a["id"], b["id"]))
        for what, body in {
            "без имени": {"scopes": ["read"]}, "пустое имя": {"name": "", "scopes": ["read"]},
            "пробелы": {"name": "   ", "scopes": ["read"]}, "длинное": {"name": "я" * 81, "scopes": ["read"]},
            "не строка": {"name": 5, "scopes": ["read"]}, "без прав": {"name": "x"}, "пусто": {"name": "x", "scopes": []},
            "чужое право": {"name": "x", "scopes": ["read", "admin", 3]}, "не список": {"name": "x", "scopes": "read"},
            "кривой id": {"name": "x", "scopes": ["read"], "scenario_ids": ["нет", sid, 4]},
            "не список id": {"name": "x", "scopes": ["read"], "scenario_ids": sid},
            "ноль дней": {"name": "x", "scopes": ["read"], "days": 0}, "много дней": {"name": "x", "scopes": ["read"], "days": 4000},
            "дробь": {"name": "x", "scopes": ["read"], "days": 1.5},
            "чужой сценарий": {"name": "x", "scopes": ["read"], "scenario_ids": [alien]},
            "нет сценария": {"name": "x", "scopes": ["read"], "scenario_ids": [str(uuid.uuid4())]},
        }.items():
            go, py = await twin.both("POST", "/api-tokens", json=body)
            same(go, py, what)
        go, py = await twin.both("POST", "/api-tokens", json=["x"])
        same(go, py, "не объект")
        go, py = await guest.both("POST", "/api-tokens", json={"name": "x", "scopes": ["read"]})
        same(go, py, "игрок")

        go, py = await twin.both("GET", "/api-tokens")
        assert go.status_code == py.status_code == 200
        assert go.json() == py.json()
        assert len(go.json()) == 6
        go, py = await guest.both("GET", "/api-tokens")
        same(go, py, "игрок: список")

        # Журнал: одна правка по токену каждой стороны.
        mine = uuid.UUID(made[0][0])
        await conn.execute("""INSERT INTO api_change (id, token_id, user_id, scenario_id, entity_kind, entity_id, entity_name,
                              action, before, after, created_at) VALUES ($1, $2, $3, $4, 'npcs', $5, 'Волк', 'update',
                              '{"hp": 1}', NULL, '2026-01-01T10:00:00.5+00')""",
                           uuid.uuid4(), mine, uuid.UUID(gm.id), uuid.UUID(sid), uuid.uuid4())
        for what, path in {"журнал": f"/api-tokens/{mine}/changes", "пустой журнал": f"/api-tokens/{made[1][0]}/changes",
                           "нет токена": f"/api-tokens/{uuid.uuid4()}/changes", "не id": "/api-tokens/abc/changes"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        go, py = await stranger.both("GET", f"/api-tokens/{mine}/changes")
        same(go, py, "чужой журнал")

        # Отзыв: свой, повторный, чужой.
        for what, (client, path) in {"чужой": (stranger, made[0][0]), "нет": (twin, str(uuid.uuid4())), "не id": (twin, "abc")}.items():
            go, py = await client.both("DELETE", f"/api-tokens/{path}")
            same(go, py, f"отзыв: {what}")
        for i, (a, b) in enumerate(made[:2]):
            go = await gm.http.delete(f"/api-tokens/{a}")
            py = await twin.py.delete(f"/api-tokens/{b}")
            same(go, py, f"отзыв {i}")
            go = await gm.http.delete(f"/api-tokens/{a}")
            py = await twin.py.delete(f"/api-tokens/{b}")
            same(go, py, f"повторный отзыв {i}")
        go, py = await twin.both("GET", "/api-tokens")
        assert go.json() == py.json() and len(go.json()) == 2
        go, py = await twin.both("GET", f"/api-tokens/{mine}/changes")
        same(go, py, "журнал отозванного")
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        for p in (gm, other, player):
            await p.close()


class Helper2:
    """Помощник мастера с токеном: через Go и мимо него, к Python."""

    def __init__(self, server, token: str) -> None:
        auth = {"Authorization": f"Bearer {token}"}
        self.go = httpx.AsyncClient(base_url=server.http + "/v1", headers=auth, timeout=30)
        self.py = httpx.AsyncClient(base_url=f"http://127.0.0.1:{server.python_port}/v1", headers=auth, timeout=30)

    async def both(self, method: str, path: str, **kwargs: Any) -> tuple[httpx.Response, httpx.Response]:
        return await self.go.request(method, path, **kwargs), await self.py.request(method, path, **kwargs)

    async def close(self) -> None:
        await self.go.aclose()
        await self.py.aclose()


class Labels:
    """id и версии у двойников свои: в ответах они заменяются метками."""

    def __init__(self) -> None:
        self.names: dict[str, str] = {}

    def pair(self, a: str, b: str, label: str) -> None:
        self.names[a], self.names[b] = label, label

    def __call__(self, value: Any) -> Any:
        if isinstance(value, dict):
            out = {}
            for k, v in value.items():
                if k in ("version", "created_at", "done_at") and v is not None:
                    out[k] = "…"
                elif k.endswith("_url") and isinstance(v, str):
                    out[k] = re.sub(r"[0-9a-f-]{36}_\d+", "…", v)
                elif k in ("npc_ids", "item_ids") and isinstance(v, list):
                    out[k] = sorted(self(v), key=str)  # у двойников id свои, порядок по ним тоже
                else:
                    out[k] = self(v)
            return out
        if isinstance(value, list):
            return [self(v) for v in value]
        if isinstance(value, str):
            for k, v in self.names.items():
                value = value.replace(k, v)
            return re.sub(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}", "?", value)
        return value


def labelled(done: httpx.Response, labels: Labels) -> tuple[int, Any]:
    status, body = shape(done)
    return status, labels(body)


async def test_master_api_answers_like_python(server):
    """API мастера по токену (/v1): чтение одного сценария — точь-в-точь, запись — на двух двойниках."""
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    labels = Labels()
    helpers: list[Helper2] = []

    async def helper(**body: Any) -> Helper2:
        issued = await gm.post("/api-tokens", {"name": "Клод", **body})
        helpers.append(Helper2(server, issued["token"]))
        helpers[-1].id = issued["id"]  # type: ignore[attr-defined]
        return helpers[-1]

    def alike(go: httpx.Response, py: httpx.Response, what: str) -> None:
        a, b = labelled(go, labels), labelled(py, labels)
        assert a == b, f"{what}:\n{differ(a, b)}"

    try:
        twin_name = name("Двойник")
        sides = [(await gm.post("/scenarios", {"name": twin_name, "rule_id_str": "dungeon_world", "data": {}}))["id"]
                 for _ in range(2)]
        labels.pair(*sides, "S")
        other = (await gm.post("/scenarios", {"name": name("Другой"), "rule_id_str": "dungeon_world", "data": {}}))["id"]
        ai = await helper(scopes=["read", "write", "comments"])
        reader = await helper(scopes=["read"], scenario_ids=[sides[0], sides[1]])

        # Вход: без токена, чужой токен, не тот вид, куки мастера.
        for what, headers in {"без токена": {"Authorization": ""}, "не bearer": {"Authorization": "Basic rpg_x"},
                              "без rpg_": {"Authorization": "Bearer abc"}, "нет такого": {"Authorization": "Bearer rpg_" + "нет".encode().hex()}}.items():
            go = await ai.go.get("/me", headers=headers)
            py = await ai.py.get("/me", headers=headers)
            same(go, py, what)
            assert go.headers.get("www-authenticate") == py.headers.get("www-authenticate") == "Bearer", what
        go, py = await ai.both("GET", "/me")
        same(go, py, "кто я")
        go, py = await reader.both("GET", "/me")
        same(go, py, "кто я: узкий")

        # Двойники наполняются через API: Go пишет в первый, Python — во второй. @метка@ — id у своей стороны.
        made: dict[str, tuple[str, str]] = {}

        def fill(value: Any, side: int) -> Any:
            if isinstance(value, str):
                for label, ids in made.items():
                    value = value.replace("@" + label + "@", ids[side])
                return value.replace("@S@", sides[side])
            if isinstance(value, dict):
                return {k: fill(v, side) for k, v in value.items()}
            if isinstance(value, list):
                return [fill(v, side) for v in value]
            return value

        async def each(method: str, path: str, client: Helper2 | None = None, what: str = "",
                       **kwargs: Any) -> tuple[httpx.Response, httpx.Response]:
            client = client or ai
            go = await client.go.request(method, fill(path, 0), **{k: fill(v, 0) for k, v in kwargs.items()})
            py = await client.py.request(method, fill(path, 1), **{k: fill(v, 1) for k, v in kwargs.items()})
            alike(go, py, what or f"{method} {path} {kwargs}")
            return go, py

        async def create(kind: str, label: str, body: dict) -> None:
            go = await ai.go.post(fill(f"/scenarios/@S@/{kind}", 0), json=fill(body, 0))
            py = await ai.py.post(fill(f"/scenarios/@S@/{kind}", 1), json=fill(body, 1))
            assert go.status_code == py.status_code == 201, f"{label}: {go.text[:400]} / {py.text[:400]}"
            labels.pair(go.json()["id"], py.json()["id"], label)
            made[label] = (go.json()["id"], py.json()["id"])
            alike(go, py, f"создать {label}")

        orc = {"hp": 8, "max_hp": 8, "instinct": "Грабить"}
        await create("locations", "лес", {"name": "Лес", "description_for_players": "Тёмный\n\nи густой", "tags": ["т"]})
        await create("locations", "поляна", {"name": " Поляна ", "parent_location_id": "@лес@", "is_start": "yes",
                                             "data": {"map_grid": {"size": 5}}})
        await create("locations", "пещера", {"name": "Пещера", "parent_location_id": "@поляна@"})
        await create("npcs", "орк", {"name": "Орк", "data": orc, "tags": ["враг", "враг"]})
        await create("npcs", "гоблин", {"name": "Гоблин", "data": {**orc, "hp": 3},
                                        "description_for_master": "<p onclick='x()'>Хитрый <b>и <i>злой</p>"})
        await create("characters", "бран", {"name": "Бран", "data": world.HERO, "short_desc": "Воин", "story": "Жил-был"})
        await create("items", "меч", {"name": "Меч", "owner": {"kind": "characters", "id": "@бран@"}})
        await create("items", "факел", {"name": "Факел", "tags": []})
        await create("notes", "письмо", {"name": "Письмо", "text": "Иди <strong>в лес</strong><script>x()</script>",
                                         "sort_order": "2"})
        await create("notes", "ответ", {"name": "Ответ", "parent_note_id": "@письмо@", "text": None})
        await create("expositions", "засада", {"name": "Засада", "location_id": "@лес@", "order_num": 1.0,
                                               "npc_ids": ["@орк@", "@гоблин@", "@орк@"], "item_ids": ["@факел@"]})
        await create("expositions", "встреча", {"name": "Встреча", "location_id": "@поляна@",
                                                "npc_ids": ["@гоблин@", "@орк@"], "item_ids": ["@меч@", "@факел@"]})

        # Чтение.
        go, py = await ai.both("GET", "/scenarios")
        a, b = (sorted(x.json(), key=lambda s: s["id"]) for x in (go, py))
        assert go.status_code == py.status_code == 200 and a == b and {s["id"] for s in a} >= {*sides, other}, differ(a, b)
        go, py = await reader.both("GET", "/scenarios")
        same(go, py, "узкий: сценарии")
        for path in ("/scenarios/@S@", "/scenarios/" + str(uuid.uuid4()), "/scenarios/abc"):
            await each("GET", path)
        for kind in ("locations", "npcs", "items", "characters", "notes", "expositions", "dragons", "comments", "schema"):
            await each("GET", f"/scenarios/@S@/{kind}")
            await each("GET", f"/scenarios/@S@/{kind}", params={"full": "true"})
            await each("GET", f"/scenarios/@S@/schema/{kind}")
        for params in ({"q": "о"}, {"q": " ЛЕ "}, {"q": "%"}, {"q": "_"}, {"tag": "враг"}, {"tag": "т", "full": "1"},
                       {"limit": "1", "offset": "1"}, {"limit": "0"}, {"limit": "201"}, {"limit": "x"}, {"offset": "-1"},
                       {"full": "может"}, {"limit": "2.0"}, {"offset": "9"}):
            await each("GET", "/scenarios/@S@/npcs", params=params)
            await each("GET", "/scenarios/@S@/locations", params=params)
        for label in made:
            kind = {"лес": "locations", "поляна": "locations", "пещера": "locations", "орк": "npcs", "гоблин": "npcs",
                    "бран": "characters", "меч": "items", "факел": "items", "письмо": "notes", "ответ": "notes",
                    "засада": "expositions", "встреча": "expositions"}[label]
            await each("GET", f"/scenarios/@S@/{kind}/@{label}@")
            await each("GET", f"/scenarios/@S@/npcs/@{label}@", what=f"{label} не того вида")
        for path in (f"/scenarios/@S@/npcs/{uuid.uuid4()}", "/scenarios/@S@/npcs/abc", "/scenarios/abc/dragons/abc",
                     f"/scenarios/{other}/npcs", f"/scenarios/{other}/npcs/@орк@"):
            await each("GET", path)
        await each("GET", "/scenarios/@S@/npcs", client=reader)

        # Права токена: без права, чужой сценарий, игрок.
        await each("POST", "/scenarios/@S@/npcs", client=reader, json={"name": "x"})
        await each("GET", "/scenarios/@S@/comments", client=reader)
        await each("GET", f"/scenarios/{other}", client=reader)

        # Разбор тела.
        for body in ({}, [], "x", None, {"tags": []}, {"name": "  "}, {"name": None}, {"name": 5}, {"name": "я" * 301},
                     {"name": "Орк", "story": "не для NPC"}, {"name": "Орк", "выдумка": 1, "text": "x"},
                     {"name": "Орк", "data": []}, {"name": "Орк", "data": {"hp": 1}}, {"name": "Орк", "tags": "враг"},
                     {"name": "Орк", "tags": ["a", 1, None]}, {"name": "Орк-2", "data": orc, "tags": None},
                     {"name": "Орк", "owner": None}):
            await each("POST", "/scenarios/@S@/npcs", json=body, what=f"нпс: {body}")
        await each("POST", "/scenarios/@S@/npcs", content=b"{bad json", headers={"Content-Type": "application/json"})
        for body in ({"name": "Щит", "owner": {"kind": "npcs"}}, {"name": "Щит", "owner": {"kind": "кто", "id": "x"}},
                     {"name": "Щит", "owner": "бран"}, {"name": "Щит", "owner": {"kind": "npcs", "id": str(uuid.uuid4())}},
                     {"name": "Щит", "owner": {"kind": "characters", "id": None}}):
            await each("POST", "/scenarios/@S@/items", json=body, what=f"предмет: {body}")
        for body in ({"name": "Сцена"}, {"location_id": "@лес@"}, {"name": "С", "location_id": str(uuid.uuid4())},
                     {"name": "С", "location_id": "@лес@", "npc_ids": ["x", 1]}, {"name": "С", "location_id": "@лес@", "npc_ids": "x"},
                     {"name": "С", "location_id": "@лес@", "item_ids": [str(uuid.uuid4())]},
                     {"name": "С", "location_id": "@лес@", "order_num": 1.5}, {"name": "С", "location_id": None}):
            await each("POST", "/scenarios/@S@/expositions", json=body, what=f"сцена: {body}")
        for body in ({"name": "З", "parent_note_id": str(uuid.uuid4())}, {"name": "З", "sort_order": "x"},
                     {"name": "З", "is_start": True}, {"name": "З", "data": {}}):
            await each("POST", "/scenarios/@S@/notes", json=body, what=f"заметка: {body}")
        await each("POST", "/scenarios/@S@/locations", json={"name": "Л", "is_start": "может"})
        await each("POST", "/scenarios/@S@/dragons", json={"name": "x"})

        # Правка.
        for label, kind, body in (
            ("орк", "npcs", {"description_for_players": "Злой\nи большой", "add_tags": ["враг", "вожак", "вожак"]}),
            ("орк", "npcs", {"remove_tags": ["враг"], "data": {"hp": 6}}),
            ("орк", "npcs", {"data": {"instinct": None}}),
            ("орк", "npcs", {"data": {"hp": None, "новое": 1.5}}),
            ("орк", "npcs", {"name": "Орк"}),
            ("орк", "npcs", {"name": "Вожак", "tags": None}),
            ("орк", "npcs", {"version": "старая", "name": "x"}),
            ("орк", "npcs", {"add_tags": None}),
            ("орк", "npcs", {"version": 5}),
            ("лес", "locations", {"parent_location_id": "@пещера@"}),
            ("лес", "locations", {"parent_location_id": "@лес@"}),
            ("лес", "locations", {"parent_location_id": str(uuid.uuid4())}),
            ("поляна", "locations", {"parent_location_id": None, "is_start": 0, "data": {"note": 1}}),
            ("поляна", "locations", {"data": {"map_grid": None}}),
            ("меч", "items", {"owner": {"kind": "npcs", "id": "@гоблин@"}}),
            ("меч", "items", {"name": "Острый меч"}),
            ("меч", "items", {"owner": None}),
            ("меч", "items", {"owner": {"kind": "npcs", "id": "@меч@"}}),
            ("засада", "expositions", {"npc_ids": ["@гоблин@"], "order_num": "3"}),
            ("засада", "expositions", {"location_id": None}),
            ("засада", "expositions", {"item_ids": [], "location_id": "@поляна@"}),
            ("засада", "expositions", {"npc_ids": [str(uuid.uuid4())]}),
            ("засада", "expositions", {"data": {}}),
            ("бран", "characters", {"data": {"xp": 3}, "story": "Был воином\n\nстал героем"}),
            ("бран", "characters", {"data": {"stats": None}}),
            ("письмо", "notes", {"parent_note_id": "@ответ@"}),
            ("письмо", "notes", {"text": "<ul><li>раз<li>два</ul><a href='//x'>a</a><a href=\" /ok \">b</a>"}),
            ("ответ", "notes", {"sort_order": True, "text": ""}),
        ):
            await each("PATCH", f"/scenarios/@S@/{kind}/@{label}@", json=body, what=f"правка {label}: {body}")
            await each("GET", f"/scenarios/@S@/{kind}/@{label}@", what=f"после правки {label}: {body}")
        await each("PATCH", f"/scenarios/@S@/npcs/{uuid.uuid4()}", json={"name": "x"})
        await each("PATCH", "/scenarios/@S@/npcs/@орк@", json={"name": "x"}, client=reader)
        # Версия своя у каждого двойника: свежая проходит.
        for side, client in ((0, ai.go), (1, ai.py)):
            path = fill("/scenarios/@S@/npcs/@гоблин@", side)
            seen = (await client.get(path)).json()
            done = await client.patch(path, json={"version": seen["version"], "name": "Гоблин-вор"})
            assert done.status_code == 200, done.text

        # Чистка текста.
        for text in ("<p>a</p><p>b", "</i>x<b>y", "<A HREF='HTTP://x' title=t>s</A>", "<a href='javascript:x()'>s</a>",
                     "a &amp; b &lt;c&gt; &nbsp;", "x < y > z", "<br/><hr><p/>", "<!-- c --><p>a</p>",
                     "<iframe><p>x</p></iframe>y", "<style>p{}</style><p>z</p>", "<textarea><b>t</b></textarea>",
                     "<scr<script>ipt>x</script>", "<p>\"кавычки\" и 'апострофы'</p>", "строка\nвторая\n\n\nтретья",
                     "<ol><li>1</li></ol></ol>", "<a href=\"/ok?a=1&b=2\">q</a>", "<code><pre>k</code></pre>"):
            await each("PATCH", "/scenarios/@S@/notes/@ответ@", json={"text": text}, what=f"текст {text!r}")

        # Картинки.
        pixel = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")
        for path, files in (("/scenarios/@S@/npcs/@орк@/images/icon", {"file": ("a.png", pixel, "image/png")}),
                            ("/scenarios/@S@/locations/@лес@/images/map", {"file": ("a.png", pixel, "image/png")}),
                            ("/scenarios/@S@/npcs/@орк@/images/map", {"file": ("a.png", pixel, "image/png")}),
                            ("/scenarios/@S@/expositions/@засада@/images/icon", {"file": ("a.png", pixel, "image/png")}),
                            ("/scenarios/@S@/npcs/@орк@/images/img", {"file": ("a.png", b"<script>", "image/png")}),
                            ("/scenarios/@S@/npcs/@орк@/images/face", {"file": ("a.png", pixel, "image/png")}),
                            (f"/scenarios/@S@/npcs/{uuid.uuid4()}/images/img", {"file": ("a.png", pixel, "image/png")})):
            go = await ai.go.put(fill(path, 0), files=files)
            py = await ai.py.put(fill(path, 1), files=files)
            alike(go, py, f"картинка {path}")
        await each("PUT", "/scenarios/@S@/npcs/@орк@/images/icon", data={"a": "1"})
        await each("GET", "/scenarios/@S@/npcs/@орк@")

        # Комментарии мастера.
        todos: list[tuple[str, str]] = []
        for text, priority in (("Добавь орка", "low"), ("Сделай страшнее", "high"), ("Ещё сцену", "medium")):
            pair = []
            for side in (0, 1):
                pair.append((await gm.post(f"/scenarios/{sides[side]}/todos", {
                    "text": text, "priority": priority, "element_type": "npc", "element_id": made["орк"][side],
                    "element_name": "Орк", "page_url": "/x"}))["id"])
            labels.pair(*pair, f"к{len(todos)}")
            made[f"к{len(todos)}"] = (pair[0], pair[1])
            todos.append((pair[0], pair[1]))
        for side in (0, 1):
            done = await gm.http.post(f"/scenarios/{sides[side]}/todos/{todos[0][side]}/screenshot",
                                      files={"file": ("s.png", pixel, "image/png")})
            assert done.status_code == 200, done.text
        await each("GET", "/scenarios/@S@/comments")
        await each("GET", "/scenarios/@S@/comments", params={"done": "x"})
        for path in ("/scenarios/@S@/comments/@к0@/screenshot", "/scenarios/@S@/comments/@к1@/screenshot",
                     f"/scenarios/@S@/comments/{uuid.uuid4()}/screenshot", "/scenarios/@S@/comments/abc/screenshot"):
            go = await ai.go.get(fill(path, 0))
            py = await ai.py.get(fill(path, 1))
            assert go.status_code == py.status_code, f"{path}: {go.status_code} {py.status_code}"
            if go.status_code == 200:
                assert go.content == py.content == pixel and go.headers["content-type"] == py.headers["content-type"]
            else:
                alike(go, py, path)
        for body in ({}, {"answer": ""}, {"answer": " Кого? "}, {"answer": None}, {"answer": "я" * 4001}):
            await each("POST", "/scenarios/@S@/comments/@к1@/answer", json=body, what=f"ответ {body}")
        for body in ({"links": [{"kind": "npcs", "id": str(uuid.uuid4())}]}, {"links": None}, {"links": [{"kind": "x"}]},
                     {"links": ["x"]}, {"answer": None}, {"links": [{"kind": "notes", "id": "@орк@"}]},
                     {"answer": " Сделал ", "links": [{"kind": "npcs", "id": "@орк@"}, {"kind": "expositions", "id": "@засада@"},
                                                      {"kind": "npcs", "id": "@орк@"}]},
                     {"answer": "  "}):
            await each("POST", "/scenarios/@S@/comments/@к2@/done", json=body, what=f"закрыть {body}")
        await each("POST", f"/scenarios/@S@/comments/{uuid.uuid4()}/done", json={})
        await each("GET", "/scenarios/@S@/comments")
        await each("GET", "/scenarios/@S@/comments", params={"done": "true"})
        await each("GET", "/scenarios/@S@")

        # Один и тот же сценарий через Go и через Python: тела совпадают точь-в-точь, с версиями.
        for kind in ("locations", "npcs", "items", "characters", "notes", "expositions"):
            for side in sides:
                go, py = await ai.both("GET", f"/scenarios/{side}/{kind}", params={"full": "1"})
                same(go, py, f"тот же сценарий: {kind}")
        for side in sides:
            go, py = await ai.both("GET", f"/scenarios/{side}/comments", params={"done": "yes"})
            same(go, py, "тот же сценарий: закрытые комментарии")

        # Свой OpenAPI и его страница: Go отдаёт сохранённые копии, они не должны отстать от FastAPI.
        for path in ("/openapi.json", "/docs"):
            go = await ai.go.get(path)
            py = await ai.py.get(path)
            assert go.status_code == py.status_code == 200, path
            fresh = go.json() == py.json() if path.endswith(".json") else go.text == py.text
            assert fresh, f"{path}: пересохраните go/internal/core/masterapi_openapi.json и masterapi_docs.html"

        # Журнал правок по токену: у двойников одни и те же строки.
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = await conn.fetch("""SELECT scenario_id, entity_kind, entity_id, entity_name, action, before::text AS before,
                                       after::text AS after FROM api_change WHERE token_id = $1 ORDER BY created_at""",
                                    uuid.UUID(ai.id))  # type: ignore[attr-defined]
        finally:
            await conn.close()
        journal: dict[str, list] = {sides[0]: [], sides[1]: []}
        for row in rows:
            journal[str(row["scenario_id"])].append(labels({
                "kind": row["entity_kind"], "id": str(row["entity_id"]), "name": row["entity_name"], "action": row["action"],
                "before": json.loads(row["before"]) if row["before"] else None,
                "after": json.loads(row["after"]) if row["after"] else None}))
        assert journal[sides[0]] and journal[sides[0]] == journal[sides[1]], differ(journal[sides[0]], journal[sides[1]])
    finally:
        for h in helpers:
            await h.close()
        await gm.close()
        await player.close()


def alike(go: httpx.Response, py: httpx.Response, what: str) -> None:
    """same без порядка участников: состав группы Python читает без ORDER BY."""
    (sa, a), (sb, b) = shape(go), shape(py)
    a, b = (sa, unordered(a)), (sb, unordered(b))
    assert a == b, f"{what}:\n{differ(a, b)}"


async def test_access_groups_answer_like_python(server):
    mark = uuid.uuid4().hex[:6]
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    boss = await stand.Person(server, name("админ")).sign_up()
    twin, stranger, guest, chief = Twin(gm), Twin(other), Twin(player), Twin(boss)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    def fresh(body: Any) -> Any:
        """Новая группа: свой id у каждой стороны."""
        if isinstance(body, list):
            return [fresh(b) for b in body]
        if isinstance(body, dict):
            return {k: fresh(v) for k, v in body.items() if k not in ("id", "master_group_id")}
        return body

    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        sid = (await gm.post("/scenarios", {"name": "Общий", "rule_id_str": "dungeon_world", "data": {}}))["id"]

        # Создание: у каждой стороны своя группа, имя занято — 409. Python группу создаёт, но отвечает 500:
        # ленивые users в async (MissingGreenlet). Go отвечает самой группой.
        pair: dict[str, str] = {}
        done = await boss.http.post("/access_groups", json={"name": f"Группа go {mark}"})
        assert done.status_code == 200 and done.json()["name"] == f"Группа go {mark}" and done.json()["users"] == [], done.text
        pair["go"] = done.json()["id"]
        done = await chief.py.post("/access_groups", json={"name": f"Группа py {mark}"})
        assert done.status_code in (200, 500)
        pair["py"] = str(await conn.fetchval("SELECT id FROM master_group WHERE name = $1", f"Группа py {mark}"))
        assert await conn.fetchval("SELECT count(*) FROM master_group WHERE name = $1", f"Группа go {mark}") == 1
        for what, body in {"занято": {"name": f"Группа go {mark}"}, "без имени": {}, "не строка": {"name": 1}}.items():
            go, py = await chief.both("POST", "/access_groups/", json=body)
            alike(go, py, what)
        go, py = await twin.both("POST", "/access_groups", json={"name": "x"})
        alike(go, py, "не админ")
        ours, theirs = pair["go"], pair["py"]

        # Участники: добавить, уровень, ошибки.
        for group in (ours, theirs):
            for who, level in ((gm, None), (other, "read")):
                body = {"user_id": who.id, "group_id": group} | ({"permission": level} if level else {})
                done = await boss.http.post("/access_groups/add_user", json=body)
                assert done.status_code == 200, done.text
        for what, body in {
            "уже есть": {"user_id": gm.id, "group_id": ours},
            "нет человека": {"user_id": str(uuid.uuid4()), "group_id": ours},
            "нет группы": {"user_id": player.id, "group_id": str(uuid.uuid4())},
            "плохой уровень": {"user_id": player.id, "group_id": ours, "permission": "бог"},
            "кривой id": {"user_id": "x", "group_id": None},
            "без полей": {},
        }.items():
            go, py = await chief.both("POST", "/access_groups/add_user", json=body)
            alike(go, py, f"добавить: {what}")
        for what, body in {
            "уровень": {"user_id": other.id, "group_id": ours, "permission": "edit_full"},
            "пустой": {"user_id": other.id, "group_id": ours},
            "не в группе": {"user_id": player.id, "group_id": ours, "permission": "read"},
        }.items():
            go, py = await chief.both("POST", "/access_groups/set_user_permission", json=body)
            alike(go, py, f"уровень: {what}")

        # Чтение групп.
        for what, path in {"группа": f"/access_groups/{ours}", "нет группы": f"/access_groups/{uuid.uuid4()}",
                           "не id": "/access_groups/abc", "уровни": f"/access_groups/{ours}/member_levels",
                           "уровни пусто": f"/access_groups/{uuid.uuid4()}/member_levels"}.items():
            go, py = await chief.both("GET", path)
            alike(go, py, what)
            go, py = await twin.both("GET", path)
            alike(go, py, f"не админ: {what}")
        go, py = await twin.both("GET", "/access_groups")
        assert go.status_code == py.status_code == 200 and unordered(go.json()) == unordered(py.json())
        go, py = await guest.both("GET", "/access_groups/")
        alike(go, py, "игрок: список")

        # Права групп на сценарий.
        base = f"/access_groups/scenarios/{sid}/groups"
        for what, body in {
            "чтение": {"master_group_id": ours, "scenario_id": sid, "permission": "read"},
            "плохое": {"master_group_id": ours, "scenario_id": sid, "permission": "бог"},
            "нет группы": {"master_group_id": str(uuid.uuid4()), "scenario_id": sid, "permission": "read"},
            "без полей": {"permission": 3},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            alike(go, py, what)
        go, py = await stranger.both("POST", base, json={"master_group_id": ours, "scenario_id": sid, "permission": "all"})
        alike(go, py, "чужой сценарий")
        go, py = await twin.both("POST", f"/access_groups/scenarios/{uuid.uuid4()}/groups",
                                 json={"master_group_id": ours, "scenario_id": sid, "permission": "read"})
        alike(go, py, "нет сценария")
        await gm.post(base, {"master_group_id": theirs, "scenario_id": sid, "permission": "edit_partial"})
        for what, (client, path) in {"группы сценария": (twin, base), "чужой": (stranger, base),
                                     "сценарии группы": (chief, f"/access_groups/{ours}/scenarios"),
                                     "сценарии нет группы": (chief, f"/access_groups/{uuid.uuid4()}/scenarios"),
                                     "свой уровень": (stranger, f"/access_groups/scenarios/{sid}/max_perm"),
                                     "уровень владельца": (twin, f"/access_groups/scenarios/{sid}/max_perm"),
                                     "уровень игрока": (guest, f"/access_groups/scenarios/{sid}/max_perm")}.items():
            go, py = await client.both("GET", path)
            alike(go, py, what)
        # none снимает право. Python запись удаляет, но отвечает 500 — та же ленивая загрузка users.
        none = {"master_group_id": theirs, "scenario_id": sid, "permission": "none"}
        go = await gm.http.post(base, json=none)
        assert go.status_code == 200 and go.json()["permission"] == "none" and len(go.json()["master_group"]["users"]) == 2, go.text
        rights = "SELECT count(*) FROM master_group_scenario_access WHERE scenario_id = $1 AND master_group_id = $2"
        assert await conn.fetchval(rights, uuid.UUID(sid), uuid.UUID(theirs)) == 0
        await gm.post(base, {"master_group_id": theirs, "scenario_id": sid, "permission": "read"})
        py = await twin.py.post(base, json=none)
        assert py.status_code in (200, 500)
        assert await conn.fetchval(rights, uuid.UUID(sid), uuid.UUID(theirs)) == 0
        for what, path in {"снять": f"{base}/{ours}", "уже снято": f"{base}/{theirs}", "не id": f"{base}/abc"}.items():
            go = await gm.http.delete(path)
            if what == "снять":
                await gm.post(base, {"master_group_id": ours, "scenario_id": sid, "permission": "read"})
            py = await twin.py.delete(path)
            alike(go, py, what)

        # Удалить участника.
        for what, body in {"есть": {"user_id": other.id, "group_id": ours}, "нет": {"user_id": player.id, "group_id": ours}}.items():
            go = await boss.http.post("/access_groups/remove_user", json=body)
            if what == "есть":
                await boss.http.post("/access_groups/add_user", json=body)
            py = await chief.py.post("/access_groups/remove_user", json=body)
            alike(go, py, f"убрать: {what}")

        # Переименовать.
        # Python имя меняет, но отвечает 500 — та же ленивая загрузка users.
        for title in (f"Новая {mark}", f"Новая {mark}"):
            go = await boss.http.patch(f"/access_groups/{ours}", json={"name": title})
            assert go.status_code == 200 and go.json()["name"] == title and go.json()["users"], go.text
        py = await chief.py.patch(f"/access_groups/{theirs}", json={"name": f"Другая {mark}"})
        assert py.status_code in (200, 500)
        assert await conn.fetchval("SELECT name FROM master_group WHERE id = $1", uuid.UUID(theirs)) == f"Другая {mark}"
        for what, body in {"занято": {"name": f"Другая {mark}"}, "без имени": {}}.items():
            go, py = await chief.both("PATCH", f"/access_groups/{ours}", json=body)
            alike(go, py, f"переименовать: {what}")
        go, py = await chief.both("PATCH", f"/access_groups/{uuid.uuid4()}", json={"name": "x"})
        alike(go, py, "переименовать: нет группы")
    finally:
        await conn.close()
        for t in (twin, stranger, guest, chief):
            await t.close()
        for p in (gm, other, player, boss):
            await p.close()


async def test_campaigns_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    def fresh(body: Any) -> Any:
        """Своя кампания у каждой стороны: без id и времени."""
        if isinstance(body, list):
            return [fresh(b) for b in body]
        if isinstance(body, dict):
            return {k: (bool(v) if k in ("created_at", "updated_at") else fresh(v))
                    for k, v in body.items() if k != "id"}
        return body

    try:
        first = (await gm.post("/scenarios", {"name": "Пролог", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        second = (await gm.post("/scenarios", {"name": "Финал", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        made = []
        for what, body in {
            "пустая": {"name": "Пустая"},
            "два шага": {"name": "Сага", "description": "о море", "rule_id_str": "dungeon_world",
                         "scenarios": [{"scenario_id": second, "order_num": "2", "title_override": "конец"},
                                       {"scenario_id": first, "order_num": 1}]},
            "равные шаги": {"name": "Ровно", "scenarios": [{"scenario_id": second}, {"scenario_id": first}]},
        }.items():
            go, py = await twin.both("POST", "/campaigns", json=body)
            assert go.status_code == py.status_code == 201, go.text + py.text
            a, b = fresh(go.json()), fresh(py.json())
            assert a == b, f"{what}:\n{differ(a, b)}"
            made.append((go.json()["id"], py.json()["id"]))
        for what, body in {
            "без имени": {}, "не строка": {"name": 3}, "шаги не список": {"name": "x", "scenarios": "x"},
            "шаги null": {"name": "x", "scenarios": None}, "шаг без id": {"name": "x", "scenarios": [{"order_num": 1}]},
            "кривой шаг": {"name": "x", "scenarios": [{"scenario_id": "x", "order_num": "много"}, 5]},
        }.items():
            go, py = await twin.both("POST", "/campaigns/", json=body)
            same(go, py, what)
        go, py = await guest.both("POST", "/campaigns", json={"name": "x"})
        same(go, py, "игрок")

        ours, theirs = made[1]
        # Шаги с равным order_num Python отдаёт то в порядке строк, то нет: сравниваем без порядка.
        go, py = await twin.both("GET", "/campaigns")
        assert go.status_code == py.status_code == 200 and [c["id"] for c in go.json()] == [c["id"] for c in py.json()]
        assert unordered(go.json()) == unordered(py.json()), differ(go.json(), py.json())
        assert len(go.json()) == 6
        for what, (client, path) in {"своя": (twin, f"/campaigns/{ours}"), "чужая": (stranger, f"/campaigns/{ours}"),
                                     "нет": (twin, f"/campaigns/{uuid.uuid4()}"), "не id": (twin, "/campaigns/abc"),
                                     "игрок": (guest, f"/campaigns/{ours}")}.items():
            go, py = await client.both("GET", path)
            same(go, py, what)

        # Правка без шагов — одна кампания на обе стороны; с шагами — каждой своя, сверяем базой.
        for what, body in {
            "имя": {"name": "Сага 2", "description": None}, "шаг": {"current_step_index": 1, "is_active": "false"},
            "кривая": {"current_step_index": "x", "is_active": "может"}, "пусто": {},
        }.items():
            go, py = await twin.both("PATCH", f"/campaigns/{ours}", json=body)
            a, b = shape(go), shape(py)
            if a[0] == 200:
                a, b = (a[0], a[1] | {"updated_at": None}), (b[0], b[1] | {"updated_at": None})
            assert a == b, f"{what}:\n{differ(a, b)}"
        await conn.execute("UPDATE campaign SET current_step_index = 1 WHERE id = $1", uuid.UUID(theirs))
        steps = {"scenarios": [{"scenario_id": first, "order_num": 5}, {"scenario_id": second, "order_num": 3}]}
        go = await gm.http.patch(f"/campaigns/{ours}", json=steps)
        py = await twin.py.patch(f"/campaigns/{theirs}", json=steps)
        assert go.status_code == py.status_code == 200, go.text + py.text
        assert [s["scenario_name"] for s in go.json()["scenarios"]] == ["Финал", "Пролог"], go.json()
        assert go.json()["prep_scenario_id"] == first  # шаг 1 из [Финал, Пролог]
        rows = "SELECT scenario_id, order_num FROM campaign_scenario WHERE campaign_id = $1 ORDER BY order_num"
        assert [tuple(r) for r in await conn.fetch(rows, uuid.UUID(ours))] == \
            [tuple(r) for r in await conn.fetch(rows, uuid.UUID(theirs))]
        prep = "SELECT prep_scenario_id FROM campaign WHERE id = $1"
        assert await conn.fetchval(prep, uuid.UUID(ours)) == await conn.fetchval(prep, uuid.UUID(theirs))
        for what, (client, path, body) in {"чужая": (stranger, f"/campaigns/{ours}", {"name": "x"}),
                                           "нет": (twin, f"/campaigns/{uuid.uuid4()}", {"name": "x"})}.items():
            go, py = await client.both("PATCH", path, json=body)
            same(go, py, f"правка: {what}")

        # Профиль кампаний: игра кампании мастером и игра, где он игрок.
        game, played = uuid.uuid4(), uuid.uuid4()
        await conn.execute("""INSERT INTO game_session (id, name, master_id, created_at, is_active, status, campaign_id, campaign_step_index)
                              VALUES ($1, 'Вечер', $2, '2026-01-01T10:00:00+00', false, 'finished_ok', $3, 0),
                                     ($4, 'Чужой вечер', $5, NULL, true, 'active', NULL, NULL)""",
                           game, uuid.UUID(gm.id), uuid.UUID(ours), played, uuid.UUID(other.id))
        await conn.execute("INSERT INTO player (id, user_id, game_session_id) VALUES ($1, $2, $3)",
                           uuid.uuid4(), uuid.UUID(gm.id), played)
        for what, client in {"мастер": twin, "чужой": stranger, "игрок": guest}.items():
            go, py = await client.both("GET", "/campaigns/profile/me")
            same(go, py, f"профиль: {what}")

        # Удаление: игра остаётся без кампании.
        for what, (client, path) in {"чужая": (stranger, ours), "нет": (twin, str(uuid.uuid4())), "не id": (twin, "abc")}.items():
            go, py = await client.both("DELETE", f"/campaigns/{path}")
            same(go, py, f"удалить: {what}")
        go = await gm.http.delete(f"/campaigns/{ours}")
        py = await twin.py.delete(f"/campaigns/{theirs}")
        same(go, py, "удалить")
        assert await conn.fetchval("SELECT campaign_id FROM game_session WHERE id = $1", game) is None
        assert await conn.fetchval("SELECT count(*) FROM campaign_scenario WHERE campaign_id = ANY($1::uuid[])",
                                   [uuid.UUID(ours), uuid.UUID(theirs)]) == 0
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        for p in (gm, other, player):
            await p.close()


def twin_mask(body: Any) -> Any:
    """Двойники: у каждой стороны свои id и время — сравниваем, есть ли они."""
    if isinstance(body, list):
        return [twin_mask(b) for b in body]
    if isinstance(body, tuple):
        return tuple(twin_mask(b) for b in body)
    if isinstance(body, dict):
        return {k: (v is not None if k in ("id", "application_id", "player_character_id", "item_id", "item_request_id") or k.endswith("_at") else twin_mask(v))
                for k, v in body.items()}
    return body


async def test_applications_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    other = await stand.Person(server, name("другой")).sign_up()
    me, them = Twin(player), Twin(other)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    async def both_apps(method: str, ours: str, theirs: str, tail: str = "", **kwargs: Any) -> tuple[httpx.Response, httpx.Response]:
        go = await player.http.request(method, f"/applications/{ours}{tail}", **kwargs)
        py = await me.py.request(method, f"/applications/{theirs}{tail}", **kwargs)
        return go, py

    def alike_twins(go: httpx.Response, py: httpx.Response, what: str) -> None:
        a, b = twin_mask(shape(go)), twin_mask(shape(py))
        assert a == b, f"{what}:\n{differ(a, b)}"

    try:
        body = {"rule_id_str": "dungeon_world", "name": "Лучник", "short_desc": "меткий", "story": "<p>из леса</p>",
                "tags": ["эльф"], "data": {"hp": 7}, "player_comment": "хочу в отряд", "items_wish": "лук",
                "reviewer_id": gm.id}
        main = await player.post("/applications", body)
        plain = await player.post("/applications", {"rule_id_str": "dungeon_world", "name": "Без проверяющего", "data": {}})
        await other.post("/applications", {"rule_id_str": "dungeon_world", "name": "Чужая", "data": {}})
        sword = uuid.uuid4()
        await conn.execute("""INSERT INTO game_item (id, name, tags, icon_url, description_for_players)
                              VALUES ($1, 'Меч', '[]', 'http://x/s.png', 'острый')""", sword)
        await conn.execute("""INSERT INTO character_application_item (id, application_id, item_id, master_comment, granted_at, granted_by_id)
                              VALUES ($1, $2, $3, 'держи', now(), $4)""", uuid.uuid4(), uuid.UUID(main["id"]), sword, uuid.UUID(gm.id))
        for i, (author, status, note) in enumerate([(gm.id, "needs_changes", False), (player.id, "needs_changes", True), (None, "submitted", False)]):
            await conn.execute("""INSERT INTO application_review (id, application_id, author_id, status_set_to, comment, proposed_data,
                                  is_player_note, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, now() + make_interval(secs => $8))""",
                               uuid.uuid4(), uuid.UUID(main["id"]), uuid.UUID(author) if author else None, status, f"отзыв {i}",
                               '{"hp": 9}' if i == 0 else None, note, i)

        # Чтение.
        for what, path in {"список": "/applications", "по правилам": "/applications?rule_id_str=dungeon_world",
                           "чужие правила": "/applications?rule_id_str=nope", "кусок": "/applications?skip=1&limit=1",
                           "кривой": "/applications?limit=x", "проверяющие": "/applications/reviewers",
                           "заявка": f"/applications/{main['id']}", "простая": f"/applications/{plain['id']}",
                           "нет": f"/applications/{uuid.uuid4()}", "не id": "/applications/abc"}.items():
            go, py = await me.both("GET", path)
            same(go, py, what)
        go, py = await them.both("GET", f"/applications/{main['id']}")
        same(go, py, "чужая заявка")

        # Пожелания: у каждой стороны своё, правка и удаление — на одном.
        wishes = []
        for what, wish in {"по имени": {"requested_name": "Лук", "player_comment": "!"}, "из каталога": {"requested_item_id": str(sword)},
                           "пустое": {}}.items():
            go, py = await me.both("POST", f"/applications/{main['id']}/item-requests", json=wish)
            alike_twins(go, py, what)
            wishes.append((go.json()["id"], py.json()["id"]))
        for what, wish in {"кривой предмет": {"requested_item_id": "x"}, "не строка": {"requested_name": 5}}.items():
            go, py = await me.both("POST", f"/applications/{main['id']}/item-requests", json=wish)
            same(go, py, what)
        go, py = await them.both("POST", f"/applications/{main['id']}/item-requests", json={})
        same(go, py, "чужое пожелание")
        first = wishes[0][0]
        for what, wish in {"имя": {"requested_name": "Длинный лук"}, "null не трогает": {"player_comment": None}, "пусто": {}}.items():
            go, py = await me.both("PUT", f"/applications/{main['id']}/item-requests/{first}", json=wish)
            same(go, py, f"правка: {what}")
        for what, path in {"нет": f"/applications/{main['id']}/item-requests/{uuid.uuid4()}",
                           "чужая заявка": f"/applications/{plain['id']}/item-requests/{first}",
                           "не id": f"/applications/{main['id']}/item-requests/abc"}.items():
            go, py = await me.both("PUT", path, json={"requested_name": "x"})
            same(go, py, f"правка: {what}")
            go, py = await me.both("DELETE", path)
            same(go, py, f"удаление: {what}")
        go = await player.http.delete(f"/applications/{main['id']}/item-requests/{wishes[1][0]}")
        py = await me.py.delete(f"/applications/{main['id']}/item-requests/{wishes[1][1]}")
        same(go, py, "удаление")
        go, py = await me.both("GET", f"/applications/{main['id']}")
        same(go, py, "заявка с пожеланиями")

        # Статусы: две одинаковые заявки, по одной на сторону.
        ours = (await player.post("/applications", body))["id"]
        theirs = (await player.post("/applications", body))["id"]
        for what, tail in [("отправить", "/submit"), ("снова отправить", "/submit"), ("отозвать", "/withdraw"),
                           ("снова отозвать", "/withdraw"), ("отправить ещё", "/submit")]:
            go, py = await both_apps("POST", ours, theirs, tail)
            alike_twins(go, py, what)
        go, py = await both_apps("POST", ours, theirs, "/item-requests", json={"requested_name": "x"})
        alike_twins(go, py, "пожелание не в черновике")
        go, py = await both_apps("POST", ours, theirs, "/reviews", json={"comment": "вот"})
        alike_twins(go, py, "ответ не на доработке")
        go, py = await both_apps("DELETE", ours, theirs)
        alike_twins(go, py, "удалить отправленную")
        await conn.execute("UPDATE character_application SET status = 'needs_changes' WHERE id = ANY($1::uuid[])",
                           [uuid.UUID(ours), uuid.UUID(theirs)])
        for what, review in {"без текста": {}, "не строка": {"comment": 1}, "ответ": {"comment": "поправил"}}.items():
            go, py = await both_apps("POST", ours, theirs, "/reviews", json=review)
            alike_twins(go, py, what)
        go, py = await both_apps("GET", ours, theirs)
        alike_twins(go, py, "заявка с ответом")
        go, py = await both_apps("DELETE", ours, theirs, f"/item-requests/{uuid.uuid4()}")
        alike_twins(go, py, "удалить чужое пожелание на доработке")
        await conn.execute("UPDATE character_application SET status = 'rejected' WHERE id = ANY($1::uuid[])",
                           [uuid.UUID(ours), uuid.UUID(theirs)])
        for what in ("удалить", "удалить снова"):
            go, py = await both_apps("DELETE", ours, theirs)
            alike_twins(go, py, what)

        # Проверка данных правилами.
        for what, check in {"верно": {"rule_id_str": "dungeon_world", "name": "x", "data": {"hp": 5}, "tags": ["a"]},
                            "без данных": {"rule_id_str": "dungeon_world", "name": "x"},
                            "чужие правила": {"rule_id_str": "nope", "name": "x"},
                            "без имени": {"rule_id_str": "dungeon_world"}, "данные не объект": {"rule_id_str": "dungeon_world", "name": "x", "data": [1]},
                            "пустые правила": {"rule_id_str": "", "name": "x"}}.items():
            go, py = await me.both("POST", "/applications/validate", json=check)
            same(go, py, f"проверка: {what}")
    finally:
        await conn.close()
        for t in (me, them):
            await t.close()
        for p in (gm, player, other):
            await p.close()


async def test_application_create_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    me = Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for what, body in {
            "полная": {"rule_id_str": "dungeon_world", "name": "Лучник", "short_desc": "меткий", "story": "<p>лес</p>",
                       "tags": ["эльф", "application_character"], "data": {"z": 1, "a": {"b": [1, 2]}}, "player_comment": "!",
                       "items_wish": "лук", "reviewer_id": gm.id, "icon_url": "http://x/i.png"},
            "простая": {"rule_id_str": "dungeon_world", "name": "Тень"},
            "пустые данные": {"rule_id_str": "dungeon_world", "name": "Тень", "data": {}, "tags": []},
        }.items():
            go, py = await me.both("POST", "/applications", json=body)
            a, b = twin_mask(shape(go)), twin_mask(shape(py))
            assert a == b, f"{what}:\n{differ(a, b)}"
            assert go.status_code == 201
            cols = """SELECT name, short_desc, story, tags::text, data::jsonb, icon_url, img_url, bound_user_id, location_id,
                      source_entity_id, copied_from FROM player_character WHERE id = $1"""
            rows = [dict(await conn.fetchrow(cols, uuid.UUID(r.json()["player_character_id"]))) for r in (go, py)]
            rows = [r | {"tags": json.loads(r["tags"])} for r in rows]
            assert rows[0] == rows[1], f"{what}: персонаж\n{differ(rows[0], rows[1])}"
            app_cols = "SELECT tags::text, data::jsonb, status::text, is_result_snapshot, source_kind FROM character_application WHERE id = $1"
            apps = [dict(await conn.fetchrow(app_cols, uuid.UUID(r.json()["id"]))) for r in (go, py)]
            assert apps[0] | {"tags": json.loads(apps[0]["tags"])} == apps[1] | {"tags": json.loads(apps[1]["tags"])}, what
        for what, body in {
            "без имени": {"rule_id_str": "dungeon_world"}, "без правил": {"name": "x"},
            "данные null": {"rule_id_str": "dungeon_world", "name": "x", "data": None},
            "данные список": {"rule_id_str": "dungeon_world", "name": "x", "data": [1]},
            "кривая картинка": {"rule_id_str": "dungeon_world", "name": "x", "icon_url": "ftp://x"},
            "проверяющий игрок": {"rule_id_str": "dungeon_world", "name": "x", "reviewer_id": player.id},
            "нет проверяющего": {"rule_id_str": "dungeon_world", "name": "x", "reviewer_id": str(uuid.uuid4())},
            "кривой проверяющий": {"rule_id_str": "dungeon_world", "name": "x", "reviewer_id": "x"},
        }.items():
            go, py = await me.both("POST", "/applications", json=body)
            same(go, py, what)
    finally:
        await conn.close()
        await me.close()
        for p in (gm, player):
            await p.close()


async def test_master_applications_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    rival = await stand.Person(server, name("другой мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, other, guest = Twin(gm), Twin(rival), Twin(player)
    try:
        body = {"rule_id_str": "dungeon_world", "name": "Лучник", "data": {"hp": 7}, "reviewer_id": gm.id}
        mine = await player.post("/applications", body)
        free = await player.post("/applications", {"rule_id_str": "dungeon_world", "name": "Ничья", "data": {}})
        foreign = await player.post("/applications", body | {"reviewer_id": rival.id})
        wish = await player.post(f"/applications/{mine['id']}/item-requests", {"requested_name": "Лук"})
        for app in (mine, free, foreign):
            await player.post(f"/applications/{app['id']}/submit")

        for what, path in {"список": "/master/applications", "статус": "/master/applications?status=submitted",
                           "плохой статус": "/master/applications?status=boss", "правила": "/master/applications?rule_id_str=dungeon_world",
                           "игрок": f"/master/applications?user_id={player.id}", "кривой игрок": "/master/applications?user_id=x",
                           "кусок": "/master/applications?skip=1&limit=1",
                           "своя": f"/master/applications/{mine['id']}", "ничья": f"/master/applications/{free['id']}",
                           "чужая": f"/master/applications/{foreign['id']}", "нет": f"/master/applications/{uuid.uuid4()}",
                           "не id": "/master/applications/abc"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        go, py = await guest.both("GET", "/master/applications")
        same(go, py, "не мастер")

        # Пожелание: решение пишется в одно и то же, сравниваем по очереди.
        base = f"/master/applications/{mine['id']}/decide-item-request"
        for what, (path, decision) in {
            "одобрить": (f"{base}/{wish['id']}", {"status": "approved", "master_comment": "бери"}),
            "без комментария": (f"{base}/{wish['id']}", {"status": "modified"}),
            "плохой статус": (f"{base}/{wish['id']}", {"status": "maybe"}),
            "нет пожелания": (f"{base}/{uuid.uuid4()}", {"status": "approved"}),
            "чужая заявка": (f"/master/applications/{foreign['id']}/decide-item-request/{wish['id']}", {"status": "approved"}),
        }.items():
            go, py = await twin.both("POST", path, json=decision)
            a, b = twin_mask(shape(go)), twin_mask(shape(py))
            assert a == b, f"{what}:\n{differ(a, b)}"

        # Решение по заявке: две одинаковые, по одной на сторону.
        ours = (await player.post("/applications", body))["id"]
        theirs = (await player.post("/applications", body))["id"]

        async def both_review(review: dict) -> tuple[httpx.Response, httpx.Response]:
            go = await gm.http.post(f"/master/applications/{ours}/review", json=review)
            py = await twin.py.post(f"/master/applications/{theirs}/review", json=review)
            return go, py

        for what, review in {"черновик": {"new_status": "in_review"}, "без статуса": {}, "чужой статус": {"new_status": "won"}}.items():
            go, py = await both_review(review)
            a, b = twin_mask(shape(go)), twin_mask(shape(py))
            assert a == b, f"{what}:\n{differ(a, b)}"
        for app in (ours, theirs):
            await player.post(f"/applications/{app}/submit")
        for what, review in {
            "смотрю": {"new_status": "in_review", "comment": "читаю"},
            "доработать": {"new_status": "needs_changes", "comment": "мало", "proposed_data": {"hp": 9}},
            "данные не объект": {"new_status": "approved", "proposed_data": [1]},
            "снова доработать": {"new_status": "needs_changes"},
            "отклонить": {"new_status": "rejected"},
            "после отказа": {"new_status": "approved"},
        }.items():
            go, py = await both_review(review)
            a, b = twin_mask(shape(go)), twin_mask(shape(py))
            if a[0] == 200:
                # Python отдаёт отзывы, загруженные до записи: нового в ответе нет. У Go он есть.
                assert go.json()["reviews"][-1]["status_set_to"] == review["new_status"], go.text
                a, b = (200, a[1] | {"reviews": None}), (200, b[1] | {"reviews": None})
            assert a == b, f"{what}:\n{differ(a, b)}"
        go, py = await twin.both("GET", f"/master/applications/{ours}")
        n_go = len(go.json()["reviews"])
        go, py = await twin.both("GET", f"/master/applications/{theirs}")
        assert n_go == len(go.json()["reviews"]) == 3  # смотрю, доработать, отклонить
        go = await rival.http.post(f"/master/applications/{mine['id']}/review", json={"new_status": "in_review"})
        py = await other.py.post(f"/master/applications/{mine['id']}/review", json={"new_status": "in_review"})
        same(go, py, "чужая на проверку")

        for what, check in {"верно": {"rule_id_str": "dungeon_world", "name": "x", "data": {"hp": 5}},
                            "чужие правила": {"rule_id_str": "nope", "name": "x"}, "без имени": {"rule_id_str": "dungeon_world"}}.items():
            go, py = await twin.both("POST", "/master/applications/validate", json=check)
            same(go, py, f"проверка: {what}")
        go, py = await guest.both("POST", "/master/applications/validate", json={"rule_id_str": "dungeon_world", "name": "x"})
        same(go, py, "проверка: не мастер")
    finally:
        for t in (twin, other, guest):
            await t.close()
        for p in (gm, rival, player):
            await p.close()


async def test_application_grants_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin = Twin(gm)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    async def inventory(application: str) -> list:
        rows = await conn.fetch("""SELECT g.name, g.tags::text, g.data::jsonb, ii.qty, ii.equipped, inv.name AS box, inv.is_default,
                                   g.copied_from IS NOT NULL AS copy
                                   FROM character_application a JOIN inventory inv ON inv.character_id = a.player_character_id
                                   JOIN inventory_item ii ON ii.inventory_id = inv.id JOIN game_item g ON g.id = ii.item_id
                                   WHERE a.id = $1 ORDER BY g.name""", uuid.UUID(application))
        return [dict(r) | {"tags": json.loads(r["tags"])} for r in rows]

    try:
        rope, knife = uuid.uuid4(), uuid.uuid4()
        await conn.execute("""INSERT INTO game_item (id, name, tags, data, description_for_players) VALUES
                              ($1, 'Верёвка', '["template"]', '{"len": 10}', 'длинная'), ($2, 'Нож', NULL, NULL, NULL)""", rope, knife)
        body = {"rule_id_str": "dungeon_world", "name": "Лучник", "tags": ["эльф"], "data": {"hp": 7}, "reviewer_id": gm.id}
        ours = (await player.post("/applications", body))["id"]
        theirs = (await player.post("/applications", body))["id"]
        wish = {}
        for app in (ours, theirs):
            wish[app] = (await player.post(f"/applications/{app}/item-requests", {"requested_name": "Верёвка"}))["id"]

        async def both_apps(method: str, tail: str, **kwargs: Any) -> tuple[httpx.Response, httpx.Response]:
            go = await gm.http.request(method, f"/master/applications/{ours}{tail}", **kwargs)
            py = await twin.py.request(method, f"/master/applications/{theirs}{tail}", **kwargs)
            return go, py

        def alike_twins(go: httpx.Response, py: httpx.Response, what: str) -> None:
            a, b = twin_mask(shape(go)), twin_mask(shape(py))
            assert a == b, f"{what}:\n{differ(a, b)}"

        granted = {}
        for what, extra in {"верёвка": {"item_id": str(rope), "master_comment": "держи"}, "ещё верёвка": {"item_id": str(rope)},
                            "нож": {"item_id": str(knife)}}.items():
            go = await gm.http.post(f"/master/applications/{ours}/grant-item", json=extra | {"item_request_id": wish[ours]})
            py = await twin.py.post(f"/master/applications/{theirs}/grant-item", json=extra | {"item_request_id": wish[theirs]})
            alike_twins(go, py, what)
            granted[what] = (go.json()["id"], py.json()["id"])
        assert await inventory(ours) == await inventory(theirs)
        assert [(r["name"], r["qty"]) for r in await inventory(ours)] == [("Верёвка", 2), ("Нож", 1)]
        for what, extra in {"без предмета": {}, "кривой предмет": {"item_id": "x"}, "null": {"item_id": None}}.items():
            go, py = await both_apps("POST", "/grant-item", json=extra)
            alike_twins(go, py, what)
        go, py = await both_apps("GET", "")
        alike_twins(go, py, "заявка с выдачей")

        # Забрать: из стопки — одну, потом последнюю; второй раз — 404.
        for what in ("ещё верёвка", "нож"):
            go = await gm.http.delete(f"/master/applications/{ours}/grant-item/{granted[what][0]}")
            py = await twin.py.delete(f"/master/applications/{theirs}/grant-item/{granted[what][1]}")
            same(go, py, f"забрать: {what}")
            assert await inventory(ours) == await inventory(theirs), what
        go = await gm.http.delete(f"/master/applications/{ours}/grant-item/{granted['нож'][0]}")
        py = await twin.py.delete(f"/master/applications/{theirs}/grant-item/{granted['нож'][1]}")
        same(go, py, "забрать снова")
        go, py = await both_apps("DELETE", "/grant-item/abc")
        same(go, py, "забрать: не id")

        # Одобрить: повторных копий нет, второй раз — 400.
        for what in ("одобрить", "одобрить снова"):
            go, py = await both_apps("POST", "/approve-and-create")
            a, b = twin_mask(shape(go)), twin_mask(shape(py))
            if a[0] == 200:
                # Python отдаёт отзывы, загруженные до записи. У Go есть и новый.
                assert go.json()["reviews"][-1]["comment"] == "Заявка одобрена. Персонаж создан."
                a, b = (200, a[1] | {"reviews": None}), (200, b[1] | {"reviews": None})
            assert a == b, f"{what}:\n{differ(a, b)}"
        assert await inventory(ours) == await inventory(theirs)
        character = "SELECT pc.name, pc.tags::text, pc.data::jsonb FROM player_character pc JOIN character_application a ON a.player_character_id = pc.id WHERE a.id = $1"
        assert dict(await conn.fetchrow(character, uuid.UUID(ours))) == dict(await conn.fetchrow(character, uuid.UUID(theirs)))
    finally:
        await conn.close()
        await twin.close()
        for p in (gm, player):
            await p.close()


async def test_master_application_edit_answers_like_python(server):
    import re
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin = Twin(gm)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    def pictures(value: Any) -> Any:
        """Файл картинки у каждой стороны назван по своей заявке и времени."""
        if isinstance(value, dict):
            return {k: pictures(v) for k, v in value.items()}
        if isinstance(value, (list, tuple)):
            return type(value)(pictures(v) for v in value)
        if isinstance(value, str):
            return re.sub(r"/application/(icon|img)/[^\"]+", r"/application/\1/FILE", value)
        return value

    try:
        body = {"rule_id_str": "dungeon_world", "name": "Лучник", "tags": ["эльф"], "data": {"hp": 7}, "reviewer_id": gm.id}
        ours = (await player.post("/applications", body))["id"]
        theirs = (await player.post("/applications", body))["id"]
        png = b"\x89PNG\r\n\x1a\n" + b"0" * 32
        for what, (form, files) in {
            "поля": ({"name": "Лучница", "short_desc": "меткая", "tags": ["эльф", "лук"], "data": {"z": 1, "a": 2},
                      "player_comment": None, "items_wish": "стрелы"}, None),
            "адрес картинки": ({"name": "Лучница", "icon_url": "http://example.com/i.png", "img_url": "https://example.com"}, None),
            "файлы": ({"name": "Лучница"}, {"icon_file": ("i.png", png, "image/png"), "img_file": ("big.webp", png, "image/webp")}),
            "только имя": ({"name": "Лучница 2"}, None),
        }.items():
            data = {"data": json.dumps(form)}
            go = await gm.http.put(f"/master/applications/{ours}", data=data, files=files)
            py = await twin.py.put(f"/master/applications/{theirs}", data=data, files=files)
            a, b = pictures(twin_mask(shape(go))), pictures(twin_mask(shape(py)))
            assert a == b, f"{what}:\n{differ(a, b)}"
            cols = """SELECT pc.name, pc.short_desc, pc.tags::text, pc.data::jsonb, pc.icon_url, pc.img_url FROM player_character pc
                      JOIN character_application a ON a.player_character_id = pc.id WHERE a.id = $1"""
            rows = [pictures(dict(await conn.fetchrow(cols, uuid.UUID(x)))) for x in (ours, theirs)]
            rows = [r | {"tags": json.loads(r["tags"])} for r in rows]
            assert rows[0] == rows[1], f"{what}: персонаж\n{differ(rows[0], rows[1])}"
        for what, (path, data) in {"без data": (f"/master/applications/{ours}", {}),
                                   "нет заявки": (f"/master/applications/{uuid.uuid4()}", {"data": json.dumps({"name": "x"})}),
                                   "не id": ("/master/applications/abc", {"data": "{}"})}.items():
            go, py = await twin.both("PUT", path, data=data)
            same(go, py, what)
    finally:
        await conn.close()
        await twin.close()
        for p in (gm, player):
            await p.close()


async def gm_post_character(gm: stand.Person, scenario: str, title: str) -> str:
    """Персонаж прямо в запущенной копии: у него ещё нет заявки."""
    made = await gm.post(f"/scenarios/{scenario}/characters", form={"name": title, "data": world.HERO, "force": True})
    return made["character"]["id"]


async def test_launched_scenarios_answer_like_python(server):
    table = await world.Table(server).gather()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger, guest = Twin(table.gm), Twin(other), Twin(table.p1)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    async def status_only(client: Twin, method: str, path: str, what: str, **kwargs: Any) -> None:
        """Python падает на неизвестной или закрытой копии — сверяем только код."""
        go, py = await client.both(method, path, **kwargs)
        assert go.status_code == py.status_code == 500, f"{what}: {go.status_code} {py.status_code}"

    try:
        await table.start()
        lid = table.launched_id
        launch = {"prep_scenario_id": table.prep.id, "name": "Запас"}
        spare = (await table.gm.post("/launched-scenarios/launch", launch))["launched_scenario"]["id"]
        shut = (await table.gm.post("/launched-scenarios/launch", launch | {"name": "Закрытый"}))["launched_scenario"]["id"]
        await table.gm.post(f"/launched-scenarios/{shut}/close")

        # Брошенная игра на запасной копии: Redis её не держит, список её закрывает.
        stale = uuid.uuid4()
        await conn.execute("""INSERT INTO game_session (id, name, master_id, created_at, is_active, status, launched_scenario_id)
                              VALUES ($1, 'Брошенная', $2, now(), true, 'active', $3)""",
                           stale, uuid.UUID(table.gm.id), uuid.UUID(spare))
        # Чужой вёл игру на запасной копии — она есть и в его списке.
        await conn.execute("""INSERT INTO game_session (id, name, master_id, created_at, is_active, status, launched_scenario_id)
                              VALUES ($1, 'Чужая', $2, now(), false, 'finished_ok', $3)""",
                           uuid.uuid4(), uuid.UUID(other.id), uuid.UUID(spare))
        for what, client in {"мастер": twin, "чужой": stranger, "игрок": guest}.items():
            # Время создания копия берёт у заготовки: у копий одной заготовки оно равно, порядок — ничья.
            go, py = await client.both("GET", "/launched-scenarios")
            alike(go, py, f"список: {what}")
        go = {x["id"]: x for x in (await twin.person.http.get("/launched-scenarios")).json()}
        assert set(go) == {spare, lid}, go
        assert go[lid]["active_approach_session_id"] == table.session_id
        assert go[spare]["active_approach_session_id"] is None
        assert tuple(await conn.fetchrow("SELECT is_active, status::text, finished_at IS NOT NULL FROM game_session WHERE id = $1",
                                         stale)) == (False, "finished_forced", True)

        for what, (client, path) in {"своя": (twin, lid), "чужая": (stranger, spare), "игрок": (guest, lid),
                                     "не id": (twin, "abc")}.items():
            for tail in ("", "/parties", "/players"):
                go, py = await client.both("GET", f"/launched-scenarios/{path}{tail}")
                same(go, py, f"{what}{tail}")
        for path in (shut, str(uuid.uuid4())):
            for tail in ("", "/parties", "/players"):
                await status_only(twin, "GET", f"/launched-scenarios/{path}{tail}", f"нет {tail}")

        # Партии: новая на обе стороны, кривые тела, чужой.
        body = {"name": "Вторая", "filter_tags": ["лес"], "sort_order": "2"}
        go, py = await twin.both("POST", f"/launched-scenarios/{lid}/parties", json=body)
        same(go, py, "партия", fresh=True)
        assert go.json()["filter_tags"] == ["лес"] and go.json()["sort_order"] == 2
        go, py = await twin.both("POST", f"/launched-scenarios/{lid}/parties", json={"name": "Третья"})
        same(go, py, "партия по умолчанию", fresh=True)
        for what, (path, sent) in {
            "без имени": (lid, {}), "не строка": (lid, {"name": 3}), "теги null": (lid, {"name": "x", "filter_tags": None}),
            "кривой порядок": (lid, {"name": "x", "sort_order": "x"}), "не объект": (lid, [1]),
            "не id": ("abc", {"filter_tags": [1]}), "не id и не объект": ("abc", "x"),
        }.items():
            go, py = await twin.both("POST", f"/launched-scenarios/{path}/parties", json=sent)
            same(go, py, f"партия: {what}")
        go, py = await stranger.both("POST", f"/launched-scenarios/{lid}/parties", json={"name": "x"})
        same(go, py, "партия: чужой")
        await status_only(twin, "POST", f"/launched-scenarios/{shut}/parties", "партия: закрыт", json={"name": "x"})
        go, py = await twin.both("GET", f"/launched-scenarios/{lid}/parties")
        alike(go, py, "партии")
        assert len(go.json()) == 5, go.json()

        for what, (client, path) in {"идёт подход": (twin, lid), "чужой": (stranger, spare), "нет": (twin, str(uuid.uuid4())),
                                     "заготовка": (twin, table.prep.id), "не id": (twin, "abc")}.items():
            go, py = await client.both("POST", f"/launched-scenarios/{path}/close")
            same(go, py, f"закрыть: {what}")

        # Игроки после игры: цвет и персонаж из подхода, закреплённый выбор, игрок без игры.
        await table.finish()
        bran, iskra = table.prep.heroes["Бран"], table.prep.heroes["Искра"]
        heroes = {r["name"]: str(r["id"]) for r in await conn.fetch(
            "SELECT pc.id, pc.name FROM player_character pc JOIN character_scenario cs ON cs.character_id = pc.id "
            "WHERE cs.scenario_id = $1", uuid.UUID(lid))}
        assert set(heroes) >= {"Бран", "Искра"} and bran and iskra
        await conn.execute("""INSERT INTO launched_scenario_player (id, launched_scenario_id, user_id, character_id, color)
                              VALUES ($1, $2, $3, $4, '#ff0000'), ($5, $2, $6, NULL, '#00ff00')
                              ON CONFLICT (launched_scenario_id, user_id)
                              DO UPDATE SET character_id = EXCLUDED.character_id, color = EXCLUDED.color""",
                           uuid.uuid4(), uuid.UUID(lid), uuid.UUID(table.p2.id), heroes["Бран"],
                           uuid.uuid4(), uuid.UUID(other.id))
        for what, client in {"мастер": twin, "игрок после игры": guest, "чужой": stranger}.items():
            go, py = await client.both("GET", f"/launched-scenarios/{lid}/players")
            same(go, py, f"игроки: {what}")
        players = (await twin.person.http.get(f"/launched-scenarios/{lid}/players")).json()["players"]
        assert {p["user_id"]: p["color"] for p in players}[table.p2.id] == "#ff0000", players
        assert len(players) == 3, players

        # Назначение игрока повторяется без изменений: первая сторона делает, вторая видит готовое.
        # Если первая ошиблась, вторая исправит — и снимки базы разойдутся.
        added = await gm_post_character(table.gm, lid, "Новичок")

        async def state() -> Any:
            pcs = [tuple(r) for r in await conn.fetch(
                "SELECT pc.id, pc.bound_user_id FROM player_character pc JOIN character_scenario cs ON cs.character_id = pc.id "
                "WHERE cs.scenario_id = $1 ORDER BY pc.id", uuid.UUID(lid))]
            prefs = [tuple(r) for r in await conn.fetch(
                "SELECT user_id, character_id, color FROM launched_scenario_player WHERE launched_scenario_id = $1 ORDER BY user_id",
                uuid.UUID(lid))]
            apps = [dict(r) for r in await conn.fetch(
                """SELECT id, user_id, rule_id_str, name, short_desc, story, tags::jsonb::text AS tags, data::jsonb::text AS data,
                          icon_url, img_url, status::text AS status, source_kind, is_result_snapshot, updated_at
                   FROM character_application WHERE player_character_id = ANY($1::uuid[]) ORDER BY id""",
                [pc for pc, _ in pcs])]
            return pcs, prefs, apps

        steps = [
            ("go", "игрок на другого", table.p1.id, {"character_id": heroes["Искра"], "color": "#123456"}),
            ("py", "без персонажа", table.p2.id, {"character_id": None}),
            ("go", "чужой на занятого", other.id, {"character_id": heroes["Бран"], "color": ""}),
            ("go", "новый персонаж без заявки", table.p2.id, {"character_id": added, "color": "#00ffff"}),
            ("py", "снова тот же", table.p2.id, {"character_id": added}),
        ]
        for first, what, user, sent in steps:
            path = f"/launched-scenarios/{lid}/players/{user}"
            one = await (twin.person.http.put(path, json=sent) if first == "go" else twin.py.put(path, json=sent))
            after_one = await state()
            two = await (twin.py.put(path, json=sent) if first == "go" else twin.person.http.put(path, json=sent))
            after_two = await state()
            same(one, two, f"назначение: {what}")
            assert one.status_code == 200, one.text
            assert after_one == after_two, f"назначение: {what}:\n{differ(after_one, after_two)}"
        made = next(a for a in after_two[2] if a["name"] == "Новичок")
        assert (made["user_id"], made["status"], made["source_kind"], made["is_result_snapshot"]) == \
            (uuid.UUID(table.p2.id), "approved", "session_result", True), made

        for what, (client, launched, user, sent) in {
            "чужой персонаж": (twin, lid, table.p1.id, {"character_id": str(uuid.uuid4())}),
            "нет человека": (twin, lid, str(uuid.uuid4()), {"character_id": None}),
            "кривое тело": (twin, lid, table.p1.id, {"character_id": "x", "color": 5}),
            "не объект": (twin, lid, table.p1.id, [1]),
            "кривые id": (twin, "abc", "def", {"character_id": "x"}),
            "чужой мастер": (stranger, lid, table.p1.id, {}),
            "игрок": (guest, lid, table.p1.id, {}),
        }.items():
            go, py = await client.both("PUT", f"/launched-scenarios/{launched}/players/{user}", json=sent)
            same(go, py, f"назначение: {what}")
        await status_only(twin, "PUT", f"/launched-scenarios/{shut}/players/{table.p1.id}", "назначение: закрыт", json={})

        go, py = await twin.both("POST", f"/launched-scenarios/{spare}/close")
        same(go, py, "закрыть")
        assert await conn.fetchval("SELECT lifecycle_status FROM scenario WHERE id = ANY($1::uuid[]) GROUP BY 1",
                                   [uuid.UUID(spare), uuid.UUID(shut)]) == "closed"
        go, py = await twin.both("GET", "/launched-scenarios")
        same(go, py, "список после закрытия")
        assert [x["id"] for x in go.json()] == [lid]
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        await other.close()
        await table.close()


async def test_containers_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        w = await world.build_scenario(gm)
        sid, base = w.id, f"/scenarios/{w.id}/containers"
        bran, goblin, wolf = w.heroes["Бран"], w.npcs["Гоблин"], w.npcs["Волк"]
        elsewhere = (await gm.post("/scenarios", {"name": "Чужой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        far_npc = await world.add_npc(gm, elsewhere, "Далёкий")
        far_item = await world.add_item(gm, elsewhere, "Далёкий меч")

        # Создание: у каждой стороны свой контейнер, сверяем без id.
        mine: dict[str, tuple[str, str]] = {}
        for what, body in {
            "общий": {"name": "  Сундук  ", "open_to_players": "yes"},
            "гоблина": {"name": "Мешок", "npc_id": goblin, "open_to_players": True},
            "героя": {"character_id": bran},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            assert go.status_code == py.status_code == 200, go.text + py.text
            assert twin_mask(go.json()) == twin_mask(py.json()), f"{what}:\n{differ(twin_mask(go.json()), twin_mask(py.json()))}"
            mine[what] = (go.json()["id"], py.json()["id"])
        assert await conn.fetchval("SELECT count(*) FROM inventory WHERE npc_id = $1 AND is_default", uuid.UUID(goblin)) == 1
        for what, body in {
            "два владельца": {"character_id": bran, "npc_id": goblin}, "чужой персонаж": {"character_id": str(uuid.uuid4())},
            "чужой НПС": {"npc_id": far_npc}, "имя null": {"name": None}, "открыт null": {"open_to_players": None},
            "кривые": {"name": 5, "npc_id": "x", "open_to_players": "может"}, "не объект": [],
        }.items():
            go, py = await twin.both("POST", base, json=body)
            same(go, py, f"создать: {what}")
        for what, (client, path) in {"чужой": (stranger, base), "игрок": (guest, base),
                                     "не id": (twin, "/scenarios/abc/containers")}.items():
            go, py = await client.both("POST", path, json={})
            same(go, py, f"создать: {what}")

        # Список: все, по владельцу, общие, кривые параметры.
        for what, params in {
            "все": {}, "героя": {"character_id": bran}, "гоблина": {"npc_id": goblin}, "общие": {"shared": "true"},
            "не общие": {"shared": "0"}, "кривые": {"shared": "может", "npc_id": "x"},
        }.items():
            # Равные по ключам сортировки контейнеры Python отдаёт в порядке плана запроса: сверяем без порядка.
            go, py = await twin.both("GET", base, params=params)
            alike(go, py, f"список: {what}")
        for what, (client, path) in {"чужой": (stranger, base), "игрок": (guest, base),
                                     "не id и кривой": (twin, "/scenarios/abc/containers?shared=может"),
                                     "нет": (twin, f"/scenarios/{uuid.uuid4()}/containers")}.items():
            go, py = await client.both("GET", path)
            same(go, py, f"список: {what}")

        # Правка: каждая сторона свой контейнер.
        chest, sack = mine["общий"], mine["гоблина"]
        for what, (pair, body) in {
            "пустое имя": (chest, {"name": "   ", "open_to_players": False}),
            "имя": (chest, {"name": " Ларь "}), "закрыть чужое": (sack, {"open_to_players": False}),
            "данные": (chest, {"data": {"note": "тяжёлый", "weight": 2}}), "null": (chest, {"name": None, "data": None}),
            "кривые": (chest, {"name": 1, "open_to_players": "может", "data": []}),
        }.items():
            go = await gm.http.patch(f"{base}/{pair[0]}", json=body)
            py = await twin.py.patch(f"{base}/{pair[1]}", json=body)
            a, b = shape(go), shape(py)
            if a[0] == 200:
                a, b = (200, twin_mask(a[1])), (200, twin_mask(b[1]))
            assert a == b, f"правка: {what}:\n{differ(a, b)}"
        for what, path in {"нет": f"{base}/{uuid.uuid4()}", "из другого": f"{base}/{far_npc}", "не id": f"{base}/abc"}.items():
            go, py = await twin.both("PATCH", path, json={"name": "x"})
            same(go, py, f"правка: {what}")

        # Перенос: свой предмет в свой сундук, часть стопки — в свой мешок гоблина.
        torches = (await world.add_item(gm, sid, "Факел"), await world.add_item(gm, sid, "Факел"))
        for what, (target, body) in {
            "в сундук пятью": (chest, {"qty": 5}), "туда же": (chest, {"qty": 2}),
            "часть в мешок": (sack, {"qty": 2}), "много": (sack, {"qty": 9}), "ноль": (sack, {"qty": 0}),
        }.items():
            go = await gm.http.post(f"{base}/{target[0]}/items", json={"item_id": torches[0], **body})
            py = await twin.py.post(f"{base}/{target[1]}/items", json={"item_id": torches[1], **body})
            a, b = shape(go), shape(py)
            if a[0] == 200:
                a, b = (200, twin_mask(a[1])), (200, twin_mask(b[1]))
            assert a == b, f"перенос: {what}:\n{differ(a, b)}"
        qty = "SELECT qty FROM inventory_item WHERE item_id = $1"
        assert [await conn.fetchval(qty, uuid.UUID(t)) for t in torches] == [3, 3]
        for what, body in {"чужой предмет": {"item_id": far_item}, "нет предмета": {"item_id": str(uuid.uuid4())},
                           "без предмета": {}, "предмет null": {"item_id": None}, "кривые": {"item_id": "x", "qty": "x"}}.items():
            go, py = await twin.both("POST", f"{base}/{chest[0]}/items", json=body)
            same(go, py, f"перенос: {what}")
        go, py = await twin.both("POST", f"{base}/{uuid.uuid4()}/items", json={"item_id": torches[0]})
        same(go, py, "перенос: нет контейнера")

        # Удаление: из мешка предметы уходят в основной контейнер гоблина, из сундука — на волю.
        default = await conn.fetchval("SELECT id FROM inventory WHERE npc_id = $1 AND is_default", uuid.UUID(goblin))
        for what, pair in {"мешок": sack, "сундук": chest}.items():
            go = await gm.http.delete(f"{base}/{pair[0]}")
            py = await twin.py.delete(f"{base}/{pair[1]}")
            same(go, py, f"удалить: {what}")
        parts = await conn.fetch("SELECT l.qty, l.inventory_id FROM inventory_item l JOIN game_item i ON i.id = l.item_id "
                                 "WHERE i.name = 'Факел' AND i.scenario_id = $1", uuid.UUID(sid))
        assert sorted((r["qty"], r["inventory_id"]) for r in parts) == [(2, default), (2, default)], parts
        for what, (client, path) in {"основной": (twin, f"{base}/{default}"), "нет": (twin, f"{base}/{uuid.uuid4()}"),
                                     "чужой": (stranger, f"{base}/{default}")}.items():
            go, py = await client.both("DELETE", path)
            same(go, py, f"удалить: {what}")
        assert wolf
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        for p in (gm, other, player):
            await p.close()


def wallet_mask(body: Any) -> Any:
    """Кошельки двойников: свои id, персонажи, операции и время."""
    if isinstance(body, list):
        return [wallet_mask(b) for b in body]
    if isinstance(body, dict):
        return {k: (v is not None if k in ("id", "character_id", "operation_id", "created_at") else wallet_mask(v))
                for k, v in body.items()}
    return body


async def test_wallets_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        sid = (await gm.post("/scenarios", {"name": "Казна", "rule_id_str": "dungeon_world", "data": {"note": "x"}}))["id"]
        base = f"/scenarios/{sid}"
        elsewhere = (await gm.post("/scenarios", {"name": "Чужой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        stray = await world.add_hero(gm, elsewhere, "Чужак")
        # У каждой стороны своя пара героев с одинаковыми именами: в журнале видно имя второго.
        pairs = [(await world.add_hero(gm, sid, "Арн"), await world.add_hero(gm, sid, "Бет")) for _ in range(2)]

        go, py = await twin.both("GET", f"{base}/currencies")
        same(go, py, "валюты")
        for what, body in {
            "свои": [{"id": " gold ", "title": "", "rate": "10"}, {"id": "coin", "title": "Медь", "rate": 0}, {"id": "  "}],
            "не список": {"id": "x"}, "null": None, "не объект": [5], "без id": [{"title": "x"}],
            "кривые": [{"id": 1, "rate": "x", "title": None}],
        }.items():
            go, py = await twin.both("PUT", f"{base}/currencies", json=body)
            same(go, py, f"валюты: {what}")
        data = json.loads(await conn.fetchval("SELECT data::text FROM scenario WHERE id = $1", uuid.UUID(sid)))
        assert data["note"] == "x" and [c["id"] for c in data["currencies"]] == ["gold", "coin"], data
        for what, (client, method) in {"чужой": (stranger, "GET"), "игрок": (guest, "GET"), "чужой правит": (stranger, "PUT")}.items():
            go, py = await client.both(method, f"{base}/currencies", json=[] if method == "PUT" else None)
            same(go, py, f"валюты: {what}")

        steps = [
            ("adjust", {"currency": "coin", "amount": 100, "reason": "награда"}),
            ("adjust", {"currency": "coin", "amount": "-30"}),
            ("adjust", {"currency": "coin", "amount": -1000}),
            ("adjust", {"currency": "coin", "amount": 0}),
            ("adjust", {"currency": "silver", "amount": 5}),
            ("transfer", {"to": 1, "currency": "coin", "amount": 20, "reason": "долг"}),
            ("transfer", {"to": 0, "currency": "coin", "amount": 5}),
            ("transfer", {"to": 1, "currency": "coin", "amount": 0}),
            ("transfer", {"to": 1, "currency": "coin", "amount": 500}),
            ("convert", {"from_currency": "coin", "to_currency": "gold", "amount": 30}),
            ("convert", {"from_currency": "coin", "to_currency": "gold", "amount": 7}),
            ("convert", {"from_currency": "gold", "to_currency": "gold", "amount": 1}),
            ("convert", {"from_currency": "gold", "to_currency": "coin", "amount": 2}),
        ]
        for i, (kind, body) in enumerate(steps):
            sent = [dict(body), dict(body)]
            if "to" in body:
                for side in (0, 1):
                    sent[side].pop("to")
                    sent[side]["to_character_id"] = pairs[side][body["to"]]
            go = await gm.http.post(f"{base}/characters/{pairs[0][0]}/wallet/{kind}", json=sent[0])
            py = await twin.py.post(f"{base}/characters/{pairs[1][0]}/wallet/{kind}", json=sent[1])
            a, b = shape(go), shape(py)
            if a[0] == 200:
                a, b = (200, wallet_mask(a[1])), (200, wallet_mask(b[1]))
            assert a == b, f"{i} {kind}:\n{differ(a, b)}"
        go = await gm.http.get(f"{base}/characters/{pairs[0][1]}/wallet")
        py = await twin.py.get(f"{base}/characters/{pairs[1][1]}/wallet")
        assert wallet_mask(go.json()) == wallet_mask(py.json()), differ(go.json(), py.json())
        assert go.json()["balances"] == {"coin": 20} and go.json()["entries"][0]["counterparty"] == "Арн", go.json()
        first = (await gm.http.get(f"{base}/characters/{pairs[0][0]}/wallet")).json()
        assert first["balances"] == {"coin": 40, "gold": 1} and first["version"] == 6, first

        hero = pairs[0][0]
        for what, (client, path, body) in {
            "не в сценарии": (twin, f"{base}/characters/{stray}/wallet/adjust", {"currency": "coin", "amount": 1}),
            "получатель не в сценарии": (twin, f"{base}/characters/{hero}/wallet/transfer",
                                         {"to_character_id": stray, "currency": "coin", "amount": 1}),
            "пустое тело": (twin, f"{base}/characters/{hero}/wallet/transfer", {}),
            "кривое тело": (twin, f"{base}/characters/{hero}/wallet/convert", {"from_currency": 1, "amount": "x"}),
            "null": (twin, f"{base}/characters/{hero}/wallet/adjust", {"currency": None, "amount": None, "reason": None}),
            "не id": (twin, f"{base}/characters/abc/wallet/adjust", []),
            "чужой": (stranger, f"{base}/characters/{hero}/wallet/adjust", {"currency": "coin", "amount": 1}),
            "игрок": (guest, f"{base}/characters/{hero}/wallet/adjust", {"currency": "coin", "amount": 1}),
        }.items():
            go, py = await client.both("POST", path, json=body)
            same(go, py, f"кошелёк: {what}")
        for what, (client, path) in {"не в сценарии": (twin, f"{base}/characters/{stray}/wallet"),
                                     "не id": (twin, "/scenarios/abc/characters/def/wallet"),
                                     "чужой": (stranger, f"{base}/characters/{hero}/wallet")}.items():
            go, py = await client.both("GET", path)
            same(go, py, f"кошелёк: {what}")
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        for p in (gm, other, player):
            await p.close()


def lobby_view(state: Any) -> Any:
    """Лобби для сравнения: у двойников свой id, время и строки игроков, остальное одно."""
    if not isinstance(state, dict):
        return state
    out = {k: v for k, v in state.items() if k not in ("id", "created_at")}
    out["players"] = [{k: v for k, v in p.items() if k not in ("id", "joined_at")} for p in state.get("players") or []]
    out["online_user_ids"] = sorted(state.get("online_user_ids") or [])
    for key in ("characters", "imported_characters"):
        out[key] = unordered(state.get(key))
    return out


class TwinSeat:
    """Человек в двух лобби-двойниках: в одном через Go, в другом сразу у Python."""

    def __init__(self, go: stand.LobbySocket, py: stand.LobbySocket) -> None:
        self.go, self.py = go, py

    async def send(self, msg_type: str, **body: Any) -> None:
        await self.go.send(msg_type, **body)
        await self.py.send(msg_type, **body)

    @property
    def role(self) -> str:
        return self.go.role

    @role.setter
    def role(self, value: str) -> None:
        self.go.role = self.py.role = value

    async def close(self) -> None:
        await self.go.close()
        await self.py.close()


async def twin_seat(person: stand.Person, lobbies: tuple[str, str], role: str) -> TwinSeat:
    return TwinSeat(await person.lobby(lobbies[0], role), await person.lobby(lobbies[1], role, python=True))


async def agree(seats: list[TwinSeat], what: str, *, timeout: float = 5.0) -> None:
    """Двойники пришли к одному лобби и к одним ошибкам у каждого."""
    import asyncio
    import time

    deadline = time.monotonic() + timeout
    settled = False
    while True:
        bad = [s for s in seats if lobby_view(s.go.state) != lobby_view(s.py.state)
               or s.go.errors != s.py.errors or len(s.go.closed) != len(s.py.closed)]
        if not bad:
            # Рассылка могла ещё не дойти: равенство должно устояться.
            if settled:
                return
            settled = True
            await asyncio.sleep(0.4)
            continue
        settled = False
        if time.monotonic() > deadline:
            s = bad[0]
            a, b = (lobby_view(s.go.state), s.go.errors, s.go.closed), (lobby_view(s.py.state), s.py.errors, s.py.closed)
            raise AssertionError(f"{what} ({s.go.person.name}):\n{differ(a, b)}")
        await asyncio.sleep(0.05)


async def test_lobby_answers_like_python(server):
    import asyncio

    table = await world.Table(server).gather()
    gm, p1, p2 = table.gm, table.p1, table.p2
    p3 = await stand.Person(server, name("третий")).sign_up()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger, guest = Twin(gm), Twin(other), Twin(p1)
    seats: list[TwinSeat] = []
    try:
        # Сыгранный подход: у запущенного сценария есть персонажи игроков и их цвета.
        await table.start(tags=[])
        await table.finish()
        launched = table.launched_id
        party = (await gm.post(f"/launched-scenarios/{launched}/parties", {"name": "Вторая"}))["id"]
        tag = (await gm.post(f"/scenarios/{table.prep.id}/tags", {"key": "Порт", "label": "Порт"}))["key"]
        campaign = (await gm.post("/campaigns", {"name": "Сага", "scenarios": [{"scenario_id": table.prep.id}]}))["id"]

        # Создание: обычное, кривые тела, поля, которые разбирает только Python.
        go, py = await twin.both("POST", "/lobby", json={"name": "Двойник", "max_players": "4"})
        assert go.status_code == py.status_code == 200, go.text + py.text
        cut = lambda b: {k: v for k, v in b.items() if k not in ("id", "created_at")}  # noqa: E731
        assert cut(go.json()) == cut(py.json()), differ(cut(go.json()), cut(py.json()))
        lobbies = (go.json()["id"], py.json()["id"])
        for what, body in {"пусто": {}, "кривые": {"name": 5, "max_players": "много"}, "не объект": ["x"],
                           "null": None}.items():
            go, py = await twin.both("POST", "/lobby/", json=body)
            same(go, py, f"создание: {what}")
        go, py = await twin.both("POST", "/lobby", json={"name": "Открытое", "max_players": 2, "is_open": True})
        assert go.status_code == py.status_code == 200 and not go.json()["is_open"] and not py.json()["is_open"]

        # Каталог: закрытое лобби видит только мастер.
        for what, client in {"мастер": twin, "игрок": guest, "чужой": stranger}.items():
            for path in ("/lobby", "/lobby/"):
                go, py = await client.both("GET", path)
                alike(go, py, f"каталог: {what}")

        # Поиск игроков: только мастер, коротко — пусто.
        for what, (client, lobby, q) in {
            "имя": (twin, lobbies[0], p1.name[:6]), "с собакой": (twin, lobbies[0], "@" + p3.name[:5]),
            "коротко": (twin, lobbies[0], " a "), "не мастер": (guest, lobbies[0], "пер"),
            "нет лобби": (twin, str(uuid.uuid4()), "пер"),
        }.items():
            go, py = await client.both("GET", f"/lobby/{lobby}/user_search", params={"q": q})
            same(go, py, f"поиск: {what}")

        master = await twin_seat(gm, lobbies, "master")
        seats.append(master)
        await agree(seats, "мастер вошёл")

        # Закрытое лобби не пускает чужого.
        knock = await twin_seat(p3, lobbies, "user")
        await agree([knock], "закрыто")
        assert knock.go.errors[0]["code"] == "closed"
        await knock.close()

        steps: list[tuple[str, TwinSeat, str, dict]] = [
            ("открыть", master, "set_lobby_open", {"is_open": True}),
            ("пригласить третьего", master, "invite_user", {"invite_user_id": p3.id}),
            ("пригласить себя", master, "invite_user", {"invite_user_id": gm.id}),
            ("пригласить никого", master, "invite_user", {"invite_user_id": str(uuid.uuid4())}),
            ("заготовка", master, "select_scenario", {"scenario_id": table.prep.id}),
            ("теги", master, "select_tags", {"tags": [tag, "чужой", tag]}),
            ("чужая заготовка", master, "select_scenario", {"scenario_id": str(uuid.uuid4())}),
            ("партия без копии", master, "select_party", {"party_id": party}),
            ("старт без игроков", master, "start_session", {}),
        ]
        for what, seat, kind, body in steps:
            await seat.send(kind, **body)
            await agree(seats, what)

        a = await twin_seat(p1, lobbies, "user")
        seats.append(a)
        await agree(seats, "первый вошёл")
        b = await twin_seat(p2, lobbies, "user")
        seats.append(b)
        await agree(seats, "вторая вошла")
        for what, seat, kind, body, role in [
            ("первый стал игроком", a, "user_become_player", {"player": {"name": p1.name}}, "player"),
            ("вторая стала игроком", b, "user_become_player", {"player": {"name": p2.name}}, "player"),
        ]:
            await seat.send(kind, **body)
            seat.role = role
            await agree(seats, what)
        heroes = table.prep.heroes
        for what, seat, kind, body in [
            ("первый выбрал", a, "select_character", {"character_id": heroes["Бран"]}),
            ("вторая взяла занятого", b, "select_character", {"character_id": heroes["Бран"]}),
            ("вторая выбрала", b, "select_character", {"character_id": heroes["Искра"]}),
            ("чужой персонаж", b, "select_character", {"character_id": str(uuid.uuid4())}),
            ("цвет", a, "select_color", {"color": "#ff0000"}),
            ("готов", a, "player_ready", {"is_ready": "yes"}),
            ("мастер сбросил", master, "master_deselect_character", {"player_id": str(uuid.uuid4()), "user_id": p1.id}),
            ("сбросил никого", master, "master_deselect_character", {"player_id": str(uuid.uuid4())}),
            ("сама сбросила", b, "deselect_character", {}),
            ("не своё действие", a, "select_scenario", {"user_role": "master", "scenario_id": table.prep.id}),
            ("копия", master, "select_launched_scenario", {"launched_scenario_id": launched}),
            ("партия", master, "select_party", {"party_id": party}),
            ("чужая партия", master, "select_party", {"party_id": str(uuid.uuid4())}),
            ("кампания", master, "select_campaign", {"campaign_id": campaign}),
            ("копия снова", master, "select_launched_scenario", {"launched_scenario_id": launched}),
            ("заготовка как копия", master, "select_launched_scenario", {"launched_scenario_id": table.prep.id}),
            ("старт не готовых", master, "start_session", {}),
        ]:
            await seat.send(kind, **body)
            await agree(seats, what)

        # Заявка из лобби: игрок себе, мастер игроку, чужой и кривые тела.
        for what, (client, lobby, body) in {
            "себе": (guest, 0, {}), "мастер игроку": (twin, 0, {"user_id": p2.id}),
            "мастер чужому": (twin, 0, {"user_id": other.id}), "за другого": (guest, 0, {"user_id": p2.id}),
            "не в лобби": (stranger, 0, {}), "кривой id": (guest, 0, {"user_id": "нет"}), "без тела": (guest, 0, None),
        }.items():
            go = await client.person.http.post(f"/lobby/{lobbies[0]}/character_application", json=body)
            py = await client.py.post(f"/lobby/{lobbies[1]}/character_application", json=body)
            same(go, py, f"заявка: {what}")
        go = await guest.person.http.post(f"/lobby/{uuid.uuid4()}/character_application", json={})
        py = await guest.py.post(f"/lobby/{uuid.uuid4()}/character_application", json={})
        same(go, py, "заявка: нет лобби")

        # Персонаж из одобренной заявки: только своей и той же системы.
        app = (await p1.http.post(f"/lobby/{lobbies[0]}/character_application", json={})).json()["id"]
        await gm.post(f"/master/applications/{app}/approve-and-create")
        for what, seat, kind, body in [
            ("персонаж из заявки", a, "select_application_character", {"application_id": app}),
            ("чужая заявка", b, "select_application_character", {"application_id": app}),
            ("нет заявки", b, "select_application_character", {"application_id": str(uuid.uuid4())}),
        ]:
            await seat.send(kind, **body)
            await agree(seats, what)
        assert any(c["application_id"] == app for c in master.go.state["imported_characters"])

        # Кик держится: выгнанный не возвращается. Снятое приглашение выгоняет и игрока.
        players = {p["user"]["id"]: p["id"] for p in master.go.state["players"]}
        py_players = {p["user"]["id"]: p["id"] for p in master.py.state["players"]}
        await master.go.send("kick_player", player_id=players[p2.id])
        await master.py.send("kick_player", player_id=py_players[p2.id])
        await agree(seats, "кик")
        await b.close()
        seats.remove(b)
        back = await twin_seat(p2, lobbies, "user")
        await agree([back], "выгнанная стучится")
        assert back.go.errors[0]["code"] == "kicked"
        await back.close()
        for what, seat, kind, body in [
            ("снять приглашение игрока", master, "uninvite_user", {"invite_user_id": p1.id}),
            ("снять приглашение третьего", master, "uninvite_user", {"invite_user_id": p3.id}),
            ("вернуть вторую", master, "invite_user", {"invite_user_id": p2.id}),
        ]:
            await seat.send(kind, **body)
            await agree(seats, what)
        # Вернувшаяся садится игроком: копия сама подставляет её персонажа и цвет.
        b = await twin_seat(p2, lobbies, "user")
        seats.append(b)
        await agree(seats, "вторая вернулась")
        await b.send("user_become_player", player={"name": p2.name})
        b.role = "player"
        await agree(seats, "вторая снова игрок")
        mine = next(p for p in master.go.state["players"] if p["user"]["id"] == p2.id)
        assert mine["character_id"], mine

        # Кривое действие роняет сокет одинаково.
        for raw in ({"user_role": "master", "msg_type": "нет такого"},
                    {"user_role": "master", "msg_type": "set_lobby_open", "is_open": None}):
            crash = await twin_seat(gm, lobbies, "master")
            await crash.go.ws.send(json.dumps(raw))
            await crash.py.ws.send(json.dumps(raw))
            await asyncio.wait_for(asyncio.gather(crash.go.ws.wait_closed(), crash.py.ws.wait_closed()), 5)
            assert crash.go.ws.close_code == crash.py.ws.close_code == 1011, (crash.go.ws.close_code, crash.py.ws.close_code)
            await crash.close()
        await agree(seats, "после падения")

        # Закрытие: чужой не может, мастер — всем «лобби закрыто», второй раз — нет лобби.
        go, py = await stranger.both("DELETE", f"/lobby/{lobbies[0]}")
        assert (go.status_code, go.json()) == (py.status_code, py.json()) == (403, {"detail": "only lobby master can close lobby"})
        go = await twin.person.http.delete(f"/lobby/{lobbies[0]}")
        py = await twin.py.delete(f"/lobby/{lobbies[1]}")
        same(go, py, "закрытие")
        await agree(seats, "лобби закрыто")
        # Первого уже выгнали снятым приглашением: ему не пишут.
        assert len(master.go.closed) == 1 and not a.go.closed
        go = await twin.person.http.delete(f"/lobby/{lobbies[0]}")
        py = await twin.py.delete(f"/lobby/{lobbies[1]}")
        same(go, py, "закрытие ещё раз")

        # Закрытие из сокета.
        go, py = await twin.both("POST", "/lobby", json={"name": "На минуту", "max_players": 2})
        short = (go.json()["id"], py.json()["id"])
        door = await twin_seat(gm, short, "master")
        await door.send("close_lobby")
        await asyncio.wait_for(asyncio.gather(door.go.ws.wait_closed(), door.py.ws.wait_closed()), 5)
        assert door.go.closed and door.py.closed and door.go.ws.close_code == door.py.ws.close_code
        late = await twin_seat(gm, short, "master")
        assert late.go.closed and late.py.closed and not late.go.state and not late.py.state
    finally:
        for seat in seats:
            await seat.close()
        for client in (twin, stranger, guest):
            await client.close()
        await p3.close()
        await other.close()
        await table.close()


async def test_lobby_tells_the_bot(server):
    """Лобби на Go шлёт боту те же события, что Python: новое лобби, приглашение, заказ заявки."""
    import asyncio

    import aio_pika

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    prep = await world.build_scenario(gm)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    broker = await aio_pika.connect(server.rabbit_url)
    tg = {gm.id: 700000000 + uuid.uuid4().int % 1000000, player.id: 800000000 + uuid.uuid4().int % 1000000}
    try:
        for who, number in tg.items():
            await conn.execute('UPDATE "user" SET telegram_id = $2 WHERE id = $1', uuid.UUID(who), number)
        channel = await broker.channel()
        exchange = await channel.declare_exchange("rpg.events", aio_pika.ExchangeType.DIRECT, durable=True)
        queue = await channel.declare_queue("bot.notify", durable=True)
        await queue.bind(exchange, routing_key="bot.notify")
        await queue.purge()

        async def events(count: int) -> list[dict]:
            got: list[dict] = []
            deadline = asyncio.get_running_loop().time() + 10
            while len(got) < count and asyncio.get_running_loop().time() < deadline:
                message = await queue.get(no_ack=True, fail=False)
                if message is None:
                    await asyncio.sleep(0.1)
                    continue
                assert message.delivery_mode == aio_pika.DeliveryMode.PERSISTENT and message.expiration
                got.append(json.loads(message.body))
            return got

        lobby = await gm.post("/lobby", {"name": "Для бота", "max_players": 3})
        assert await events(1) == [{"event": "lobby_created", "lobby_id": lobby["id"], "lobby_name": "Для бота",
                                    "telegram_id": tg[gm.id]}]
        seat = await gm.lobby(lobby["id"], "master")
        await seat.send("invite_user", invite_user_id=player.id)
        await stand.eventually(lambda: seat.state.get("invited_users"), what="приглашение")
        assert await events(1) == [{"event": "lobby_invited", "telegram_id": tg[player.id], "lobby_id": lobby["id"],
                                    "lobby_name": "Для бота", "master_name": gm.name,
                                    "next_path": f"/lobby/{lobby['id']}"}]
        await seat.send("select_scenario", scenario_id=prep.id)
        await stand.eventually(lambda: seat.state.get("scenario"), what="сценарий")
        app = await gm.post(f"/lobby/{lobby['id']}/character_application", {"user_id": player.id})
        assert await events(1) == [{"event": "application_requested", "telegram_id": tg[player.id],
                                    "application_id": app["id"], "lobby_name": "Для бота", "master_name": gm.name,
                                    "next_path": f"/applications/{app['id']}"}]
        await seat.close()
    finally:
        await broker.close()
        await conn.close()
        await gm.close()
        await player.close()


def pictures(value: Any) -> Any:
    """Файл картинки у каждой стороны назван по своему владельцу и времени."""
    import re

    if isinstance(value, dict):
        return {k: pictures(v) for k, v in value.items()}
    if isinstance(value, (list, tuple)):
        return type(value)(pictures(v) for v in value)
    if isinstance(value, str):
        return re.sub(r"/application/(icon|img)/[^\"]+", r"/application/\1/FILE", value)
    return value


async def test_player_application_edit_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    other = await stand.Person(server, name("другой")).sign_up()
    me, them = Twin(player), Twin(other)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    png = b"\x89PNG\r\n\x1a\n" + b"0" * 32
    files = {"icon_file": ("i.png", png, "image/png"), "img_file": ("big.webp", png, "image/webp")}
    cols = """SELECT pc.name, pc.short_desc, pc.tags::text, pc.data::jsonb, pc.icon_url, pc.img_url FROM player_character pc
              JOIN character_application a ON a.player_character_id = pc.id WHERE a.id = $1"""

    async def rows_alike(ours: str, theirs: str, what: str) -> None:
        rows = [pictures(dict(await conn.fetchrow(cols, uuid.UUID(x)))) for x in (ours, theirs)]
        rows = [r | {"tags": json.loads(r["tags"])} for r in rows]
        assert rows[0] == rows[1], f"{what}: персонаж\n{differ(rows[0], rows[1])}"

    def alike_twins(go: httpx.Response, py: httpx.Response, what: str) -> None:
        a, b = pictures(twin_mask(shape(go))), pictures(twin_mask(shape(py)))
        assert a == b, f"{what}:\n{differ(a, b)}"

    try:
        body = {"rule_id_str": "dungeon_world", "name": "Лучник", "tags": ["эльф"], "data": {"hp": 7}, "reviewer_id": gm.id}
        ours = (await player.post("/applications", body))["id"]
        theirs = (await player.post("/applications", body))["id"]

        # Правка черновика: поля, адреса, файлы.
        for what, (form, sent) in {
            "поля": ({"name": "Лучница", "short_desc": "меткая", "tags": ["эльф", "лук"], "data": {"z": 1, "a": 2},
                      "player_comment": None, "items_wish": "стрелы"}, None),
            "адрес картинки": ({"name": "Лучница", "icon_url": "http://example.com/i.png", "img_url": "https://example.com"}, None),
            "файлы": ({"name": "Лучница"}, files),
            "только имя": ({"name": "Лучница 2"}, None),
        }.items():
            data = {"data": json.dumps(form)}
            go = await player.http.put(f"/applications/{ours}", data=data, files=sent)
            py = await me.py.put(f"/applications/{theirs}", data=data, files=sent)
            alike_twins(go, py, what)
            await rows_alike(ours, theirs, what)
        for what, (client, path, data) in {
            "без data": (me, f"/applications/{ours}", {}),
            "чужая": (them, f"/applications/{ours}", {"data": json.dumps({"name": "x"})}),
            "нет заявки": (me, f"/applications/{uuid.uuid4()}", {"data": json.dumps({"name": "x"})}),
            "не id": (me, "/applications/abc", {"data": "{}"}),
        }.items():
            go, py = await client.both("PUT", path, data=data)
            same(go, py, what)

        # Фото заявки: адрес, сброс, файл; статус не мешает.
        for what, (form, sent) in {
            "адрес": ({"icon_url": "https://example.com/new.png"}, None),
            "сброс портрета": ({"clear_img": True}, None),
            "файл важнее адреса": ({"icon_url": "https://example.com/x.png"}, {"icon_file": files["icon_file"]}),
            "без data": (None, None),
        }.items():
            data = {"data": json.dumps(form)} if form is not None else {}
            go = await player.http.put(f"/applications/{ours}/photos", data=data, files=sent)
            py = await me.py.put(f"/applications/{theirs}/photos", data=data, files=sent)
            alike_twins(go, py, f"фото: {what}")
            await rows_alike(ours, theirs, f"фото: {what}")
        go, py = await them.both("PUT", f"/applications/{ours}/photos", data={"data": "{}"})
        same(go, py, "фото чужой заявки")

        # Отправленную заявку игрок не правит.
        for app in (ours, theirs):
            await player.post(f"/applications/{app}/submit")
        go = await player.http.put(f"/applications/{ours}", data={"data": json.dumps({"name": "x"})})
        py = await me.py.put(f"/applications/{theirs}", data={"data": json.dumps({"name": "x"})})
        same(go, py, "отправленная")

        # Фото по персонажу: свой через заявку, чужой, неизвестный.
        heroes = [str(await conn.fetchval("SELECT player_character_id FROM character_application WHERE id = $1", uuid.UUID(x)))
                  for x in (ours, theirs)]
        for what, form in {"адрес": {"img_url": "https://example.com/p.png"}, "сброс": {"clear_icon": True}}.items():
            data = {"data": json.dumps(form)}
            go = await player.http.put(f"/applications/by-character/{heroes[0]}/photos", data=data)
            py = await me.py.put(f"/applications/by-character/{heroes[1]}/photos", data=data)
            alike_twins(go, py, f"по персонажу: {what}")
            await rows_alike(ours, theirs, f"по персонажу: {what}")
        for what, (client, hero) in {"чужой": (them, heroes[0]), "нет": (me, str(uuid.uuid4())), "не id": (me, "abc")}.items():
            go, py = await client.both("PUT", f"/applications/by-character/{hero}/photos", data={"data": "{}"})
            same(go, py, f"по персонажу: {what}")
    finally:
        await conn.close()
        for client in (me, them):
            await client.close()
        for p in (gm, player, other):
            await p.close()


async def test_new_photo_reaches_the_open_lobby(server):
    """Фото персонажа из заявки сразу видно в открытом лобби, без перезахода."""
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    try:
        prep = await world.build_scenario(gm)
        app = (await player.post("/applications", {"rule_id_str": "dungeon_world", "name": "Лучник",
                                                   "data": {}, "reviewer_id": gm.id}))["id"]
        await gm.post(f"/master/applications/{app}/approve-and-create")
        lobby = await gm.post("/lobby", {"name": "Фото", "max_players": 3})
        master = await gm.lobby(lobby["id"], "master")
        await master.send("set_lobby_open", is_open=True)
        await master.send("select_scenario", scenario_id=prep.id)
        await stand.eventually(lambda: master.state.get("scenario"), what="сценарий")
        seat = await player.lobby(lobby["id"], "user")
        await seat.send("user_become_player", player={"name": player.name})
        await stand.eventually(lambda: master.state.get("players"), what="игрок")
        seat.role = "player"
        await seat.send("select_application_character", application_id=app)
        await stand.eventually(lambda: master.state.get("imported_characters"), what="персонаж из заявки")
        done = await player.http.put(f"/applications/{app}/photos",
                                     data={"data": json.dumps({"icon_url": "https://example.com/face.png"})})
        assert done.status_code == 200, done.text
        await stand.eventually(lambda: master.state["imported_characters"][0]["icon_url"] == "https://example.com/face.png",
                               what="новое фото в лобби")
        await seat.close()
        await master.close()
    finally:
        await gm.close()
        await player.close()


async def test_bot_lobbies_answer_like_python(server):
    from test_auth import service_token

    tail = uuid.uuid4().int % 10**9
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    novice = await stand.Person(server, name("новичок")).sign_up()
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    bot = await service_token(server, "telegram-bot", "dev-auth-bot")
    bridge = await service_token(server, "table-bridge", "dev-table-bridge")
    go_http = httpx.AsyncClient(base_url=server.http, timeout=30)
    py_http = httpx.AsyncClient(base_url=f"http://127.0.0.1:{server.python_port}", timeout=30)

    async def both(method: str, path: str, headers: dict | None = None, **kwargs: Any):
        return (await go_http.request(method, path, headers=headers, **kwargs),
                await py_http.request(method, path, headers=headers, **kwargs))

    def lobby_free(body: Any) -> Any:
        if isinstance(body, dict) and isinstance(body.get("lobby"), dict):
            return body | {"lobby": {k: v for k, v in body["lobby"].items() if k != "id"}}
        return body

    try:
        for who, (tg, nick) in {gm.id: (tail, f"Gm{tail}"), player.id: (tail + 1, f"pl{tail}"),
                                novice.id: (None, f"nov{tail}")}.items():
            await conn.execute('UPDATE "user" SET telegram_id = $2, tg = $3 WHERE id = $1', uuid.UUID(who), tg, nick)
        as_person = {"Authorization": f"Bearer {gm.http.cookies['access_token']}"}
        for what, headers in {"без токена": None, "кривой": {"Authorization": "Bearer abc"},
                              "не bearer": {"Authorization": "Basic abc"}, "человек": as_person, "чужой сервис": bridge}.items():
            go, py = await both("POST", "/bot/lobbies", headers, json={"master_telegram_id": tail})
            same(go, py, f"вход: {what}")
            go, py = await both("PUT", f"/bot/lobbies/{uuid.uuid4()}/topic", headers, json={"topic_id": 1})
            same(go, py, f"тема, вход: {what}")

        made: list[tuple[str, str]] = []
        for what, body in {
            "с игроками": {"master_telegram_id": tail, "lobby_name": " Вечер ", "chat_id": -100123, "thread_id": 0,
                           "tg_usernames": [f"@PL{tail}", "nobody_here", f"gm{tail}", f"pl{tail}", " ", f"Nov{tail}"]},
            "без имени": {"master_telegram_id": str(tail), "master_username": "кто-то"},
            "по нику": {"master_telegram_id": 1, "master_username": f"@nov{tail}"},
            "по чужому нику": {"master_telegram_id": 1, "master_username": f"pl{tail}"},
            "незнакомец": {"master_telegram_id": 2},
            "без мастера": {},
            "кривые": {"master_telegram_id": "x", "lobby_name": "x" * 301, "tg_usernames": "a", "chat_id": 1.5},
            "много ников": {"master_telegram_id": tail, "tg_usernames": [str(i) for i in range(51)]},
            "не объект": ["x"],
        }.items():
            go, py = await both("POST", "/bot/lobbies", bot, json=body)
            a, b = shape(go), shape(py)
            assert (a[0], lobby_free(a[1])) == (b[0], lobby_free(b[1])), f"{what}:\n{differ(a, b)}"
            if go.status_code == 200 and go.json().get("lobby"):
                made.append((go.json()["lobby"]["id"], py.json()["lobby"]["id"]))
        assert made, "лобби не создалось"

        # В Redis одно и то же лобби, кроме id и времени.
        import redis.asyncio as aredis
        rdb = aredis.from_url(f"redis://redis:6379/{stand.REDIS_DB}")
        for ours, theirs in made:
            docs = [await rdb.json().get(f"lobby:{x}") for x in (ours, theirs)]
            docs = [{k: v for k, v in d.items() if k not in ("id", "created_at")} for d in docs]
            assert docs[0] == docs[1], differ(docs[0], docs[1])
        await rdb.aclose()

        ours, theirs = made[0]
        for what, (lobby_ids, body) in {"тема": ((ours, theirs), {"topic_id": "7"}),
                                        "нет лобби": ((str(uuid.uuid4()),) * 2, {"topic_id": 7}),
                                        "кривая": ((ours, theirs), {"topic_id": None}),
                                        "без тела": ((ours, theirs), None)}.items():
            go = await go_http.put(f"/bot/lobbies/{lobby_ids[0]}/topic", headers=bot, json=body)
            py = await py_http.put(f"/bot/lobbies/{lobby_ids[1]}/topic", headers=bot, json=body)
            same(go, py, f"тема: {what}")
    finally:
        await go_http.aclose()
        await py_http.aclose()
        await conn.close()
        for p in (gm, player, novice):
            await p.close()


def ordered_json(text: str) -> Any:
    """JSON с порядком ключей: объект — кортеж пар."""
    return json.loads(text, object_pairs_hook=tuple)


async def copy_dump(conn: asyncpg.Connection, sid: str, source: str) -> dict[str, list]:
    """Всё содержимое копии сценария. Новые id заменены на «копию такого-то», случайные убраны."""
    s, src = uuid.UUID(sid), uuid.UUID(source)

    async def q(sql: str, *args: Any) -> list[dict]:
        return [dict(ordered_json(r[0])) for r in await conn.fetch(f"SELECT row_to_json(t)::text FROM ({sql}) t", *args)]

    out: dict[str, list] = {"scenario": await q("SELECT * FROM scenario WHERE id = $1", s)}
    for t in ("obstacle", "location", "npc", "game_item", "note", "counter", "story_beat", "scene_exposure",
              "scenario_todo", "scenario_tag", "front", "inventory", "scenario_entity_pack_link", "scenario_name_pack_link"):
        out[t] = await q(f"SELECT * FROM {t} WHERE scenario_id = $1", s)
    out["player_character"] = await q("""SELECT pc.* FROM player_character pc
        JOIN character_scenario cs ON cs.character_id = pc.id WHERE cs.scenario_id = $1""", s)
    out["character_scenario"] = await q("SELECT * FROM character_scenario WHERE scenario_id = $1", s)

    def ids(t: str) -> list[uuid.UUID]:
        return [uuid.UUID(r["id"]) for r in out[t]]

    out["map_object_polygon"] = await q("SELECT * FROM map_object_polygon WHERE source_location_id = ANY($1::uuid[])",
                                        ids("location"))
    out["wallet"] = await q("SELECT * FROM wallet WHERE character_id = ANY($1::uuid[])", ids("player_character"))
    out["inventory_item"] = await q("SELECT * FROM inventory_item WHERE inventory_id = ANY($1::uuid[])", ids("inventory"))
    out["item_ownership"] = await q("""SELECT * FROM item_ownership WHERE owner_item_id = ANY($1::uuid[])
        OR npc_id = ANY($2::uuid[]) OR character_id = ANY($3::uuid[])""", ids("game_item"), ids("npc"), ids("player_character"))
    for t in ("story_beat_location", "story_beat_npc"):
        out[t] = await q(f"SELECT * FROM {t} WHERE story_beat_id = ANY($1::uuid[])", ids("story_beat"))
    for t in ("scene_exposure_npc", "scene_exposure_item", "scene_exposure_obstacle", "scene_exposure_template_npc",
              "scene_exposure_template_item", "scene_exposure_audio"):
        out[t] = await q(f"SELECT * FROM {t} WHERE scene_exposure_id = ANY($1::uuid[])", ids("scene_exposure"))
    for t in ("front_member", "front_wiki_note"):
        out[t] = await q(f"SELECT * FROM {t} WHERE front_id = ANY($1::uuid[])", ids("front"))

    # Свой набор шаблонов копии мастеру: его нет у источника.
    packs = [uuid.UUID(r["pack_id"]) for r in out["scenario_entity_pack_link"]]
    old = {r["pack_id"] for r in await conn.fetch("SELECT pack_id FROM scenario_entity_pack_link WHERE scenario_id = $1", src)}
    fresh = [p for p in packs if p not in old]
    out["entity_pack"] = await q("SELECT * FROM entity_pack WHERE id = ANY($1::uuid[])", fresh)
    out["entity_pack_member"] = await q("SELECT * FROM entity_pack_member WHERE pack_id = ANY($1::uuid[])", fresh)
    members = [uuid.UUID(r["entity_id"]) for r in out["entity_pack_member"]]
    for t in ("npc", "game_item", "player_character"):
        out[f"tpl_{t}"] = await q(f"SELECT * FROM {t} WHERE id = ANY($1::uuid[])", members)
    out["tpl_item_ownership"] = await q("""SELECT * FROM item_ownership WHERE owner_item_id = ANY($1::uuid[])
        OR npc_id = ANY($1::uuid[]) OR character_id = ANY($1::uuid[])""", members)

    names: dict[str, str] = {sid: "SCENARIO"}
    names.update({str(p): "NEWPACK" for p in fresh})
    for rows in out.values():
        for r in rows:
            if r.get("source_entity_id") and r.get("id"):
                names[r["id"]] = f"copy:{r['source_entity_id']}"
    for t in ("npc", "game_item"):
        for r in out[t]:
            if not r.get("source_entity_id"):
                names[r["id"]] = f"new:{t}:{r['name']}"
    for r in out["scenario_tag"]:
        names[r["id"]] = f"tag:{r['key']}"
    for r in out["front"]:
        names[r["id"]] = f"front:{r['name']}"
    for t in ("tpl_npc", "tpl_game_item", "tpl_player_character"):
        for r in out[t]:
            names[r["id"]] = f"{t}:{r['name']}"
    for r in out["inventory"]:
        owner = names.get(r["character_id"] or r["npc_id"] or "", "общий")
        names[r["id"]] = f"inv:{owner}:{r['name']}:{r['sort_order']}"

    def sub(v: Any) -> Any:
        if isinstance(v, str):
            return names.get(v, v)
        if isinstance(v, tuple):
            return tuple((k, sub(x)) for k, x in v)
        if isinstance(v, list):
            return [sub(x) for x in v]
        return v

    random = {"created", "edited_at", "changed_at", "membership_token"}
    result: dict[str, list] = {}
    for t, rows in out.items():
        clean = []
        for r in rows:
            row = {k: sub(v) for k, v in r.items() if k not in random}
            if "id" in row and row["id"] == r.get("id") and r["id"] not in names:
                del row["id"]  # строка связи: id у каждой стороны свой
            clean.append(row)
        result[t] = sorted(clean, key=lambda x: json.dumps(x, ensure_ascii=False, sort_keys=True, default=str))
    return result


def same_dump(go: dict, py: dict, what: str) -> None:
    for t in py:
        assert go[t] == py[t], f"{what}: {t}:\n{differ(go[t], py[t])}"


async def enrich_for_clone(conn: asyncpg.Connection, prep: world.Scenario) -> None:
    """Всё, что умеет копировать клонер, и чего нет в обычной заготовке."""
    s = uuid.UUID(prep.id)
    u = lambda x: uuid.UUID(x)  # noqa: E731
    bran, goblin, wolf, elder = u(prep.heroes["Бран"]), u(prep.npcs["Гоблин"]), u(prep.npcs["Волк"]), u(prep.npcs["Староста"])
    village, forest, rumor = u(prep.places["деревня"]), u(prep.places["лес"]), u(prep.notes["Слух"])
    torch, chest = u(prep.items["Факел"]), u(prep.items["Сундук"])
    # Пустое время начала Python заменил бы временем старта своего процесса: задаём своё.
    await conn.execute("""UPDATE scenario SET tags = '[]', data = '{"b": 1, "a": [1, 2]}',
        scenario_starts_at = '2020-01-01T10:00:00Z' WHERE id = $1""", s)
    await conn.execute("""UPDATE npc SET data = '{"z": 1, "rule_id_str": "old", "a": {"y": 2, "x": 3}}' WHERE id = $1""", wolf)
    await conn.execute("UPDATE npc SET data = '{}', tags = '[\"лес\"]' WHERE id = $1", goblin)
    await conn.execute("UPDATE npc SET data = NULL WHERE id = $1", elder)
    await conn.execute("UPDATE player_character SET location_id = $2 WHERE id = $1", bran, village)
    await conn.execute("""INSERT INTO counter (id, name, description, tags, value, min_value, max_value, scenario_id, character_id)
        VALUES ($1, 'Тревога', 'растёт', '[]', 2, 0, 6, $2, $3), ($4, 'Время', NULL, NULL, 0, NULL, NULL, $2, NULL)""",
                       uuid.uuid4(), s, bran, uuid.uuid4())
    child = uuid.uuid4()
    await conn.execute("""INSERT INTO note (id, parent_note_id, sort_order, name, text, tags, scenario_id)
        VALUES ($1, $2, 1, 'Подробности', 'тише', '[]', $3)""", child, rumor, s)
    root, beat = uuid.uuid4(), uuid.uuid4()
    await conn.execute("""INSERT INTO story_beat (id, scenario_id, name, order_num, text_for_master, tags, parent_story_beat_id)
        VALUES ($1, $3, 'Завязка', 0, 'начало', '[]', NULL), ($2, $3, 'Засада', 1, 'в лесу', '["лес"]', $1)""", root, beat, s)
    await conn.execute("INSERT INTO story_beat_location VALUES ($1, $2)", beat, forest)
    await conn.execute("INSERT INTO story_beat_npc VALUES ($1, $2)", beat, goblin)
    se = uuid.uuid4()
    await conn.execute("""INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, story_beat_id)
        VALUES ($1, $2, 'Нападение', 3, '[]', $3)""", se, s, beat)
    await conn.execute("INSERT INTO scene_exposure_npc VALUES ($1, $2)", se, wolf)
    await conn.execute("""INSERT INTO scenario_todo (id, scenario_id, element_type, element_id, element_name, text, priority,
            is_done, created_at, updated_at)
        VALUES ($1, $2, 'npc', $3, 'Волк', 'дописать', 'high', false, now() - interval '1 day', now()),
               ($4, $2, 'other', $5, NULL, 'чужое', 'low', true, now(), now())""",
                       uuid.uuid4(), s, wolf, uuid.uuid4(), uuid.uuid4())
    tag, front, manual = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
    await conn.execute("""INSERT INTO scenario_tag (id, scenario_id, key, label, kind) VALUES
        ($1, $3, 'культ', 'Культ', 'front'), ($2, $3, 'лес', 'Лес', 'manual')""", tag, manual, s)
    await conn.execute("""INSERT INTO front (id, scenario_id, name, description_for_master, color, tag_id)
        VALUES ($1, $2, 'Культ', 'тайна', '#112233', $3)""", front, s, tag)
    await conn.execute("UPDATE scenario_tag SET front_id = $1 WHERE id = $2", front, tag)
    await conn.execute("INSERT INTO front_member (id, front_id, entity_type, entity_id) VALUES ($1, $2, 'npc', $3)",
                       uuid.uuid4(), front, goblin)
    await conn.execute("INSERT INTO front_wiki_note (id, front_id, note_id, sort_order) VALUES ($1, $2, $3, 2)",
                       uuid.uuid4(), front, rumor)
    shared = uuid.uuid4()
    await conn.execute("""INSERT INTO inventory (id, scenario_id, name, data, open_to_players, is_default, sort_order,
            membership_token, version, changed_at)
        VALUES ($1, $2, 'Склад', '{"note": "общий"}', true, false, 1, $3, 4, now())""", shared, s, uuid.uuid4())
    await conn.execute("""INSERT INTO inventory_item (id, inventory_id, item_id, qty, equipped, stack_key)
        VALUES ($1, $2, $3, 3, false, $4)""", uuid.uuid4(), shared, torch, uuid.uuid4())
    await conn.execute("INSERT INTO item_ownership (id, item_id, owner_item_id, qty, equipped) VALUES ($1, $2, $3, 2, false)",
                       uuid.uuid4(), torch, chest)
    await conn.execute("""INSERT INTO wallet (id, character_id, data, version, changed_at)
        VALUES ($1, $2, '{"coin": 5, "bar": 1}', 7, now())""", uuid.uuid4(), bran)


async def fill_primary_pack(conn: asyncpg.Connection, prep: world.Scenario) -> None:
    """Шаблоны в основном наборе: копия мастеру получает их копии, а заготовка сцены — ссылку на копию."""
    s = uuid.UUID(prep.id)
    se = await conn.fetchval("SELECT id FROM scene_exposure WHERE scenario_id = $1 AND name = 'Нападение'", s)
    pack = await conn.fetchval("SELECT pack_id FROM scenario_entity_pack_link WHERE scenario_id = $1 ORDER BY order_num LIMIT 1", s)
    ogre, rope, merc = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
    await conn.execute("""INSERT INTO npc (id, name, data, tags) VALUES ($1, 'Огр', '{"hp": 12}', '["злой"]')""", ogre)
    await conn.execute("""INSERT INTO game_item (id, name, data, tags) VALUES ($1, 'Канат', NULL, '["template"]')""", rope)
    await conn.execute("""INSERT INTO player_character (id, name, data, tags, bound_user_id)
        VALUES ($1, 'Наёмник', '{"rule_id_str": "x", "hp": 3}', NULL, NULL)""", merc)
    await conn.execute("""INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id) VALUES
        ($1, $4, 'npc', $5), ($2, $4, 'game_item', $6), ($3, $4, 'player_character', $7)""",
                       uuid.uuid4(), uuid.uuid4(), uuid.uuid4(), pack, ogre, rope, merc)
    knife = uuid.uuid4()
    await conn.execute("""INSERT INTO game_item (id, name, data, tags) VALUES ($1, 'Нож', '{}', '[]')""", knife)
    await conn.execute("INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id) VALUES ($1, $2, 'game_item', $3)",
                       uuid.uuid4(), pack, knife)
    await conn.execute("""INSERT INTO item_ownership (id, item_id, npc_id, character_id, qty, equipped)
        VALUES ($1, $2, $3, NULL, 2, true), ($4, $5, NULL, $6, 1, false)""", uuid.uuid4(), rope, ogre, uuid.uuid4(), knife, merc)
    await conn.execute("""INSERT INTO scene_exposure_template_npc (id, scene_exposure_id, template_npc_id, qty)
        VALUES ($1, $2, $3, 4)""", uuid.uuid4(), se, ogre)


async def test_clone_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        await enrich_for_clone(conn, prep)

        # Первый запуск: ответ и всё содержимое копии.
        go, py = await twin.both("POST", "/launched-scenarios/launch", json={"prep_scenario_id": prep.id, "name": "Копия"})
        assert go.status_code == py.status_code == 200, (go.text, py.text)

        def launched(body: dict) -> dict:
            return {"launched_scenario": {k: v for k, v in body["launched_scenario"].items() if k not in ("id", "created")},
                    "default_party": {k: v for k, v in body["default_party"].items() if k not in ("id", "launched_scenario_id")}}

        assert launched(go.json()) == launched(py.json())
        a, b = go.json()["launched_scenario"]["id"], py.json()["launched_scenario"]["id"]
        same_dump(await copy_dump(conn, a, prep.id), await copy_dump(conn, b, prep.id), "запуск")
        dump = await copy_dump(conn, a, prep.id)
        assert len(dump["npc"]) == 3 and len(dump["scene_exposure"]) == 2 and len(dump["front_member"]) == 1, dump
        assert dump["wallet"] and dump["inventory_item"] and dump["story_beat_location"], dump

        for what, body in {"без имени": {"prep_scenario_id": prep.id}, "пустое имя": {"prep_scenario_id": prep.id, "name": ""},
                           "режим": {"prep_scenario_id": prep.id, "launch_mode": "single"}}.items():
            go, py = await twin.both("POST", "/launched-scenarios/launch", json=body)
            assert go.status_code == py.status_code == 200, what
            assert launched(go.json()) == launched(py.json()), what
        for what, (client, body) in {
            "чужой": (stranger, {"prep_scenario_id": prep.id}), "игрок": (guest, {"prep_scenario_id": prep.id}),
            "нет": (twin, {"prep_scenario_id": str(uuid.uuid4())}), "копия": (twin, {"prep_scenario_id": a}),
            "без id": (twin, {"name": "x"}), "кривой id": (twin, {"prep_scenario_id": "x"}),
            "не строка": (twin, {"prep_scenario_id": prep.id, "name": 1, "launch_mode": None}),
            "не объект": (twin, [1]), "пусто": (twin, None),
        }.items():
            go, py = await client.both("POST", "/launched-scenarios/launch", json=body)
            same(go, py, f"запуск: {what}")

        # Копия мастеру: со своим набором шаблонов.
        for what, kwargs in {"с именем": {"json": {"name": "Дубль"}}, "пустое тело": {"json": {}}, "без тела": {},
                             "null": {"json": None}}.items():
            go, py = await twin.both("POST", f"/scenarios/{prep.id}/duplicate", **kwargs)
            assert go.status_code == py.status_code == 201, (what, go.text, py.text)
            strip = lambda body: {k: v for k, v in body.items() if k not in ("id", "created")}  # noqa: E731
            assert strip(go.json()) == strip(py.json()), f"копия: {what}:\n{differ(strip(go.json()), strip(py.json()))}"
            same_dump(await copy_dump(conn, go.json()["id"], prep.id), await copy_dump(conn, py.json()["id"], prep.id),
                      f"копия: {what}")

        # Шаблоны основного набора: Python тут падает (tags передаётся дважды), Go копирует.
        await fill_primary_pack(conn, prep)
        go = await gm.http.post(f"/scenarios/{prep.id}/duplicate", json={"name": "С шаблонами"})
        assert go.status_code == 201, go.text
        dump = await copy_dump(conn, go.json()["id"], prep.id)
        assert [p["tags"] for p in dump["entity_pack"]] == [["default"]], dump["entity_pack"]
        tpl = {r["name"]: r for t in ("tpl_npc", "tpl_game_item", "tpl_player_character") for r in dump[t]}
        assert set(tpl) == {"Огр", "Канат", "Нож", "Наёмник"}, tpl
        assert tpl["Огр"]["tags"] == ["злой", "template"] and tpl["Наёмник"]["tags"] == ["template"]
        assert tpl["Канат"]["tags"] == ["template"] and tpl["Канат"]["data"] is None
        assert tpl["Огр"]["data"] == (("hp", 12), ("rule_id_str", "dungeon_world"))
        assert tpl["Наёмник"]["data"] == (("rule_id_str", "dungeon_world"), ("hp", 3))
        assert all(r["scenario_id"] is None and r["source_entity_id"] is None for r in tpl.values() if "scenario_id" in r)
        assert sorted((r["entity_kind"], r["entity_id"]) for r in dump["entity_pack_member"]) == sorted([
            ("npc", "tpl_npc:Огр"), ("game_item", "tpl_game_item:Канат"), ("game_item", "tpl_game_item:Нож"),
            ("player_character", "tpl_player_character:Наёмник")])
        assert sorted((r["item_id"], r["npc_id"], r["character_id"], r["qty"]) for r in dump["tpl_item_ownership"]) == sorted([
            ("tpl_game_item:Канат", "tpl_npc:Огр", None, 2), ("tpl_game_item:Нож", None, "tpl_player_character:Наёмник", 1)])
        assert ("tpl_npc:Огр", 4) in [(r["template_npc_id"], r["qty"]) for r in dump["scene_exposure_template_npc"]]

        for what, (client, path, kwargs) in {
            "чужой": (stranger, prep.id, {}), "игрок": (guest, prep.id, {}), "нет": (twin, str(uuid.uuid4()), {}),
            "снимок": (twin, a, {}), "кривой id": (twin, "abc", {"json": {"name": 1}}),
            "имя не строка": (twin, prep.id, {"json": {"name": 1}}), "не объект": (twin, prep.id, {"json": [1]}),
        }.items():
            go, py = await client.both("POST", f"/scenarios/{path}/duplicate", **kwargs)
            same(go, py, f"копия: {what}")
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        for p in (gm, other, player):
            await p.close()


async def ready_lobby(table: world.Table, *, launched: str | None = None, tags: list[str] | None = None,
                      name: str = "Вечер") -> tuple[str, list]:
    """Лобби, готовое к старту: сценарий выбран, оба игрока с персонажами и готовы."""
    from stand import eventually
    lobby = (await table.gm.post("/lobby", {"name": name, "max_players": 4}))["id"]
    gm = await table.gm.lobby(lobby, "master")
    await gm.send("set_lobby_open", is_open=True)
    await eventually(lambda: gm.state.get("is_open"), what="лобби открыто")
    if launched:
        await gm.send("select_launched_scenario", launched_scenario_id=launched)
    else:
        await gm.send("select_scenario", scenario_id=table.prep.id)
    await eventually(lambda: gm.state.get("scenario"), what="сценарий выбран")
    if tags is not None:
        await gm.send("select_tags", tags=tags)
        await eventually(lambda: gm.state["session_tags"] == tags, what="теги игры")
    sockets = [gm]
    for person, hero in ((table.p1, "Бран"), (table.p2, "Искра")):
        seat = await person.lobby(lobby, "user")
        sockets.append(seat)
        await seat.send("user_become_player", player={"name": person.name})

        def me(p=person) -> dict | None:
            return next((x for x in gm.state.get("players") or [] if x["user"]["id"] == p.id), None)

        await eventually(me, what="стал игроком")
        seat.role = "player"
        if not me().get("character_id"):
            await seat.send("select_character", character_id=table.prep.heroes[hero])
            await eventually(lambda: me().get("character_id"), what="персонаж выбран")
        await seat.send("player_ready", is_ready=True)
        await eventually(lambda: me().get("is_ready"), what="готов")
    return lobby, sockets


async def game_state(conn: asyncpg.Connection, session: str, extra: dict[str, str] | None = None) -> dict:
    """Игра, её игроки и состояние стола в Redis: новые id заменены на то, из чего они сделаны."""
    import redis.asyncio as aioredis
    s = uuid.UUID(session)
    gs = dict(await conn.fetchrow("""SELECT g.name, g.master_id::text, g.is_active, g.status::text, g.campaign_id::text,
            g.campaign_step_index, g.prior_session_id::text, g.default_tags::text, g.telegram_chat_id, g.telegram_thread_id,
            g.launched_scenario_id::text AS launched, g.scenario_id::text AS scenario, p.name AS party, p.filter_tags::text AS party_tags,
            p.id::text AS party_id
        FROM game_session g LEFT JOIN scenario_party p ON p.id = g.party_id WHERE g.id = $1""", s))
    launched = gs["launched"]
    names = {session: "SESSION", launched: "LAUNCHED", gs.pop("party_id"): "PARTY"}
    names.update(extra or {})
    for r in await conn.fetch("""SELECT pc.id::text, pc.source_entity_id::text FROM player_character pc
            JOIN character_scenario cs ON cs.character_id = pc.id WHERE cs.scenario_id = $1""", uuid.UUID(launched)):
        if r["source_entity_id"]:
            names[r["id"]] = f"copy:{r['source_entity_id']}"
    for r in await conn.fetch("SELECT id::text, source_entity_id::text FROM game_item WHERE scenario_id = $1", uuid.UUID(launched)):
        if r["source_entity_id"]:
            names[r["id"]] = f"copy:{r['source_entity_id']}"
    for r in await conn.fetch("""SELECT a.id::text, a.user_id::text, a.name FROM character_application a
            JOIN character_scenario cs ON cs.character_id = a.player_character_id WHERE cs.scenario_id = $1""", uuid.UUID(launched)):
        names[r["id"]] = f"app:{r['user_id']}:{r['name']}"
    players = [dict(r) for r in await conn.fetch("""SELECT id::text, user_id::text, name, color, icon_url, img_url,
            character_source_type, character_id::text, character_snapshot::text FROM player WHERE game_session_id = $1""", s)]
    for p in players:
        names[p.pop("id")] = f"player:{p['user_id']}"
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    try:
        runtime = json.loads(await client.execute_command("JSON.GET", f"launched:{launched}") or "null")
    finally:
        await client.aclose()

    def sub(v: Any, key: str = "") -> Any:
        if key in ("created_at", "joined_at", "captured_at"):
            return "TIME" if v else v
        if isinstance(v, str):
            return names.get(v, v)
        if isinstance(v, dict):
            return {k: sub(x, k) for k, x in v.items()}
        if isinstance(v, list):
            return [sub(x) for x in v]
        return v

    for p in players:
        p["character_snapshot"] = json.loads(p["character_snapshot"]) if p["character_snapshot"] else None
    gs.pop("launched"), gs.pop("scenario")
    if runtime:
        runtime["seen"] = sorted(runtime.get("seen") or [])
    return {"game": sub(gs), "players": sorted(sub(players), key=lambda p: p["user_id"]), "runtime": sub(runtime)}


async def python_start(twin: Twin, lobby: str) -> dict:
    done = await twin.py.post(f"/lobby/{lobby}/start")
    assert done.status_code == 200, done.text
    return done.json()


async def test_game_start_answers_like_python(server):
    from stand import eventually
    table = await world.Table(server).gather(extras=True)
    twin = Twin(table.gm)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    sockets: list = []
    try:
        await conn.execute("UPDATE scenario SET scenario_starts_at = '2020-01-01T10:00:00Z' WHERE id = $1", uuid.UUID(table.prep.id))
        tag = (await table.gm.post(f"/scenarios/{table.prep.id}/tags", {"key": "Порт", "label": "Порт"}))["key"]

        # Первый запуск: одно лобби стартует через Go, такое же — через Python.
        a, sa = await ready_lobby(table, tags=[tag])
        b, sb = await ready_lobby(table, tags=[tag])
        sockets += sa + sb
        await sa[0].send("start_session")
        await eventually(lambda: sa[0].session_id or sa[0].errors, timeout=20, what="старт через Go")
        assert sa[0].session_id, sa[0].errors
        go_session = sa[0].session_id
        for seat in sa[1:]:
            await eventually(lambda s=seat: s.session_id, what="игрок узнал о старте")
        py_session = (await python_start(twin, b))["message"]["session_id"]
        go, py = await game_state(conn, go_session), await game_state(conn, py_session)
        assert go == py, f"первый запуск:\n{differ(go, py)}"
        assert go["runtime"]["players"] and go["players"][0]["character_source_type"] == "scenario", go
        go_launched, py_launched = [str(await conn.fetchval("SELECT launched_scenario_id FROM game_session WHERE id = $1",
                                                            uuid.UUID(x))) for x in (go_session, py_session)]
        same_dump(await copy_dump(conn, go_launched, table.prep.id), await copy_dump(conn, py_launched, table.prep.id),
                  "копия первого запуска")
        # Комнату Переговорки сервис стола переносит из лобби в игру.
        import redis.asyncio as aioredis
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            assert await client.get(f"table:moved:{a}") == go_session
        finally:
            await client.aclose()

        # Пока игра идёт, вторая партия на ту же копию не садится.
        c, sc = await ready_lobby(table, launched=go_launched, name="Занято")
        sockets += sc
        await sc[0].send("start_session")
        await eventually(lambda: sc[0].errors, what="отказ Go")
        refused = (await python_start(twin, c))["error"]
        assert sc[0].errors[-1] == refused, (sc[0].errors, refused)
        assert refused["code"] == "concurrent_approach", refused

        # Второй подход к той же копии: мир остаётся, игра и игроки новые.
        for session in (go_session, py_session):
            done = await table.gm.http.post(f"/session/{session}/finish", json={"forced": False})
            assert done.status_code == 200, done.text
        a2, sa2 = await ready_lobby(table, launched=go_launched, name="Снова")
        b2, sb2 = await ready_lobby(table, launched=py_launched, name="Снова")
        sockets += sa2 + sb2
        await sa2[0].send("start_session")
        await eventually(lambda: sa2[0].session_id or sa2[0].errors, timeout=20, what="подход через Go")
        assert sa2[0].session_id, sa2[0].errors
        py_again = (await python_start(twin, b2))["message"]["session_id"]
        go, py = await game_state(conn, sa2[0].session_id), await game_state(conn, py_again)
        assert go == py, f"второй подход:\n{differ(go, py)}"

        # Не готов игрок — общий отказ; закрытая копия — текст Python.
        d, sd = await ready_lobby(table, launched=go_launched, name="Не готов")
        sockets += sd
        await sd[1].send("player_ready", is_ready=False)
        await eventually(lambda: not any(p.get("is_ready") for p in sd[0].state["players"]
                                         if p["user"]["id"] == table.p1.id), what="не готов")
        await sd[0].send("start_session")
        await eventually(lambda: sd[0].errors, what="отказ: не готов")
        assert sd[0].errors[-1] == (await python_start(twin, d))["error"]
    finally:
        for socket in sockets:
            await socket.close()
        await conn.close()
        await twin.close()
        await table.close()


async def test_campaign_start_answers_like_python(server):
    table = await world.Table(server).gather(extras=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger, guest = Twin(table.gm), Twin(other), Twin(table.p1)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    sockets: list = []
    try:
        await conn.execute("UPDATE scenario SET scenario_starts_at = '2020-01-01T10:00:00Z' WHERE id = $1", uuid.UUID(table.prep.id))
        final = (await table.gm.post("/scenarios", {"name": "Финал", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        body = {"name": "Сага", "scenarios": [{"scenario_id": table.prep.id, "order_num": 1},
                                             {"scenario_id": final, "order_num": 2}]}
        ours = (await table.gm.post("/campaigns", body))["id"]
        theirs = (await table.gm.post("/campaigns", body))["id"]
        names = {ours: "CAMPAIGN", theirs: "CAMPAIGN"}

        go, py = await twin.both("POST", f"/campaigns/{ours}/continue")
        same(go, py, "продолжить без переноса")
        for what, (client, path, sent) in {
            "чужой": (stranger, ours, {}), "игрок": (guest, ours, {}), "нет": (twin, str(uuid.uuid4()), {}),
            "не id": (twin, "abc", {"step_index": "x"}), "не объект": (twin, ours, [1]), "пусто": (twin, ours, None),
            "шаг мимо": (twin, ours, {"step_index": 5}), "нет лобби": (twin, ours, {"lobby_id": str(uuid.uuid4())}),
        }.items():
            go, py = await client.both("POST", f"/campaigns/{path}/start-session", json=sent)
            same(go, py, f"старт: {what}")
        foreign = (await other.post("/lobby", {"name": "Чужое", "max_players": 4}))["id"]
        go, py = await twin.both("POST", f"/campaigns/{ours}/start-session", json={"lobby_id": foreign})
        same(go, py, "старт: чужое лобби")

        # Шаг первый: у каждой кампании своё лобби с готовыми игроками.
        a, sa = await ready_lobby(table)
        b, sb = await ready_lobby(table)
        sockets += sa + sb
        go = await table.gm.http.post(f"/campaigns/{ours}/start-session", json={"lobby_id": a})
        py = await twin.py.post(f"/campaigns/{theirs}/start-session", json={"lobby_id": b})
        assert go.status_code == py.status_code == 200, (go.text, py.text)
        assert go.json().keys() == py.json().keys() and go.json()["msg_type"] == "session_started"
        gs, ps = go.json()["session_id"], py.json()["session_id"]
        mine, ref = await game_state(conn, gs, names), await game_state(conn, ps, names)
        assert mine == ref, f"шаг 1:\n{differ(mine, ref)}"
        assert mine["runtime"]["campaign_id"] == "CAMPAIGN" and mine["runtime"]["campaign_total_steps"] == 2
        rows = {r["id"]: r for r in await conn.fetch(
            "SELECT id::text, prep_scenario_id::text AS prep, launched_scenario_id IS NOT NULL AS launched FROM campaign "
            "WHERE id = ANY($1::uuid[])", [uuid.UUID(ours), uuid.UUID(theirs)])}
        assert (rows[ours]["prep"], rows[ours]["launched"]) == (rows[theirs]["prep"], rows[theirs]["launched"]) == \
            (table.prep.id, True), rows

        go, py = await twin.both("POST", f"/campaigns/{ours}/start-session", json={})
        same(go, py, "старт: копия занята")

        # Шаг второй: перенос сохранён на финише, продолжение собирает игроков из него.
        for session in (gs, ps):
            done = await table.gm.http.post(f"/session/{session}/finish", json={"forced": False})
            assert done.status_code == 200, done.text
        # Python тут падает: scheme.Player без icon_url и img_url не собирается. Go продолжает.
        go = await table.gm.http.post(f"/campaigns/{ours}/continue")
        assert go.status_code == 200, go.text
        mine = await game_state(conn, go.json()["session_id"], names)
        assert mine["game"]["name"] == "Сага — шаг 2" and mine["game"]["campaign_step_index"] == 1, mine["game"]
        assert mine["runtime"]["campaign_step_index"] == 1 and mine["runtime"]["campaign_name"] == "Сага"
        seats = {p["user_id"]: p for p in mine["players"]}
        assert set(seats) == {table.p1.id, table.p2.id}, seats
        assert all(p["character_id"] and p["character_source_type"] == "application" for p in seats.values()), seats
        assert all(p["character"] for p in mine["runtime"]["players"]), mine["runtime"]["players"]
    finally:
        for socket in sockets:
            await socket.close()
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        await other.close()
        await table.close()


async def test_campaign_carryover_answers_like_python(server):
    table = await world.Table(server).gather()
    twin = Twin(table.gm)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute("UPDATE scenario SET scenario_starts_at = '2020-01-01T10:00:00Z' WHERE id = $1", uuid.UUID(table.prep.id))
        body = {"name": "Перенос", "scenarios": [{"scenario_id": table.prep.id, "order_num": 1}]}
        ours, theirs = [(await table.gm.post("/campaigns", body))["id"] for _ in range(2)]
        carry = {
            "version": 2, "player_user_ids": [],
            "characters_by_user": {table.p1.id: {"id": table.prep.heroes["Бран"], "owned_items": [
                {"name": "Кольцо", "data": {"b": 1, "a": 2}, "qty": 2, "equipped": True, "tags": ["лес"]}]},
                table.p2.id: {"id": table.prep.heroes["Искра"], "data": {"_campaign_containers": [
                    {"name": "Сума", "data": {"z": 1}, "items": [{"name": "Стрела", "qty": 5}]}]}}},
            "npcs": [{"name": "Пленник", "tags": ["пленный"], "data": {"hp": 3},
                      "containers": [{"name": "Мешок", "data": {"x": 1}, "items": [{"name": "Ключ"}]},
                                     {"name": "Своё", "is_default": True, "data": {"y": 2}, "items": [{"name": "Хлеб", "qty": 3}]}]},
                     {"name": None, "owned_items": [{"name": "Нож", "equipped": 1}]}],
            "items": [{"name": "Карта", "data": {"rule_id_str": "чужие", "k": 1}, "quest_html_mark": "q"}, {}],
        }
        await conn.execute("UPDATE campaign SET carryover_state = $1::json, current_step_index = 1 WHERE id = ANY($2::uuid[])",
                           json.dumps(carry), [uuid.UUID(ours), uuid.UUID(theirs)])
        go = await table.gm.http.post(f"/campaigns/{ours}/start-session", json={"step_index": 0})
        py = await twin.py.post(f"/campaigns/{theirs}/start-session", json={"step_index": 0})
        assert go.status_code == py.status_code == 200, (go.text, py.text)
        names = {ours: "CAMPAIGN", theirs: "CAMPAIGN"}
        mine = await game_state(conn, go.json()["session_id"], names)
        ref = await game_state(conn, py.json()["session_id"], names)
        assert mine == ref, f"игра:\n{differ(mine, ref)}"
        a, b = [str(await conn.fetchval("SELECT launched_scenario_id FROM game_session WHERE id = $1", uuid.UUID(x.json()["session_id"])))
                for x in (go, py)]
        dump = await copy_dump(conn, a, table.prep.id)
        same_dump(dump, await copy_dump(conn, b, table.prep.id), "перенос")
        assert {r["name"] for r in dump["game_item"]} >= {"Кольцо", "Стрела", "Ключ", "Хлеб", "Нож", "Карта", "Предмет"}, dump["game_item"]
        assert {r["name"] for r in dump["npc"]} >= {"Пленник", "NPC"}, dump["npc"]
    finally:
        await conn.close()
        await twin.close()
        await table.close()


def cookie_shape(done: httpx.Response) -> list[tuple[str, frozenset[str]]]:
    """Куки ответа без значений: имя и признаки (срок, путь, SameSite…), без порядка и регистра."""
    out = []
    for header in done.headers.get_list("set-cookie"):
        first, *attrs = [part.strip() for part in header.split(";")]
        # Срок стёртой куки Starlette ставит «сейчас», Go — 1970 год: прошлое в обоих случаях.
        out.append((first.split("=", 1)[0], frozenset(a.lower().split("=")[0] if a.lower().startswith("expires=") else a.lower()
                                                     for a in attrs if a)))
    return sorted(out, key=lambda c: (c[0], sorted(c[1])))


def same_signed(go: httpx.Response, py: httpx.Response, what: str, *, fresh: bool = False) -> None:
    same(go, py, what, fresh=fresh)
    assert cookie_shape(go) == cookie_shape(py), f"{what}: куки {cookie_shape(go)} != {cookie_shape(py)}"


async def test_sign_in_answers_like_python(server):
    mark = uuid.uuid4().hex[:8]
    go_http = httpx.AsyncClient(base_url=server.http, timeout=30)
    py_http = httpx.AsyncClient(base_url=f"http://127.0.0.1:{server.python_port}", timeout=30)

    async def both(method: str, path: str, **kwargs: Any) -> tuple[httpx.Response, httpx.Response]:
        return await go_http.request(method, path, **kwargs), await py_http.request(method, path, **kwargs)

    try:
        # Регистрация: у каждой стороны своё имя, ответ сравнивается без него.
        def unnamed(done: httpx.Response) -> Any:
            body = done.json()
            return {k: v for k, v in body.items() if k not in ("id", "full_name", "email")} if done.status_code == 200 else body
        made = []
        for side, http in (("go", go_http), ("py", py_http)):
            done = await http.post("/auth/register", json={"full_name": f"Новичок {side} {mark}",
                                                           "email": f"Pretty <{side}.{mark}@Example.COM>", "password": "пароль"})
            assert done.status_code == 200, done.text
            assert done.json()["email"] == f"{side}.{mark}@example.com", done.json()
            assert not cookie_shape(done)
            made.append(unnamed(done))
        assert made[0] == made[1], made
        for what, body in {"без имени": {"password": "x"}, "пустое имя": {"full_name": "", "password": "x"},
                           "кривой email": {"full_name": "x", "email": "a@b", "password": "x"},
                           "служебный домен": {"full_name": "x", "email": "a@b.test", "password": "x"},
                           "без пароля": {"full_name": "x"}, "имя числом": {"full_name": 5, "password": "x"},
                           "занято": {"full_name": f"Новичок go {mark}", "password": "x"},
                           "список": [1], "null": None}.items():
            go, py = await both("POST", "/auth/register", json=body)
            same_signed(go, py, f"регистрация: {what}")
        go, py = await both("POST", "/auth/register", content=b"")
        same(go, py, "регистрация: пустое тело")

        # Пароль: тот же человек, обе стороны входят по очереди.
        login = {"username": f"Новичок go {mark}", "password": "пароль"}
        go, py = await both("POST", "/auth/login", data=login)
        same_signed(go, py, "вход")
        for what, form in {"не тот пароль": {**login, "password": "нет"}, "нет человека": {"username": "нет такого", "password": "x"},
                           "пустые": {"username": "", "password": ""}, "без пароля": {"username": "x"},
                           "grant_type": {**login, "grant_type": "code"}, "пустой grant_type": {**login, "grant_type": ""}}.items():
            go, py = await both("POST", "/auth/login", data=form)
            same_signed(go, py, f"вход: {what}")
        go, py = await both("POST", "/auth/login", json=login)
        same_signed(go, py, "вход: JSON вместо формы")
        go, py = await both("POST", "/auth/login", files={k: (None, v) for k, v in login.items()})
        same_signed(go, py, "вход: multipart")

        # Продление и выход: у каждой стороны свой вход.
        go_http.cookies.clear()
        py_http.cookies.clear()
        for what, cookies in {"без куки": {}, "чужая кука": {"refresh_token": "made-up"}}.items():
            go, py = await both("POST", "/auth/refresh/token", cookies=cookies)
            same_signed(go, py, f"продление: {what}")
        go_http.cookies.clear()
        py_http.cookies.clear()
        for http in (go_http, py_http):
            assert (await http.post("/auth/login", data=login)).status_code == 200
        go, py = await both("POST", "/auth/refresh/token")
        same_signed(go, py, "продление")
        go, py = await both("GET", "/auth/me")
        same(go, py, "я после продления")
        go, py = await both("POST", "/auth/logout")
        same_signed(go, py, "выход")
        go_http.cookies.clear()
        py_http.cookies.clear()
        go, py = await both("POST", "/auth/refresh/token")
        same_signed(go, py, "продление после выхода")
        go, py = await both("POST", "/auth/logout", cookies={"refresh_token": "made-up"})
        same_signed(go, py, "выход с чужой кукой")

        # Ссылка из бота: у каждой стороны своя, человек один.
        async with httpx.AsyncClient(base_url=server.http) as http:
            bot = (await http.post("/auth/token", data={"grant_type": "client_credentials"},
                                   auth=("telegram-bot", "dev-auth-bot"))).json()["access_token"]
        tg = uuid.uuid4().int % 10**9
        tokens = []
        async with httpx.AsyncClient(base_url=stand.AUTH_URL, headers={"Authorization": f"Bearer {bot}"}) as auth:
            for _ in range(2):
                link = await auth.post("/links", json={"id": tg, "first_name": "Тг", "last_name": mark, "username": f"tg{mark}"})
                tokens.append(link.json()["token"])
        go, py = await go_http.post("/auth/link", json={"token": tokens[0]}), await py_http.post("/auth/link", json={"token": tokens[1]})
        same_signed(go, py, "ссылка")
        for what, body in {"старая": {"token": tokens[0]}, "пустая": {"token": ""}, "нет поля": {}, "число": {"token": 5}}.items():
            go, py = await both("POST", "/auth/link", json=body)
            same_signed(go, py, f"ссылка: {what}")
        for what, body in {"кривая подпись": {"initData": "user=1&hash=00"}, "пустая": {"initData": ""}, "нет поля": {},
                           "null": None}.items():
            go, py = await both("POST", "/auth/telegram", json=body)
            same_signed(go, py, f"Telegram: {what}")

        # Ключи и токены сервисов уходят в auth как есть.
        go, py = await both("GET", "/auth/keys")
        same(go, py, "ключи")
        for what, secret in {"свой": "dev-auth-bot", "чужой": "не тот"}.items():
            go, py = await both("POST", "/auth/token", data={"grant_type": "client_credentials"}, auth=("telegram-bot", secret))
            assert go.status_code == py.status_code, what
            assert go.json().keys() == py.json().keys(), what
            assert go.headers["cache-control"] == py.headers["cache-control"] == "no-store", what
    finally:
        await go_http.aclose()
        await py_http.aclose()


async def test_user_edit_answers_like_python(server):
    mark = uuid.uuid4().hex[:6]
    player = await stand.Person(server, name(f"игрок {mark}")).sign_up()
    boss = await stand.Person(server, name(f"админ {mark}")).sign_up()
    me, chief = Twin(player), Twin(boss)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.put("/users/me", json={})).status_code == 401
            assert (await anon.patch(f"/users/{player.id}", json={})).status_code == 401

        # Свой профиль: картинки, имя, почта, пароль. Роли и id из тела не берутся.
        for what, body in {
            "картинки": {"icon_url": "http://img.example/i.png", "img_url": "https://img.example"},
            "стереть картинку": {"img_url": None},
            "роли мимо": {"is_admin": True, "can_be_master": True, "id": str(uuid.uuid4())},
            "имя": {"full_name": f"{player.name} Новый"},
            "почта": {"email": f"Me.{mark}@Example.COM"},
            "стереть почту": {"email": None},
            "пустое": {},
            "кривой адрес": {"icon_url": "ftp://x"},
            "кривая почта": {"email": "нет"},
            "имя числом": {"full_name": 5},
            "не тот пароль": {"old_password": "мимо", "new_password": "новый"},
            "пустой пароль": {"new_password": ""},
            "список": [],
        }.items():
            go, py = await me.both("PUT", "/users/me", json=body)
            same(go, py, f"я: {what}")
        go, py = await me.both("PUT", "/users/me", content=b"")
        same(go, py, "я: пустое тело")
        done = await player.http.put("/users/me", json={"old_password": stand.PASSWORD, "new_password": "второй"})
        assert done.status_code == 200, done.text
        done = await me.py.put("/users/me", json={"old_password": "второй", "new_password": stand.PASSWORD})
        assert done.status_code == 200, done.text
        assert (await player.http.get("/users/me")).json()["full_name"] == f"{player.name} Новый"

        # Правка админом.
        tg = uuid.uuid4().int % 10**9
        for what, path, body in [
            ("роли", f"/users/{player.id}", {"can_be_master": "yes", "is_active": 1, "is_admin": False}),
            ("телеграм и имя", f"/users/{player.id}", {"telegram_id": tg, "full_name": f"{player.name} Админский"}),
            ("стереть телеграм", f"/users/{player.id}", {"telegram_id": None, "icon_url": "http://a.example"}),
            ("сброс пароля", f"/users/{player.id}", {"new_password": stand.PASSWORD, "old_password": "что угодно"}),
            ("себя не разжаловать", f"/users/{boss.id}", {"is_admin": "false"}),
            ("себя можно оставить", f"/users/{boss.id}", {"is_admin": True}),
            ("нет человека", f"/users/{uuid.uuid4()}", {"is_active": False}),
            ("не id", "/users/abc", {"is_admin": None}),
            ("null в роли", f"/users/{player.id}", {"is_admin": None, "can_be_master": "может быть"}),
            ("кривые", f"/users/{player.id}", {"telegram_id": "x", "email": "a@b", "id": "x"}),
            ("пустое", f"/users/{player.id}", {}),
        ]:
            go, py = await chief.both("PATCH", path, json=body)
            same(go, py, f"админ: {what}")
            go, py = await me.both("PATCH", path, json=body)
            same(go, py, f"не админ: {what}")
        go, py = await chief.both("PATCH", "/users/abc", content=b"")
        same(go, py, "админ: не id и пустое тело")
        row = await conn.fetchrow('SELECT can_be_master, is_active, telegram_id, icon_url FROM "user" WHERE id = $1',
                                  uuid.UUID(player.id))
        assert dict(row) == {"can_be_master": True, "is_active": True, "telegram_id": None, "icon_url": "http://a.example/"}, dict(row)
    finally:
        await conn.close()
        for t in (me, chief):
            await t.close()
        for p in (player, boss):
            await p.close()


async def test_table_tickets_answer_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    twins = {"мастер": Twin(gm), "чужой": Twin(other), "игрок": Twin(player), "админ": Twin(boss)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    def ticket(done: httpx.Response) -> tuple[int, Any]:
        status, body = shape(done)
        if status == 200:
            assert body["token"], body
            body = {**body, "token": "…"}
        return status, body

    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        live, over = uuid.uuid4(), uuid.uuid4()
        for sid, active in ((live, True), (over, False)):
            await conn.execute("""INSERT INTO game_session (id, name, master_id, is_active, status)
                                  VALUES ($1, 'Стол', $2, $3, 'active')""", sid, uuid.UUID(gm.id), active)
        lobby = (await gm.post("/lobby", {"name": "Со столом", "max_players": 2}))["id"]
        paths = {"игра": f"/sessions/{live}/table/ticket", "кончилась": f"/sessions/{over}/table/ticket",
                 "нет игры": f"/sessions/{uuid.uuid4()}/table/ticket", "не id": "/sessions/abc/table/ticket",
                 "лобби": f"/lobbies/{lobby}/table/ticket", "нет лобби": f"/lobbies/{uuid.uuid4()}/table/ticket",
                 "лобби не id": "/lobbies/abc/table/ticket"}
        for who, twin in twins.items():
            for what, path in paths.items():
                go, py = await twin.both("POST", path)
                assert ticket(go) == ticket(py), f"{who}: {what}: {ticket(go)} != {ticket(py)}"
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.post(paths["игра"])).status_code == 401
    finally:
        await conn.close()
        for t in twins.values():
            await t.close()
        for p in (gm, other, player, boss):
            await p.close()


async def test_reports_and_table_runs_answer_like_python(server):
    from datetime import datetime, timedelta, timezone

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    twins = {"мастер": Twin(gm), "игрок": Twin(player), "чужой": Twin(other), "админ": Twin(boss)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    async with httpx.AsyncClient(base_url=server.http) as http:
        bridge_token = (await http.post("/auth/token", data={"grant_type": "client_credentials"},
                                        auth=("table-bridge", "dev-table-bridge"))).json()["access_token"]
    bridge = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, headers={"Authorization": f"Bearer {bridge_token}"}, timeout=30)

    def iso(moment: datetime) -> str:
        return moment.isoformat().replace("+00:00", "Z")

    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        scenario = (await gm.post("/scenarios", {"name": "С записями", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        sid = uuid.UUID(scenario)
        live, done, silent = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        for row, finished, at in ((live, None, "2026-01-01T10:00:00+00"), (done, "2026-01-02T12:00:00+00", "2026-01-02T10:00:00.5+00"),
                                  (silent, None, None)):
            await conn.execute("""INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status, created_at, finished_at)
                                  VALUES ($1, 'Подход', $2, $3, true, 'active', $4::text::timestamptz, $5::text::timestamptz)""",
                               row, uuid.UUID(gm.id), sid, at, finished)
        await conn.execute("INSERT INTO player (id, user_id, game_session_id) VALUES ($1, $2, $3)", uuid.uuid4(), uuid.UUID(player.id), done)
        hero = uuid.uuid4()
        await conn.execute("INSERT INTO player_character (id, name) VALUES ($1, 'Бран')", hero)
        start = datetime.now(timezone.utc) - timedelta(hours=1)
        for at, game_time in ((start - timedelta(minutes=5), "утро"), (start + timedelta(seconds=30), "полдень")):
            await conn.execute("INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, $3, $4)",
                               uuid.uuid4(), done, at, game_time)
        runs = []
        for session in (done, done, live):
            run, people = str(uuid.uuid4()), [str(uuid.uuid4()) for _ in range(4)]
            runs.append(run)
            body = {"label": f"session:{session}", "room_url": "https://peregovorka.mos.ru/room/x", "status": "live",
                    "created_at": iso(start), "segments_waiting": 1, "music": [],
                    "participants": [{"id": people[0], "jitsi_id": "j0", "display_name": "Мастер", "bind": "master"},
                                     {"id": people[1], "jitsi_id": "j1", "display_name": "", "bind": f"character:{hero}"},
                                     {"id": people[2], "jitsi_id": "j2", "display_name": "Гость", "bind": "observer:1"},
                                     {"id": people[3], "jitsi_id": "j3", "display_name": "Никто", "bind": ""}]}
            assert (await bridge.put(f"/runs/{run}", json=body)).status_code == 200
            for i, person in enumerate(people[:2]):
                put = await bridge.put(f"/runs/{run}/segments/{uuid.uuid4()}", content=b"OggS" * (i + 1), params={
                    "participant_id": person, "started_at": iso(start + timedelta(seconds=10 * i)),
                    "ended_at": iso(start + timedelta(seconds=10 * i + 42.5))})
                assert put.status_code == 200, put.text
            assert (await bridge.put(f"/runs/{run}", json={**body, "status": "ready", "segments_waiting": 0})).status_code == 200
        for run, text, at in ((runs[0], "Первый", "2026-01-03T10:00:00+00"), (runs[0], "Второй", "2026-01-03T11:00:00.25+00"),
                              (runs[1], "Без картинок", "2026-01-03T10:00:00+00")):
            await conn.execute("""INSERT INTO table_recap (id, game_session_id, run_id, text, images, created_at)
                                  VALUES ($1, $2, $3, $4, $5::json, $6::text::timestamptz)""", uuid.uuid4(), done, uuid.UUID(run), text,
                               '["/media/a.png"]' if text == "Второй" else "{}", at)

        paths = {"записи": f"/sessions/{done}/table/runs", "записи идущей": f"/sessions/{live}/table/runs",
                 "без записей": f"/sessions/{silent}/table/runs", "записи нет игры": f"/sessions/{uuid.uuid4()}/table/runs",
                 "записи не id": "/sessions/abc/table/runs", "архив": f"/scenarios/{scenario}/table-archive",
                 "архив нет сценария": f"/scenarios/{uuid.uuid4()}/table-archive", "архив не id": "/scenarios/abc/table-archive",
                 "итоги": f"/sessions/{done}/report", "итоги нет игры": f"/sessions/{uuid.uuid4()}/report",
                 "итоги не id": "/sessions/abc/report", "pdf": f"/sessions/{done}/report.pdf",
                 "pdf чужой игры": f"/sessions/{live}/report.pdf"}
        for who, twin in twins.items():
            for what, path in paths.items():
                go, py = await twin.both("GET", path)
                same(go, py, f"{who}: {what}")
            for what, path in {"идёт": f"/sessions/{live}/report", "кривой now": f"/sessions/{done}/report?now=может",
                               "нет игры": f"/sessions/{uuid.uuid4()}/report", "не id": "/sessions/abc/report?now=x"}.items():
                go, py = await twin.both("POST", path)
                same(go, py, f"{who}: пересборка: {what}")
        (run,) = [row for row in await gm.get(f"/sessions/{done}/table/runs") if row["id"] == runs[0]]
        assert run["recap"]["text"] == "Второй" and run["recap"]["images"] == ["/media/a.png"], run["recap"]
        labels = {p["display_name"] or p["jitsi_id"]: p["bind_label"] for p in run["participants"]}
        assert labels == {"Мастер": "Мастер", "j1": "Бран", "Гость": "Наблюдатель 1", "Никто": ""}, labels
        stats = {p["display_name"]: (p["bytes"], p["seconds"]) for p in run["stats"]["participants"]}
        assert stats == {"Мастер": (4, 42.5), "j1": (8, 42.5), "Гость": (0, 0), "Никто": (0, 0)}, stats
        go, py = await twins["мастер"].both("POST", f"/sessions/{done}/report", params={"now": "yes"})
        assert go.status_code == py.status_code == 200 and go.json().keys() == py.json().keys(), (go.text, py.text)
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.get(paths["итоги"])).status_code == 401
    finally:
        await bridge.aclose()
        await conn.close()
        for t in twins.values():
            await t.close()
        for p in (gm, player, other, boss):
            await p.close()


async def test_approach_pack_answers_like_python(server):
    import io
    import zipfile
    from datetime import datetime, timedelta, timezone

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twins = {"мастер": Twin(gm), "чужой": Twin(other)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    async with httpx.AsyncClient(base_url=server.http) as http:
        bridge_token = (await http.post("/auth/token", data={"grant_type": "client_credentials"},
                                        auth=("table-bridge", "dev-table-bridge"))).json()["access_token"]
    bridge = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, headers={"Authorization": f"Bearer {bridge_token}"}, timeout=30)

    def iso(moment: datetime) -> str:
        return moment.isoformat().replace("+00:00", "Z")

    def unzip(done: httpx.Response) -> Any:
        if done.status_code != 200:
            return shape(done)
        with zipfile.ZipFile(io.BytesIO(done.content)) as archive:
            return (done.headers["content-type"], done.headers["content-disposition"],
                    {n: archive.read(n) for n in archive.namelist()})

    try:
        scenario = (await gm.post("/scenarios", {"name": "Мир", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        empty = (await gm.post("/scenarios", {"name": "Пустой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        sid = uuid.UUID(scenario)
        hero, rogue = uuid.uuid4(), uuid.uuid4()
        await conn.execute("""INSERT INTO player_character (id, name, short_desc, story) VALUES ($1, 'Бран', ' воин ', NULL),
                              ($2, 'Аня', NULL, 'история')""", hero, rogue)
        await conn.execute("INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $3, 'native'), ($2, $3, 'native')",
                           hero, rogue, sid)
        await conn.execute("INSERT INTO npc (id, name, scenario_id, description_for_players, description_for_master) VALUES ($1, 'Гоблин', $2, 'злой', '')",
                           uuid.uuid4(), sid)
        await conn.execute("INSERT INTO note (id, name, scenario_id, text) VALUES ($1, 'Совет', $2, ' не спать ')", uuid.uuid4(), sid)
        for text, game_time, minute in (("Начало", None, 1), ("Бой", "полночь", 2), ("Конец ", "", 3)):
            await conn.execute("""INSERT INTO chronicle_line (id, scenario_id, kind, text, game_time, real_at)
                                  VALUES ($1, $2, 'note', $3, $4, '2026-01-01T10:00:00+00'::timestamptz + make_interval(mins => $5))""",
                               uuid.uuid4(), sid, text, game_time, minute)
        played, quiet, alien = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        for row, title, owner in ((played, "Вечер: «битва»/1", sid), (quiet, None, sid), (alien, "Чужой", uuid.UUID(empty))):
            await conn.execute("""INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status)
                                  VALUES ($1, $2, $3, $4, false, 'active')""", row, title, uuid.UUID(gm.id), owner)
        track = server.media / "audio" / "pack" / "тема.mp3"
        track.parent.mkdir(parents=True, exist_ok=True)
        track.write_bytes(b"ID3 music")
        start = datetime.now(timezone.utc) - timedelta(hours=1)
        await conn.execute("INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, $3, 'утро')",
                           uuid.uuid4(), played, start - timedelta(minutes=1))
        for _ in range(2):
            run, people = str(uuid.uuid4()), [str(uuid.uuid4()) for _ in range(3)]
            music = [{"id": str(uuid.uuid4()), "path": "audio/pack/тема.mp3", "started_at": iso(start), "ended_at": iso(start + timedelta(seconds=30)),
                      "position_start": 0.25, "position_end": 30.75},
                     {"id": str(uuid.uuid4()), "path": "/etc/hostname", "started_at": iso(start), "ended_at": iso(start),
                      "position_start": 0, "position_end": 1},
                     {"id": str(uuid.uuid4()), "path": "audio/pack/нет.mp3", "started_at": iso(start), "ended_at": iso(start),
                      "position_start": 2.05, "position_end": 3.15}]
            body = {"label": f"session:{played}", "room_url": "https://peregovorka.mos.ru/room/x", "status": "live",
                    "created_at": iso(start), "segments_waiting": 1, "music": music,
                    "participants": [{"id": people[0], "jitsi_id": "j0", "display_name": "Шурик", "bind": "master"},
                                     {"id": people[1], "jitsi_id": "j1", "display_name": " ", "bind": f"character:{hero}"},
                                     {"id": people[2], "jitsi_id": "j2", "display_name": "", "bind": ""}]}
            assert (await bridge.put(f"/runs/{run}", json=body)).status_code == 200
            for i, person in enumerate(people):
                put = await bridge.put(f"/runs/{run}/segments/{uuid.uuid4()}", content=b"OggS" + bytes([i]) * 3, params={
                    "participant_id": person, "started_at": iso(start + timedelta(seconds=i)),
                    "ended_at": iso(start + timedelta(seconds=i + 2.5))})
                assert put.status_code == 200, put.text
            done = await bridge.put(f"/runs/{run}", json={**body, "status": "ready", "segments_waiting": 0})
            assert done.status_code == 200, done.text

        paths = {"подход": f"/scenarios/{scenario}/approaches/{played}/pack",
                 "без записей": f"/scenarios/{scenario}/approaches/{quiet}/pack",
                 "чужой подход": f"/scenarios/{scenario}/approaches/{alien}/pack",
                 "нет подхода": f"/scenarios/{scenario}/approaches/{uuid.uuid4()}/pack",
                 "пустой мир": f"/scenarios/{empty}/approaches/{alien}/pack",
                 "нет сценария": f"/scenarios/{uuid.uuid4()}/approaches/{played}/pack",
                 "не id": "/scenarios/abc/approaches/def/pack"}
        for who, twin in twins.items():
            for what, path in paths.items():
                go, py = await twin.both("GET", path)
                a, b = unzip(go), unzip(py)
                if a != b and isinstance(a, tuple) and isinstance(b, tuple) and len(a) == len(b) == 3:
                    wrong = {n: (a[2].get(n), b[2].get(n)) for n in set(a[2]) | set(b[2]) if a[2].get(n) != b[2].get(n)}
                    raise AssertionError(f"{who}: {what}: {a[:2]} {b[:2]} {wrong}")
                assert a == b, f"{who}: {what}: {a!r:.500} != {b!r:.500}"
        kind, disposition, files = unzip(await gm.http.get(paths["подход"]))
        assert "runs/02/speech/03-j2.ogg" in files and files["music/audio_pack_тема.mp3"] == b"ID3 music", sorted(files)
        assert "Совет\nне спать" in files["world.md"].decode()
    finally:
        await bridge.aclose()
        await conn.close()
        for t in twins.values():
            await t.close()
        for p in (gm, other):
            await p.close()


async def db_rows(conn: asyncpg.Connection) -> dict[str, set[str]]:
    """Все строки базы стенда как JSON: по разнице видно, что удаление стёрло и что поменяло."""
    tables = [r["tablename"] for r in await conn.fetch("SELECT tablename FROM pg_tables WHERE schemaname = 'public'")]
    return {t: {r["row"] for r in await conn.fetch(f'SELECT row_to_json(t)::text AS row FROM "{t}" t')} for t in tables}


def removal(before: dict[str, set[str]], after: dict[str, set[str]]) -> dict[str, Any]:
    """Сколько строк каждой таблицы ушло и какие поля поменялись у оставшихся."""
    out: dict[str, Any] = {}
    for table in sorted(before):
        gone, came = before[table] - after.get(table, set()), after.get(table, set()) - before[table]
        if not gone and not came:
            continue
        old = {json.loads(r).get("id"): json.loads(r) for r in gone}
        changed = []
        for row in map(json.loads, came):
            prev = old.pop(row.get("id"), None)
            changed.append(sorted(k for k in row if prev is None or row[k] != prev.get(k)))
        out[table] = {"deleted": len(old), "changed": sorted(map(tuple, changed))}
    return out


async def test_scenario_delete_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    twin, stranger, chief = Twin(gm), Twin(other), Twin(boss)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        await enrich_for_clone(conn, prep)
        outsider = (await gm.post("/scenarios", {"name": "Сосед", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        group = uuid.uuid4()
        await conn.execute("INSERT INTO master_group (id, name) VALUES ($1, $2)", group, name("группа"))

        async def copy(*, front: bool = False) -> str:
            sid = (await gm.post("/scenarios/" + prep.id + "/duplicate", {}))["id"]
            s = uuid.UUID(sid)
            if not front:
                # Сценарий с фронтом Python не удаляет: ORM обнуляет front.tag_id, а он NOT NULL.
                await conn.execute("DELETE FROM front WHERE scenario_id = $1", s)
            places = [r["id"] for r in await conn.fetch("SELECT id FROM location WHERE scenario_id = $1 ORDER BY name", s)]
            note = await conn.fetchval("SELECT id FROM note WHERE scenario_id = $1 ORDER BY name LIMIT 1", s)
            # Чужие строки, которые смотрят в этот сценарий: их ссылки обнуляются, сами они остаются.
            hero = uuid.uuid4()
            await conn.execute("INSERT INTO player_character (id, name, location_id) VALUES ($1, 'Гость', $2)", hero, places[0])
            await conn.execute("INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'native')",
                               hero, uuid.UUID(outsider))
            await conn.execute("""INSERT INTO map_object_polygon (id, source_location_id, target_location_id, name, polygon_list)
                                  VALUES ($1, $2, $3, 'Дверь', '[]'), ($4, NULL, $2, 'Чужая дверь', '[]')""",
                               uuid.uuid4(), places[0], places[1], uuid.uuid4())
            await conn.execute("INSERT INTO game_time_event (id, scenario_id, note_id, name) VALUES ($1, $2, $3, 'Рассвет')",
                               uuid.uuid4(), uuid.UUID(outsider), note)
            await conn.execute("INSERT INTO master_group_scenario_access (master_group_id, scenario_id, permission) VALUES ($1, $2, 'read')",
                               group, s)
            return sid

        a, b = await copy(), await copy()
        for what, client, path in [("чужой", stranger, a), ("нет сценария", twin, str(uuid.uuid4())), ("не id", twin, "abc")]:
            go, py = await client.both("DELETE", f"/scenarios/{path}")
            same(go, py, f"удаление: {what}")
        busy = await copy()
        await conn.execute("INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status) VALUES ($1, 'x', $2, $3, true, 'active')",
                           uuid.uuid4(), uuid.UUID(gm.id), uuid.UUID(busy))
        go, py = await twin.both("DELETE", f"/scenarios/{busy}")
        same(go, py, "удаление: есть игры")

        before = await db_rows(conn)
        go = await gm.http.delete(f"/scenarios/{a}")
        middle = await db_rows(conn)
        py = await twin.py.delete(f"/scenarios/{b}")
        after = await db_rows(conn)
        assert go.status_code == py.status_code == 204, (go.text, py.text)
        assert go.content == py.content == b""
        by_go, by_py = removal(before, middle), removal(middle, after)
        assert by_go == by_py, differ(by_go, by_py)
        assert by_go["npc"]["deleted"] == 3 and by_go["player_character"]["changed"] == [("location_id",)], by_go
        go, py = await chief.both("DELETE", f"/scenarios/{busy}")
        same(go, py, "удаление: админ, есть игры")
        fronted = await copy(front=True)
        assert await conn.fetchval("SELECT count(*) FROM front WHERE scenario_id = $1", uuid.UUID(fronted)) == 1
        done = await gm.http.delete(f"/scenarios/{fronted}")
        assert done.status_code == 204, done.text
        for table in ("front", "scenario_tag", "npc", "location", "scenario"):
            column = "id" if table == "scenario" else "scenario_id"
            assert not await conn.fetchval(f"SELECT count(*) FROM {table} WHERE {column} = $1", uuid.UUID(fronted)), table
    finally:
        await conn.close()
        for t in (twin, stranger, chief):
            await t.close()
        for p in (gm, other, boss):
            await p.close()


async def test_group_delete_answers_like_python(server):
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    chief, twin = Twin(boss), Twin(gm)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        scenario = (await gm.post("/scenarios", {"name": "С группой", "rule_id_str": "dungeon_world", "data": {}}))["id"]

        async def group(member: bool, access: bool) -> uuid.UUID:
            gid = uuid.uuid4()
            await conn.execute("INSERT INTO master_group (id, name) VALUES ($1, $2)", gid, name("группа"))
            if member:
                await conn.execute("INSERT INTO user_master_group (user_id, master_group_id, permission) VALUES ($1, $2, 'write')",
                                   uuid.UUID(gm.id), gid)
            if access:
                await conn.execute("INSERT INTO master_group_scenario_access (master_group_id, scenario_id, permission) VALUES ($1, $2, 'read')",
                                   gid, uuid.UUID(scenario))
            return gid

        for what, client, path in [("не админ", twin, str(uuid.uuid4())), ("нет группы", chief, str(uuid.uuid4())), ("не id", chief, "abc")]:
            go, py = await client.both("DELETE", f"/access_groups/{path}")
            same(go, py, f"группа: {what}")
        a, b = await group(False, False), await group(False, False)
        before = await db_rows(conn)
        go = await boss.http.delete(f"/access_groups/{a}")
        middle = await db_rows(conn)
        py = await chief.py.delete(f"/access_groups/{b}")
        after = await db_rows(conn)
        same(go, py, "пустая группа")
        assert removal(before, middle) == removal(middle, after)
        # С участником или доступом Python падает: ORM обнуляет master_group_id, а он часть ключа или NOT NULL.
        # Go удаляет группу вместе с участием и доступами.
        c = await group(True, True)
        done = await boss.http.delete(f"/access_groups/{c}")
        assert done.status_code == 200 and done.json() == {"message": "Группа успешно удалена"}, done.text
        for table in ("user_master_group", "master_group_scenario_access"):
            assert not await conn.fetchval(f"SELECT count(*) FROM {table} WHERE master_group_id = $1", c), table
        assert (await gm.get("/users/me"))["id"] == gm.id
    finally:
        await conn.close()
        for t in (chief, twin):
            await t.close()
        for p in (boss, gm):
            await p.close()


async def test_scenario_icon_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger = Twin(gm), Twin(other)
    try:
        scenario = (await gm.post("/scenarios", {"name": "С иконкой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        png = ("i.png", b"\x89PNG\r\n\x1a\nicon", "image/png")
        for what, client, path, kwargs in [
            ("сырой файл, как шлёт клиент", twin, scenario, {"content": b"\x00\x00\x01\x00", "headers": {"Content-Type": "image/x-icon"}}),
            ("без файла", twin, scenario, {"files": {"other": png}}),
            ("не id", twin, "abc", {"files": {"icon": png}}),
            ("нет сценария", twin, str(uuid.uuid4()), {"files": {"icon": png}}),
            ("чужой", stranger, scenario, {"files": {"icon": png}}),
        ]:
            go, py = await client.both("POST", f"/scenarios/{path}/icon", **kwargs)
            same(go, py, f"иконка: {what}")
        # Python адрес иконки теряет (пишет в несуществующее поле модели), Go сохраняет.
        done = await gm.http.post(f"/scenarios/{scenario}/icon", files={"icon": png})
        assert done.status_code == 200, done.text
        icon = done.json()["icon_url"]
        assert icon and icon == (await gm.get(f"/scenarios/{scenario}"))["icon_url"]
        stored = server.media / icon.split("/media/", 1)[1]
        assert stored.read_bytes() == png[1]
    finally:
        for t in (twin, stranger):
            await t.close()
        for p in (gm, other):
            await p.close()


async def test_dev_feedback_writes_like_python(server):
    """Python пишет в настоящую папку дева, поэтому сам он комментарий не создаёт: ожидаемые
    meta.json и comment.md собирают его же функции, а Go пишет в папку стенда."""
    from datetime import datetime
    from pathlib import Path

    from app.routes import dev_feedback as py_feedback

    gm = await stand.Person(server, name("тестировщик")).sign_up()
    twin = Twin(gm)
    root = server.media.parent / f"rpg-game-tests-feedback-{server.port}"
    try:
        for what, data in {"пусто": {"title": " ", "text": ""}, "нет полей": {}}.items():
            go, py = await twin.both("POST", "/dev/feedback", data=data)
            same(go, py, f"отзыв: {what}")
        go, py = await twin.both("POST", "/dev/feedback", json={"title": "x"})
        same(go, py, "отзыв: JSON вместо формы")
        go, py = await twin.both("GET", "/dev/feedback?limit=x")
        same(go, py, "отзывы: кривой limit")

        errors = [{"at": f"10:{i:02d}", "kind": "fetch", "message": "строка\nвторая" * (60 if i == 40 else 1)} for i in range(41)]
        meta = {"title": "старый", "context": {"role": "master", "viewport": "1280x720", "session_id": "", "lobby_id": 5},
                "errors": errors, "nested": {"b": [1, 2.5, {"c": None}], "a": "ё<&>"}}
        cases = [
            (gm.http, {"title": "Кнопка «Готово» не жмётся!", "text": "  Жму — ничего.  ", "url": "http://x/lobby/1",
                       "meta": json.dumps(meta, ensure_ascii=False)}, {"screenshot": ("s.png", b"\x89PNG shot", "image/png")}),
            (httpx.AsyncClient(base_url=server.http), {"text": "без заголовка", "meta": "не json"}, None),
        ]
        made = []
        for client, data, files in cases:
            done = await client.post("/dev/feedback", data=data, files=files)
            assert done.status_code == 200, done.text
            folder = done.json()["folder"]
            made.append(folder)
            target = root / folder
            written = json.loads((target / "meta.json").read_text(encoding="utf-8"))
            created = datetime.fromisoformat(written["created_at"])
            who = None if client is not gm.http else {"id": gm.id, "name": gm.name, "is_admin": False}
            try:
                expected = json.loads(data.get("meta") or "{}")
            except json.JSONDecodeError:
                expected = {"raw": data["meta"][:10000]}
            expected = {**expected, "title": data.get("title", ""), "text": data.get("text", ""), "url": data.get("url", ""),
                        "user": who, "created_at": created.isoformat()}
            assert (target / "meta.json").read_text(encoding="utf-8") == json.dumps(expected, ensure_ascii=False, indent=2)
            comment = py_feedback._comment_md(title=data.get("title", ""), text=data.get("text", ""), url=data.get("url", ""),
                                              who=who, meta=expected, created=created, folder=folder)
            assert (target / "comment.md").read_text(encoding="utf-8") == comment
            assert folder == f"{created.strftime('%Y-%m-%d_%H-%M-%S')}_{py_feedback._slug(data.get('title', ''))}"
            assert (target / "screenshot.png").exists() is bool(files)
            if client is not gm.http:
                await client.aclose()
        listed = (await gm.http.get("/dev/feedback")).json()
        mine = {row["folder"]: row for row in listed if row["folder"] in made}
        assert mine[made[0]]["has_screenshot"] and mine[made[0]]["title"] == cases[0][1]["title"]
        assert not mine[made[1]]["has_screenshot"] and mine[made[1]]["title"] == ""
    finally:
        await twin.close()
        await gm.close()


async def test_flaticon_answers_like_python(server):
    """Без сети: подписи авторов и проверки запроса. Сам поиск и скачивание идут во Flaticon."""
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    twin = Twin(gm)
    try:
        icon = uuid.uuid4().int % 10**8 + 1
        for what, body in {"новый": {"icon_id": icon, "author_name": "  Good   Ware "}, "тот же": {"icon_id": icon, "author_name": "Freepik"},
                           "без имени": {"icon_id": icon + 1}, "ноль": {"icon_id": 0}, "строка": {"icon_id": "7"},
                           "дробь": {"icon_id": 1.5}, "нет id": {"author_name": "x"}, "имя числом": {"icon_id": 3, "author_name": 5},
                           "список": [1]}.items():
            go, py = await twin.both("POST", "/integrations/flaticon/credits", json=body)
            same(go, py, f"подпись: {what}")
        go, py = await twin.both("GET", "/integrations/flaticon/credits")
        same(go, py, "подписи")
        names = [row["author_name"] for row in go.json()["items"]]
        assert "Freepik" in names and "Flaticon" in names and len(names) == len(set(names))
        for what, path in {"пустой поиск": "/integrations/flaticon/search?q=%20%20", "без запроса": "/integrations/flaticon/search",
                           "не номер": "/integrations/flaticon/icons/abc"}.items():
            go, py = await twin.both("GET", path)
            same(go, py, what)
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.get("/integrations/flaticon/search?q=кот")).status_code == 401
            assert (await anon.post("/integrations/flaticon/credits", json={"icon_id": 1})).status_code == 401
            assert (await anon.get("/integrations/flaticon/credits")).status_code == 200
    finally:
        await twin.close()
        await gm.close()


LINEAGE_TABLES = {"npc": "npc", "game_item": "game_item", "character": "player_character", "note": "note",
                  "counter": "counter", "obstacle": "obstacle", "location": "location", "story_beat": "story_beat",
                  "scene_exposure": "scene_exposure"}


async def lineage_copy(conn: asyncpg.Connection, kind: str, scenario: str, source: str) -> str:
    """id копии объекта заготовки в запущенном сценарии."""
    table = LINEAGE_TABLES[kind]
    if kind == "character":
        sql = """SELECT pc.id FROM player_character pc JOIN character_scenario cs ON cs.character_id = pc.id
                 WHERE cs.scenario_id = $1 AND pc.source_entity_id = $2"""
    else:
        sql = f"SELECT id FROM {table} WHERE scenario_id = $1 AND source_entity_id = $2"
    return str(await conn.fetchval(sql, uuid.UUID(scenario), uuid.UUID(source)))


async def launched_only(conn: asyncpg.Connection, kind: str, scenario: str, title: str) -> str:
    """Объект, заведённый уже в запущенном сценарии: пары в заготовке у него нет."""
    new, s = uuid.uuid4(), uuid.UUID(scenario)
    data, tags = '{"hp": 4, "note": "x"}', '["свежий"]'
    if kind == "character":
        await conn.execute("""INSERT INTO player_character (id, name, short_desc, story, data, tags)
                              VALUES ($1, $2, 'беглец', NULL, $3, $4)""", new, title, data, tags)
        await conn.execute("INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'native')", new, s)
    elif kind == "counter":
        await conn.execute("INSERT INTO counter (id, scenario_id, name, value, tags) VALUES ($1, $2, $3, 3, $4)",
                           new, s, title, tags)
    elif kind == "note":
        await conn.execute("INSERT INTO note (id, scenario_id, name, text, tags) VALUES ($1, $2, $3, 'текст', 'null')",
                           new, s, title)
    else:
        extra = ", icon_url" if kind != "obstacle" else ""
        icon = ", 'https://example.com/x.png'" if kind != "obstacle" else ""
        await conn.execute(f"""INSERT INTO {LINEAGE_TABLES[kind]} (id, scenario_id, name, description_for_master, data, tags{extra})
                               VALUES ($1, $2, $3, 'тайна', $4, $5{icon})""", new, s, title, data, tags)
    return str(new)


def lineage_mask(body: Any, ids: dict[str, str]) -> Any:
    """Свои id у двойников заменены общими метками."""
    if isinstance(body, dict):
        return {k: lineage_mask(v, ids) for k, v in body.items()}
    if isinstance(body, list):
        return [lineage_mask(v, ids) for v in body]
    if isinstance(body, str):
        return ids.get(body, body)
    return body


async def test_entity_lineage_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger = Twin(gm), Twin(other)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        prep = await world.build_scenario(gm)
        p = uuid.UUID(prep.id)
        counter, obstacle, beat, exposure = uuid.uuid4(), uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        await conn.execute("INSERT INTO counter (id, scenario_id, name, value, tags) VALUES ($1, $2, 'Тревога', 2, '[\"угроза\"]')",
                           counter, p)
        await conn.execute("""INSERT INTO obstacle (id, scenario_id, name, description_for_master, data, tags)
                              VALUES ($1, $2, 'Завал', 'камни', '{"dc": 12}', '["путь"]')""", obstacle, p)
        await conn.execute("""INSERT INTO story_beat (id, scenario_id, name, order_num, text_for_master, tags)
                              VALUES ($1, $2, 'Засада', 2, 'из кустов', '[]')""", beat, p)
        await conn.execute("""INSERT INTO scene_exposure (id, scenario_id, name, order_num, location_id, tags)
                              VALUES ($1, $2, 'Опушка', 1, $3, '[]')""", exposure, p, uuid.UUID(prep.places["лес"]))
        launched = (await gm.post("/launched-scenarios/launch",
                                  {"prep_scenario_id": prep.id, "name": "Запуск"}))["launched_scenario"]["id"]
        sources = {"npc": prep.npcs["Гоблин"], "game_item": prep.items["Меч"], "character": prep.heroes["Бран"],
                   "note": prep.notes["Слух"], "counter": str(counter), "obstacle": str(obstacle)}
        copies = {kind: await lineage_copy(conn, kind, launched, src) for kind, src in sources.items()}

        def path(scenario: str, kind: str, entity: str) -> str:
            return f"/scenarios/{scenario}/entity-lineage/{kind}/{entity}"

        # Чтение: с обеих сторон, все виды, где Python отвечает.
        for kind in sources:
            go, py = await twin.both("GET", path(launched, kind, copies[kind]))
            same(go, py, f"запуск: {kind}")
            assert go.json()["has_prep_entity"] and go.json()["prep"]["id"] == sources[kind], go.json()
            go, py = await twin.both("GET", path(prep.id, kind, sources[kind]))
            same(go, py, f"заготовка: {kind}")
            assert go.json()["launched_scenario_id"] == launched, go.json()
        for what, client, url in [
            ("чужой", stranger, path(launched, "npc", copies["npc"])),
            ("нет сценария", twin, path(str(uuid.uuid4()), "npc", copies["npc"])),
            ("нет объекта", twin, path(launched, "npc", str(uuid.uuid4()))),
            ("объект другого сценария", twin, path(launched, "npc", sources["npc"])),
            ("неизвестный вид", twin, path(launched, "dragon", copies["npc"])),
            ("не id", twin, f"/scenarios/abc/entity-lineage/npc/xyz"),
        ]:
            go, py = await client.both("GET", url)
            same(go, py, f"чтение: {what}")

        # Правки: повтор той же правки ничего не меняет, поэтому Python, придя вторым, обязан
        # ответить тем же, что Go.
        base = f"/scenarios/{launched}/entity-lineage"
        for kind in sources:
            fields = {"name": f"{kind} в игре", "description_for_master": "новая тайна", "text": "новый текст",
                      "short_desc": "иной", "data": {"hp": 2}, "tags": ["правка"], "nonsense": 1, "story": None}
            body = {"entity_type": kind, "entity_id": copies[kind], "side": "current", "fields": fields}
            go, py = await twin.both("POST", f"{base}/patch", json=body)
            same(go, py, f"правка запуска: {kind}")
            assert go.status_code == 200 and go.json()["current"]["name"] == f"{kind} в игре", go.text
            go, py = await twin.both("POST", f"{base}/sync", json={"entity_type": kind, "entity_id": copies[kind],
                                                                   "direction": "to_prep"})
            same(go, py, f"в заготовку: {kind}")
            assert go.json()["prep"]["name"] == f"{kind} в игре", go.json()
            body = {"entity_type": kind, "entity_id": copies[kind], "side": "prep",
                    "fields": {"name": f"{kind} в заготовке", "tags": None, "data": {"hp": 9}}}
            go, py = await twin.both("POST", f"{base}/patch", json=body)
            same(go, py, f"правка заготовки: {kind}")
            go, py = await twin.both("POST", f"/scenarios/{prep.id}/entity-lineage/sync",
                                     json={"entity_type": kind, "entity_id": sources[kind], "direction": "to_launched"})
            same(go, py, f"в запуск: {kind}")
            assert go.json()["current"]["name"] == f"{kind} в заготовке", go.json()

        fresh = await launched_only(conn, "npc", launched, "Пришлый")
        later = await world.add_npc(gm, prep.id, "Поздний")
        for what, client, url, body in [
            ("пустое тело", twin, f"{base}/sync", None),
            ("не объект", twin, f"{base}/sync", [1]),
            ("нет полей", twin, f"{base}/sync", {}),
            ("не то направление", twin, f"{base}/sync", {"entity_type": "npc", "entity_id": copies["npc"], "direction": "up"}),
            ("id null", twin, f"{base}/sync", {"entity_type": "npc", "entity_id": None, "direction": "to_prep"}),
            ("fields null", twin, f"{base}/patch", {"entity_type": 1, "entity_id": "x", "side": "prep", "fields": None}),
            ("чужой", stranger, f"{base}/sync", {"entity_type": "npc", "entity_id": copies["npc"], "direction": "to_prep"}),
            ("неизвестный вид", twin, f"{base}/sync", {"entity_type": "dragon", "entity_id": copies["npc"], "direction": "to_prep"}),
            ("нет пары", twin, f"{base}/sync", {"entity_type": "npc", "entity_id": fresh, "direction": "to_prep"}),
            ("нет пары: в запуск", twin, f"{base}/sync", {"entity_type": "npc", "entity_id": fresh, "direction": "to_launched"}),
            ("нет пары: правка", twin, f"{base}/patch", {"entity_type": "npc", "entity_id": fresh, "side": "prep"}),
            ("нет копии", twin, f"/scenarios/{prep.id}/entity-lineage/sync",
             {"entity_type": "npc", "entity_id": later, "direction": "to_launched"}),
            ("пустая правка", twin, f"{base}/patch", {"entity_type": "npc", "entity_id": copies["npc"], "side": "current"}),
        ]:
            go, py = await client.both("POST", url, json=body)
            same(go, py, f"запись: {what}")

        # Пара в заготовке для объекта, заведённого в игре. Python заводит её только персонажу:
        # остальным ORM пишет ссылку на пару раньше самой пары и падает на внешнем ключе.
        theirs = await launched_only(conn, "character", launched, "Новый character")
        hero = await twin.py.post(path(launched, "character", theirs) + "/ensure-prep")
        assert hero.status_code == 200, hero.text
        for kind in sources:
            mine = await launched_only(conn, kind, launched, f"Новый {kind}")
            go = await gm.http.post(path(launched, kind, mine) + "/ensure-prep")
            assert go.status_code == 200, go.text
            pair = go.json()["prep_entity_id"]
            assert go.json()["has_prep_entity"] and go.json()["prep"]["name"] == f"Новый {kind}", go.json()
            table = LINEAGE_TABLES[kind]
            fields = "name, tags::text, data::text, description_for_master, icon_url"
            fields = {"note": "name, tags::text, text, icon_url", "counter": "name, tags::text, value",
                      "obstacle": "name, tags::text, data::text, description_for_master",
                      "character": "name, tags::text, data::text, short_desc, story"}.get(kind, fields)
            got = dict(await conn.fetchrow(f"SELECT {fields} FROM {table} WHERE id = $1", uuid.UUID(pair)))
            want = dict(await conn.fetchrow(f"SELECT {fields} FROM {table} WHERE id = $1", uuid.UUID(mine)))
            if kind == "note":
                want["tags"] = None  # JSON null не переносится
            if kind == "counter":
                want["value"] = 0  # значение у пары своё, по умолчанию
            assert json.loads(json.dumps(got)) == want, f"строка пары: {kind}\n{differ(got, want)}"
            assert await conn.fetchval(f"SELECT source_entity_id FROM {table} WHERE id = $1", uuid.UUID(mine)) == uuid.UUID(pair)
            if kind == "character":
                a = lineage_mask(go.json(), {mine: "своё", pair: "пара"})
                b = lineage_mask(hero.json(), {theirs: "своё", hero.json()["prep_entity_id"]: "пара"})
                assert a == b, f"пара в заготовке: {kind}\n{differ(a, b)}"
                links = [await conn.fetchval("SELECT origin FROM character_scenario WHERE character_id = $1 AND scenario_id = $2",
                                             uuid.UUID(x), p) for x in (pair, hero.json()["prep_entity_id"])]
                assert links == ["native", "native"], links
            else:
                assert await conn.fetchval(f"SELECT scenario_id FROM {table} WHERE id = $1", uuid.UUID(pair)) == p
            go, py = await twin.both("POST", path(launched, kind, mine) + "/ensure-prep")
            same(go, py, f"пара уже есть: {kind}")
        for what, client, url in [
            ("в заготовке", twin, path(prep.id, "npc", sources["npc"]) + "/ensure-prep"),
            ("чужой", stranger, path(launched, "npc", fresh) + "/ensure-prep"),
            ("нет объекта", twin, path(launched, "npc", str(uuid.uuid4())) + "/ensure-prep"),
            ("не id", twin, f"/scenarios/{launched}/entity-lineage/npc/abc/ensure-prep"),
        ]:
            go, py = await client.both("POST", url)
            same(go, py, f"пара: {what}")

        # Локации, сцены и экспозиции Python не показывает (MissingGreenlet) — проверяем только Go.
        for kind, src in [("location", prep.places["лес"]), ("story_beat", str(beat)), ("scene_exposure", str(exposure))]:
            copy = await lineage_copy(conn, kind, launched, src)
            done = await gm.http.get(path(launched, kind, copy))
            assert done.status_code == 200, done.text
            body = done.json()
            assert body["has_prep_entity"] and body["prep"]["id"] == src and body["current"]["id"] == copy, body
            done = await gm.http.post(f"{base}/patch", json={"entity_type": kind, "entity_id": copy, "side": "current",
                                                              "fields": {"name": "Иное", "order_num": 7, "is_shown": True}})
            assert done.status_code == 200 and done.json()["current"]["name"] == "Иное", done.text
            done = await gm.http.post(f"{base}/sync", json={"entity_type": kind, "entity_id": copy, "direction": "to_prep"})
            assert done.status_code == 200 and done.json()["prep"]["name"] == "Иное", done.text
            row = await conn.fetchrow(f"SELECT * FROM {LINEAGE_TABLES[kind]} WHERE id = $1", uuid.UUID(src))
            if kind == "location":
                assert row["is_shown"] is True, dict(row)
            else:
                assert row["order_num"] == 7, dict(row)
            mine = await launched_only(conn, "npc", launched, "x") if kind == "location" else None
            if mine:
                done = await gm.http.post(path(launched, "npc", mine) + "/ensure-prep")
                assert done.status_code == 200, done.text
    finally:
        await conn.close()
        for t in (twin, stranger):
            await t.close()
        for person in (gm, other):
            await person.close()


ARCHIVE_TABLES = ("scenario", "location", "map_object_polygon", "npc", "game_item", "player_character", "item_ownership",
                  "inventory", "inventory_item", "wallet", "story_beat", "scene_exposure", "obstacle", "note", "counter",
                  "scenario_todo", "audio_track", "entity_pack", "entity_pack_member", "scenario_entity_pack_link",
                  "scenario_template_entity_link", "scene_exposure_template_npc", "scene_exposure_template_item")
UUID_RE = __import__("re").compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")


def unzipped(body: bytes) -> dict[str, bytes]:
    import io
    import zipfile
    with zipfile.ZipFile(io.BytesIO(body)) as zf:
        return {name: zf.read(name) for name in zf.namelist()}


def canonical(value: Any) -> Any:
    """Порядок строк в архиве — порядок связей ORM, его никто не обещает: сравниваем отсортированное."""
    if isinstance(value, dict):
        return {k: canonical(v) for k, v in value.items()}
    if isinstance(value, list):
        items = [canonical(v) for v in value]
        return sorted(items, key=lambda v: json.dumps(v, sort_keys=True, ensure_ascii=False))
    if isinstance(value, float) and value.is_integer():
        return int(value)
    return value


def archive_view(body: bytes) -> dict[str, Any]:
    files = unzipped(body)
    out: dict[str, Any] = {}
    for name, raw in files.items():
        if name.endswith(".json"):
            data = json.loads(raw)
            if name == "manifest.json":
                data.pop("exported_at")
                files_order = data.pop("files")
                out["files order"] = files_order
            out[name] = canonical(data)
        else:
            out[name] = raw
    return out


def twin_archive(body: bytes, keep: set[str]) -> tuple[bytes, dict[str, str]]:
    """Тот же архив с новыми id (кроме keep): Go и Python заводят каждый своего двойника."""
    import io
    import zipfile
    mapping: dict[str, str] = {}

    def swap(text: str) -> str:
        def one(m) -> str:
            old = m.group(0)
            if old in keep:
                return old
            return mapping.setdefault(old, str(uuid.uuid4()))
        return UUID_RE.sub(one, text)

    out = io.BytesIO()
    with zipfile.ZipFile(io.BytesIO(body)) as src, zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as dst:
        for name in src.namelist():
            raw = src.read(name)
            if name.endswith(".json"):
                raw = swap(raw.decode()).encode()
            dst.writestr(swap(name), raw)
    return out.getvalue(), {new: old for old, new in mapping.items()}


async def imported_rows(conn: asyncpg.Connection, back: dict[str, str], keep: set[str], scenario: str) -> dict[str, Any]:
    """Строки, которые завёл импорт, с id исходного архива; новые id — «новый»."""
    ids = [uuid.UUID(x) for x in back]
    root = next(uuid.UUID(new) for new, old in back.items() if old == scenario)
    out: dict[str, Any] = {}
    queries = {t: (f"SELECT to_jsonb(t)::text FROM {t} t WHERE id = ANY($1)", ids) for t in ARCHIVE_TABLES}
    queries |= {
        "character_scenario": ("SELECT to_jsonb(t)::text FROM character_scenario t WHERE scenario_id = $1", root),
        "story_beat_location": ("SELECT to_jsonb(t)::text FROM story_beat_location t WHERE story_beat_id = ANY($1)", ids),
        "story_beat_npc": ("SELECT to_jsonb(t)::text FROM story_beat_npc t WHERE story_beat_id = ANY($1)", ids),
        "scene_exposure_npc": ("SELECT to_jsonb(t)::text FROM scene_exposure_npc t WHERE scene_exposure_id = ANY($1)", ids),
        "scene_exposure_item": ("SELECT to_jsonb(t)::text FROM scene_exposure_item t WHERE scene_exposure_id = ANY($1)", ids),
        "scene_exposure_obstacle": ("SELECT to_jsonb(t)::text FROM scene_exposure_obstacle t WHERE scene_exposure_id = ANY($1)", ids),
        "scene_exposure_audio": ("SELECT to_jsonb(t)::text FROM scene_exposure_audio t WHERE scene_exposure_id = ANY($1)", ids),
        "new containers": ("""SELECT to_jsonb(t) - 'changed_at' - 'membership_token' FROM inventory t
                              WHERE (npc_id = ANY($1) OR character_id = ANY($1)) AND NOT id = ANY($1)""", ids),
        "new stacks": ("""SELECT to_jsonb(t)::text FROM inventory_item t WHERE inventory_id IN (SELECT id FROM inventory
                          WHERE (npc_id = ANY($1) OR character_id = ANY($1)) AND NOT id = ANY($1))""", ids),
    }
    for name, (sql, arg) in queries.items():
        rows = []
        for (text,) in await conn.fetch(sql, arg):
            text = UUID_RE.sub(lambda m: back.get(m.group(0), m.group(0) if m.group(0) in keep else "новый"), str(text))
            row = json.loads(text)
            for key in ("created", "edited_at") if name == "scenario" else ("created_at",) if name == "audio_track" else ():
                row.pop(key, None)
            if name not in ("inventory", "wallet"):
                row.pop("changed_at", None)  # служебная колонка базы: время вставки
            rows.append(row)
        out[name] = canonical(rows)
    return out


async def test_scenario_archive_answers_like_python(server):
    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twin, stranger, guest = Twin(gm), Twin(other), Twin(player)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        await enrich_for_clone(conn, prep)
        await fill_primary_pack(conn, prep)
        s = uuid.UUID(prep.id)
        # Предмет, которым НПС владеет по-старому, без контейнера, и картинки: одна есть, другой нет.
        stone = uuid.uuid4()
        await conn.execute("INSERT INTO game_item (id, name, data, scenario_id) VALUES ($1, 'Камень', '{}', $2)", stone, s)
        await conn.execute("INSERT INTO item_ownership (id, item_id, npc_id, qty, equipped) VALUES ($1, $2, $3, 4, true)",
                           uuid.uuid4(), stone, uuid.UUID(prep.npcs["Волк"]))
        (server.media / "icons").mkdir(parents=True, exist_ok=True)
        (server.media / "icons" / f"goblin-{prep.id}.png").write_bytes(b"\x89PNG goblin")
        await conn.execute("UPDATE npc SET icon_url = $2, img_url = '/media/gone/none.png' WHERE id = $1",
                           uuid.UUID(prep.npcs["Гоблин"]), f"/media/icons/goblin-{prep.id}.png")
        await conn.execute("""UPDATE location SET extra_images = '[{"url": "/media/gone/map.png", "title": "План"}]',
                              icon_path = 'icons/none.png' WHERE id = $1""", uuid.UUID(prep.places["лес"]))

        url = f"/scenarios/{prep.id}/export/archive"
        go, py = await twin.both("GET", url)
        assert go.status_code == py.status_code == 200, (go.text[:300], py.text[:300])
        assert go.headers["content-type"] == py.headers["content-type"] == "application/zip"
        assert go.headers["content-disposition"] == py.headers["content-disposition"]
        a, b = archive_view(go.content), archive_view(py.content)
        assert a.keys() == b.keys(), (sorted(a), sorted(b))
        for key in a:
            assert a[key] == b[key], f"архив: {key}\n{differ(a[key], b[key])}" if key.endswith(".json") or key == "files order" \
                else f"архив: {key}"
        assert any(k.startswith("media/icons/goblin") for k in a), sorted(a)
        assert "missing media file: gone/none.png" in a["manifest.json"]["warnings"], a["manifest.json"]
        for what, client, path in [("чужой", stranger, url), ("игрок", guest, url),
                                   ("нет сценария", twin, f"/scenarios/{uuid.uuid4()}/export/archive"),
                                   ("не id", twin, "/scenarios/abc/export/archive")]:
            go, py = await client.both("GET", path)
            same(go, py, f"выгрузка: {what}")

        # Загрузка: каждому свой двойник архива, а сравниваем то, что легло в базу.
        keep = {str(r["id"]) for r in await conn.fetch('SELECT id FROM "user"')}
        source = py.content if False else (await twin.py.get(url)).content
        mine, back_go = twin_archive(source, keep)
        theirs, back_py = twin_archive(source, keep)
        upload = lambda body, label="a.zip": {"files": {"file": (label, body, "application/zip")}}  # noqa: E731
        go = await gm.http.post("/scenarios/import/archive", **upload(mine))
        py = await twin.py.post("/scenarios/import/archive", **upload(theirs))
        assert go.status_code == py.status_code == 200, (go.text, py.text)
        report_go = json.loads(UUID_RE.sub(lambda m: back_go.get(m.group(0), m.group(0)), go.text))
        report_py = json.loads(UUID_RE.sub(lambda m: back_py.get(m.group(0), m.group(0)), py.text))
        assert report_go == report_py, differ(report_go, report_py)
        assert report_go["imported"] and report_go["id"] == prep.id, report_go
        rows_go, rows_py = await imported_rows(conn, back_go, keep, prep.id), await imported_rows(conn, back_py, keep, prep.id)
        for table in rows_go:
            assert rows_go[table] == rows_py[table], f"загрузка: {table}\n{differ(rows_go[table], rows_py[table])}"
        assert rows_go["new containers"] and rows_go["npc"], rows_go["new containers"]
        go = await gm.http.post("/scenarios/import/archive", **upload(mine))
        py = await twin.py.post("/scenarios/import/archive", **upload(theirs))
        assert go.status_code == py.status_code == 200 and go.json()["reason"] == py.json()["reason"] == "scenario_exists"
        assert {**go.json(), "id": None} == {**py.json(), "id": None}

        import io
        import zipfile

        def zipped(files: dict[str, Any]) -> bytes:
            buf = io.BytesIO()
            with zipfile.ZipFile(buf, "w") as zf:
                for name_, body in files.items():
                    zf.writestr(name_, body if isinstance(body, (bytes, str)) else json.dumps(body))
            return buf.getvalue()

        fresh = str(uuid.uuid4())
        good = {"format_version": 1, "root_scenario_id": fresh, "warnings": ["старое"]}
        for what, client, kwargs in [
            ("не zip по имени", twin, upload(mine, "a.rar")),
            ("пустой", twin, upload(b"")),
            ("не архив", twin, upload(b"not a zip")),
            ("без manifest", twin, upload(zipped({"scenario.json": {}}))),
            ("manifest не объект", twin, upload(zipped({"manifest.json": [1]}))),
            ("другая версия", twin, upload(zipped({"manifest.json": good | {"format_version": 2}}))),
            ("без scenario.json", twin, upload(zipped({"manifest.json": good}))),
            ("нет файла", twin, {"data": {"x": "1"}}),
            ("игрок", guest, upload(mine)),
        ]:
            go = await client.person.http.post("/scenarios/import/archive", **kwargs)
            py = await client.py.post("/scenarios/import/archive", **kwargs)
            same(go, py, f"загрузка: {what}")
        go = await gm.http.post("/scenarios/import/archive", **upload(zipped({"manifest.json": {"format_version": "x"}})))
        py = await twin.py.post("/scenarios/import/archive", **upload(zipped({"manifest.json": {"format_version": "x"}})))
        assert go.status_code == py.status_code == 400, (go.text, py.text)
        assert go.json()["detail"].startswith("Некорректный manifest.json") and py.json()["detail"].startswith("Некорректный manifest.json")
        # Минимальный архив: правила неизвестны, у сценария только имя.
        go = await gm.http.post("/scenarios/import/archive", **upload(zipped({
            "manifest.json": good, "scenario.json": {"name": "Пустой", "rule_id_str": "chess"}})))
        assert go.status_code == 200 and go.json()["imported"], go.text
        assert go.json()["warnings"] == ["rules not found on target stand: chess", "старое"], go.json()
        row = await conn.fetchrow("SELECT name, user_id, is_session_snapshot FROM scenario WHERE id = $1", uuid.UUID(fresh))
        assert tuple(row) == ("Пустой", uuid.UUID(gm.id), False), row

        # Чужой адрес картинки Python испортил бы в media://https:/…, Go оставляет как есть.
        await conn.execute("UPDATE npc SET img_url = 'https://example.com/troll.png' WHERE id = $1", uuid.UUID(prep.npcs["Волк"]))
        npcs = json.loads(unzipped((await gm.http.get(url)).content)["npcs.json"])
        assert {n["name"]: n["img_url"] for n in npcs}["Волк"] == "https://example.com/troll.png"
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        for person in (gm, other, player):
            await person.close()


def chronicle_view(done: httpx.Response) -> tuple[int, Any]:
    """Строка хроники без своего id и времени записи: у двойников они свои."""
    code, body = shape(done)
    drop = ("id", "real_at", "created_at")
    if isinstance(body, dict):
        body = {k: v for k, v in body.items() if k not in drop}
    if isinstance(body, list):
        body = [{k: v for k, v in x.items() if k not in drop} if isinstance(x, dict) else x for x in body]
    return code, body


async def test_chronicle_and_seeds_answer_like_python(server):
    table = await world.Table(server).gather()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twin, stranger, guest = Twin(table.gm), Twin(other), Twin(table.p1)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await table.start()
        lid, sid = table.launched_id, table.session_id
        forest = await table.open_scene("Лес")
        bran = table.hero("Бран")
        base = f"/scenarios/{lid}/chronicle"

        # Строки: Go и Python пишут каждый свою, сравниваем всё, кроме id и времени записи.
        made: dict[str, tuple[str, str]] = {}
        for what, body in {
            "заметка в сцене": {"kind": "core:note", "text": "  тишина  ", "subject_id": str(uuid.uuid4()), "scene_id": forest},
            "опыт": {"kind": "plugin:dw:xp", "subject_kind": "character", "subject_id": bran, "payload": {"amount": "2", "why": "бой"}},
            "новый НПС": {"kind": "core:npc_created", "subject_id": str(uuid.uuid4())},
            "в сцене": {"kind": "core:scene_join", "subject_id": str(uuid.uuid4()), "scene_id": forest},
            "без отрисовки": {"kind": "свой", "text": "как есть", "render": "no", "payload": {"b": 1, "a": [1]}},
            "чужая сцена": {"kind": "core:note", "scene_id": str(uuid.uuid4())},
        }.items():
            go, py = await twin.both("POST", base, json=body)
            assert chronicle_view(go) == chronicle_view(py), f"строка: {what}\n{differ(chronicle_view(go), chronicle_view(py))}"
            assert go.status_code == 200, go.text
            made[what] = (go.json()["id"], py.json()["id"])
        note = (await twin.person.http.get(base, params={"kinds": "core:note"})).json()
        assert any(x["location_id"] and x["scene_id"] == forest for x in note), note
        for what, client, kwargs in [
            ("пустое тело", twin, {}),
            ("без вида", twin, {"json": {"text": "x"}}),
            ("payload null", twin, {"json": {"kind": "x", "payload": None}}),
            ("render мимо", twin, {"json": {"kind": "x", "render": "может"}}),
            ("render null", twin, {"json": {"kind": "x", "render": None}}),
            ("игрок", guest, {"json": {"kind": "x"}}),
            ("чужой", stranger, {"json": {"kind": "x"}}),
        ]:
            go, py = await client.both("POST", base, **kwargs)
            same(go, py, f"строка: {what}")
        go, py = await twin.both("POST", f"/scenarios/{uuid.uuid4()}/chronicle", json={"kind": "x"})
        same(go, py, "строка: нет сценария")

        for what, client, params in [
            ("без фильтра", twin, {}),
            ("всё", twin, {"all": "true"}),
            ("по персонажу", twin, {"subject_id": bran}),
            ("по видам", twin, {"kinds": "core:note, plugin:dw:xp,"}),
            ("по сцене", twin, {"scene_id": forest}),
            ("игроку всё нельзя", guest, {"all": "1"}),
            ("игрок по персонажу", guest, {"subject_id": bran}),
            ("чужой", stranger, {"all": "true"}),
            ("кривые", twin, {"subject_id": "x", "all": "может"}),
        ]:
            go, py = await client.both("GET", base, params=params)
            same(go, py, f"хроника: {what}")

        # Правка строки опыта двигает опыт персонажа на разницу: и в Go, и в Python.
        xp = lambda: conn.fetchval("SELECT (data->>'xp')::int FROM player_character WHERE id = $1", uuid.UUID(bran))  # noqa: E731
        start = await xp() or 0
        mine, theirs = made["опыт"]
        go = await twin.person.http.patch(f"{base}/{mine}", json={"payload": {"amount": 5}, "text": "правка"})
        assert await xp() == start + 3
        py = await twin.py.patch(f"{base}/{theirs}", json={"payload": {"amount": 5}, "text": "правка"})
        if not stand.NO_PYTHON:
            # Без Python Go не сбрасывает его снимок стола, и Python считает от опыта до правки Go.
            assert await xp() == start + 6
        assert chronicle_view(go) == chronicle_view(py), differ(chronicle_view(go), chronicle_view(py))
        keys = await conn.fetchval("SELECT data::text FROM player_character WHERE id = $1", uuid.UUID(bran))
        assert '"xp"' in keys
        for what, client, line, kwargs in [
            ("нет строки", twin, str(uuid.uuid4()), {"json": {"text": "x"}}),
            ("не id", twin, "abc", {"json": {}}),
            ("payload список", twin, mine, {"json": {"payload": [1]}}),
            ("игрок", guest, mine, {"json": {"text": "x"}}),
        ]:
            go, py = await client.both("PATCH", f"{base}/{line}", **kwargs)
            same(go, py, f"правка: {what}")

        # Запас жестов игрока.
        seeds = f"/sessions/{sid}/prepared-seeds"
        png = "data:image/png;base64,iVBORw0KGgo="
        go, py = await guest.both("GET", seeds)
        same(go, py, "запас пуст")
        a = await guest.person.http.post(seeds, json={"image": png + "A"})
        b = await guest.py.post(seeds + "/", json={"image": png + "B"})
        assert a.status_code == b.status_code == 200, (a.text, b.text)
        assert (a.json()["position"], b.json()["position"]) == (0, 1)
        assert {k: v for k, v in a.json().items() if k not in ("id", "created_at", "position", "image")} == {}
        for path in (seeds, seeds + "/"):
            go, py = await guest.both("GET", path)
            same(go, py, f"запас: {path}")
        order = {"ids": [b.json()["id"], a.json()["id"]]}
        go, py = await guest.both("PUT", f"{seeds}/reorder", json=order)
        same(go, py, "порядок")
        assert [x["image"][-1] for x in go.json()] == ["B", "A"]
        for what, client, method, path, kwargs in [
            ("мастер не игрок", twin, "GET", seeds, {}),
            ("не картинка", guest, "POST", seeds, {"json": {"image": "data:image/jpeg;base64,x"}}),
            ("большая", guest, "POST", seeds, {"json": {"image": png + "x" * 500_000}}),
            ("без картинки", guest, "POST", seeds, {"json": {}}),
            ("неполный порядок", guest, "PUT", f"{seeds}/reorder", {"json": {"ids": [a.json()["id"]]}}),
            ("порядок null", guest, "PUT", f"{seeds}/reorder", {"json": {"ids": None}}),
            ("чужой жест", guest, "DELETE", f"{seeds}/{uuid.uuid4()}", {}),
            ("не id", guest, "DELETE", f"{seeds}/abc", {}),
            ("не игра", guest, "GET", "/sessions/abc/prepared-seeds", {}),
        ]:
            go, py = await client.both(method, path, **kwargs)
            same(go, py, f"запас: {what}")
        go = await guest.person.http.delete(f"{seeds}/{a.json()['id']}")
        py = await guest.py.delete(f"{seeds}/{b.json()['id']}")
        assert go.json() == py.json() == {"ok": True}
        go, py = await guest.both("GET", seeds)
        same(go, py, "запас после удаления")
        assert go.json() == []
    finally:
        await conn.close()
        for t in (twin, stranger, guest):
            await t.close()
        await other.close()
        await table.close()


def objects_view(done: httpx.Response) -> Any:
    """Пачка тел: порядок и сами тела."""
    if done.status_code != 200:
        return shape(done)
    body = done.json()
    order = [f"{o['object_type']}:{o['object_id']}" for o in body]
    # scenario.characters у Python читается связкой без ORDER BY: под нагрузкой Postgres выбирает
    # другой план и отдаёт персонажей в другом порядке. Место в списке сессии у персонажа то же, что
    # у сцены или локации с тем же номером, а между ними решает id: персонаж двигает и соседей.
    heroes = sorted(x for x in order if x.startswith("player_character:"))
    order = [x for x in order if not x.startswith("player_character:")]
    return 200, order, heroes, {f"{o['object_type']}:{o['object_id']}": o["body"] for o in body}


async def live_objects_alike(twins: list[Twin], sid: str, ids: list[str]) -> None:
    for twin in twins:
        go, py = await twin.both("GET", f"/session/{sid}/visible")
        assert go.status_code == 200, go.text
        assert objects_view(go) == objects_view(py), f"{twin.person.name}: visible\n{differ(objects_view(go), objects_view(py))}"
        for params in ({"ids": ",".join(ids)}, {"ids": ""}, {}, [("ids", "x"), ("ids", ",".join(ids[:3]))]):
            go, py = await twin.both("GET", f"/session/{sid}/objects", params=params)
            assert objects_view(go) == objects_view(py), f"{twin.person.name}: objects {params}\n{differ(objects_view(go), objects_view(py))}"


async def test_live_objects_answer_like_python(server):
    table = await world.Table(server).gather(extras=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    gm, p1, p2, stranger = Twin(table.gm), Twin(table.p1), Twin(table.p2), Twin(other)
    anonymous = httpx.AsyncClient(base_url=str(table.gm.http.base_url), timeout=30)
    try:
        await table.start()
        sid, m = table.session_id, table.m
        forest = await table.open_scene("Лес")
        village = await table.open_scene("Деревня")
        bran, spark = table.hero("Бран"), table.hero("Искра")
        goblin = table.npc("Гоблин")
        await m.act("move_character_to_scene", scene_id=forest, character_id=bran)
        await m.act("move_character_to_scene", scene_id=village, character_id=spark)
        ambush = m.one("location", table.place("Лес"))["scene_exposures"][0]["id"]
        await m.act("apply_exposition", scene_id=forest, from_location_id=table.place("Лес"), exposition_id=ambush)
        await m.act("make_element_public", scene_id=forest, npc_id=goblin, public=True)
        await m.act("make_element_public", scene_id=village, npc_id=table.npc("Волк"), public=True)
        await m.act("create_obstacle", scene_id=forest, obstacle={"name": "Ров", "data": {}, "force": True})
        await m.act("grant_entity_data_access", scene_id=forest, entity_type="npc", entity_id=goblin)
        await m.act("create_scene_canvases", scene_id=village, location_id=table.place("Деревня"))
        canvas = (await stand.eventually(lambda: m.scene(village)["canvases"], what="холст"))[0]["id"]
        await m.act("update_scene_canvas", scene_id=village, canvas_id=canvas, name="Бой", grid_on=True, tokens=[
            {"entity_type": "character", "entity_id": spark, "col": 3, "row": 4},
            {"entity_type": "npc", "entity_id": table.npc("Волк"), "col": 1, "row": 1, "x": 2},
            {"entity_type": "npc", "entity_id": table.npc("Староста"), "col": 2, "row": 2},
        ])
        await m.act("wallet_adjust", character_id=bran, currency="coin", amount=7, reason="клад")
        await table.a.act("note_create", note={"name": "Дневник", "text": "день первый", "tags": ["task"]})
        seat = table.a
        await seat.act("run_scene_action", scene_id=forest, action_key="common.free_dice_roll")
        action = (await stand.eventually(lambda: [a for a in seat.all("action") if a["status"] == "active"], what="ход"))[0]["id"]
        await seat.act("patch_action_step", action_id=action, input={"declaration": "Бран прыгает", "expression": "2d6"})
        await seat.act("submit_action_step", action_id=action, input={})
        await seat.act("submit_action_step", action_id=action, input={"roll_seed": "seed-1"})
        await stand.eventually(lambda: [x for x in m.all("log") if x.get("log_type") == "roll"], what="бросок в журнале")
        await table.settle()

        ids = [f"{kind}:{oid}" for kind, oid in m.objects]
        gesture = next((x.get("gesture_id") for x in m.all("log") if x.get("gesture_id")), None)
        ids += [f"gesture:{gesture or uuid.uuid4()}", f"scene:{uuid.uuid4()}", "мимо", "npc:не-id", f"npc: {goblin}",
                f"NPC:{goblin}", f"npc:{{{goblin.upper()}}}", f"npc:urn:uuid:{goblin}", f"чужое:{goblin}"]
        await live_objects_alike([gm, p1, p2], sid, ids)

        for what, client, path in [
            ("чужой", stranger, f"/session/{sid}/visible"),
            ("чужой: пачка", stranger, f"/session/{sid}/objects?ids=scene:{forest}"),
            ("нет игры", gm, f"/session/{uuid.uuid4()}/visible"),
            ("нет игры: пачка", gm, f"/session/{uuid.uuid4()}/objects"),
            ("кривой id", gm, "/session/x/objects"),
        ]:
            go, py = await client.both("GET", path)
            same(go, py, what)
        go = await anonymous.get(f"/session/{sid}/visible")
        assert go.status_code == 401, go.text
    finally:
        await anonymous.aclose()
        for twin in (gm, p1, p2, stranger):
            await twin.close()
        await table.close()
        await other.close()


async def test_live_objects_refresh_scene_moves_like_python(server):
    """В правилах без «Заявок на изменение» кнопки сцены пересчитываются при каждом чтении."""
    import test_blades_and_john as blades

    async for table in blades.sit(server, "blades_in_the_dark", blades.SCOUNDREL):
        twins = [Twin(table.gm), Twin(table.p1)]
        try:
            ids = [f"scene:{table.scene_id}"] + [f"player_character:{table.hero(h)}" for h in ("Бран", "Искра")]
            await live_objects_alike(twins, table.session_id, ids)
            body = (await twins[0].person.http.get(f"/session/{table.session_id}/objects",
                                                   params={"ids": f"scene:{table.scene_id}"})).json()
            assert body[0]["body"]["available_actions_by_role"]["gm"], body
        finally:
            for twin in twins:
                await twin.close()


def sessions_view(done: httpx.Response) -> Any:
    """Список игр. joined_at у Python — время запуска его процесса: не сравниваем."""
    status, body = shape(done)
    if status == 200:
        for game in body:
            for player in game["players"]:
                player.pop("joined_at", None)
    return status, body


async def test_session_list_answers_like_python(server):
    import redis.asyncio as aredis

    table = await world.Table(server).gather()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twins = [Twin(table.gm), Twin(table.p1), Twin(other)]
    rdb = aredis.from_url(f"redis://redis:6379/{stand.REDIS_DB}")
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await table.start()
        sid = table.session_id
        for twin in twins:
            for path in ("/session", "/session/"):
                go, py = await twin.both("GET", path)
                assert go.status_code == 200, go.text
                assert sessions_view(go) == sessions_view(py), f"{twin.person.name} {path}\n{differ(sessions_view(go), sessions_view(py))}"
        listed = (await table.gm.http.get("/session")).json()
        assert [g["id"] for g in listed] == [sid], listed
        go = await httpx.AsyncClient(base_url=str(table.gm.http.base_url)).get("/session")
        assert go.status_code == 401, go.text

        # Мир игры ушёл из Redis: Go закрывает её как брошенную, и из списка она пропадает у всех.
        await rdb.delete(f"launched:{table.launched_id}")
        assert (await table.gm.http.get("/session")).json() == []
        row = await conn.fetchrow("SELECT is_active, status::text, finished_at FROM game_session WHERE id = $1", uuid.UUID(sid))
        assert not row["is_active"] and row["status"] == "finished_forced" and row["finished_at"], dict(row)
        go, py = await twins[1].both("GET", "/session")
        same(go, py, "после закрытия")
    finally:
        await conn.close()
        await rdb.aclose()
        for twin in twins:
            await twin.close()
        await table.close()
        await other.close()


async def test_game_course_answers_like_python(server):
    from test_auth import service_token

    table = await world.Table(server).gather(extras=True)
    records = await service_token(server, "transcript", "dev-auth-transcript")
    bot = await service_token(server, "telegram-bot", "dev-auth-bot")
    go_http = httpx.AsyncClient(base_url=server.http, timeout=30)
    py_http = httpx.AsyncClient(base_url=f"http://127.0.0.1:{server.python_port}", timeout=30)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))

    async def both(path: str, headers: dict | None = records):
        return await go_http.get(path, headers=headers), await py_http.get(path, headers=headers)

    try:
        await table.start()
        sid, m = table.session_id, table.m
        forest = await table.open_scene("Лес")
        bran = table.hero("Бран")
        await m.act("move_character_to_scene", scene_id=forest, character_id=bran)
        await m.act("wallet_adjust", character_id=bran, currency="coin", amount=7, reason="клад")
        await m.act("wallet_adjust", character_id=bran, currency="bar", amount=2, reason="клад")
        await table.gm.post(f"/scenarios/{table.launched_id}/chronicle", {
            "kind": "core:note", "text": f"Вошли в [//location:{table.place('Лес')}] с  [//npc:{uuid.uuid4()}|кем-то]"})
        seat = table.a
        await seat.act("run_scene_action", scene_id=forest, action_key="common.free_dice_roll")
        action = (await stand.eventually(lambda: [a for a in seat.all("action") if a["status"] == "active"], what="ход"))[0]["id"]
        await seat.act("patch_action_step", action_id=action, input={"declaration": "Бран прыгает", "expression": "2d6"})
        await seat.act("submit_action_step", action_id=action, input={})
        await seat.act("submit_action_step", action_id=action, input={"roll_seed": "seed-1"})
        await stand.eventually(lambda: [x for x in m.all("log") if x.get("log_type") == "roll"], what="бросок в журнале")
        await seat.act("submit_action_step", action_id=action, input={})
        await table.settle()

        path = f"/internal/games/{sid}/course"
        go, py = await both(path)
        assert go.status_code == 200, go.text
        same(go, py, "идущая игра")
        await table.finish()
        go, py = await both(path)
        same(go, py, "сыгранная игра")
        body = go.json()
        assert body["finished_at"] and body["entries"] and body["characters"], body
        assert any(c["wallet"] for c in body["characters"]), body["characters"]
        await conn.execute("UPDATE game_session SET telegram_chat_id = -100, telegram_thread_id = 7 WHERE id = $1", uuid.UUID(sid))
        go, py = await both(path)
        same(go, py, "игра из группы")

        for what, target, headers in [
            ("нет игры", f"/internal/games/{uuid.uuid4()}/course", records),
            ("кривой id", "/internal/games/x/course", records),
            ("без токена", path, None),
            ("чужое право", path, bot),
            ("человек", path, {"Authorization": f"Bearer {table.gm.http.cookies.get('access_token')}"}),
        ]:
            go, py = await both(target, headers)
            same(go, py, what)
    finally:
        await conn.close()
        await go_http.aclose()
        await py_http.aclose()
        await table.close()


def purse_of(seat, who: str) -> dict:
    return next((w["balances"] for w in seat.all("wallet") if w["character_id"] == who), {})


async def test_wallet_socket_answers_like_python(server):
    """Кошелёк за столом считает Go. Те же сообщения столу на Python дают те же ответы и те же деньги."""
    go_t = await world.Table(server).gather(extras=True)
    await go_t.start()
    py_t = await world.Table(server).gather(extras=True)
    await py_t.start()
    py_seats = {
        "m": await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open(),
        "a": await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open(),
        "b": await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open(),
    }
    go_seats = {"m": go_t.m, "a": go_t.a, "b": go_t.b}
    stray = str(uuid.uuid4())

    def body_for(t, raw: dict) -> dict:
        return {k: (t.hero(v[1:]) if isinstance(v, str) and v.startswith("@") else v) for k, v in raw.items()}

    bran_coin = {"character_id": "@Бран", "currency": "coin"}
    steps = [
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 100, "reason": "клад"}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": "-30"}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 0}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": -1000}),
        ("m", "wallet_adjust", None, {"character_id": "@Бран", "currency": "silver", "amount": 5}),
        ("m", "wallet_adjust", None, {"character_id": stray, "currency": "coin", "amount": 5}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 1.5}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 2.0}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": True}),
        ("m", "wallet_adjust", None, {"character_id": None, "currency": "coin", "amount": 1}),
        ("m", "wallet_adjust", None, {"character_id": "@Бран", "amount": 1}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 1, "reason": None}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 1, "user_id": "x"}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 1, "user_id": str(uuid.uuid4())}),
        ("m", "wallet_adjust", None, {**bran_coin, "amount": 1, "created_at": "2026-01-01T00:00:00Z"}),
        ("m", "wallet_adjust", "player", {**bran_coin, "amount": 1}),
        ("a", "wallet_adjust", "master", {**bran_coin, "amount": 1}),
        ("m", "wallet_transfer", None, {"from_character_id": "@Бран", "to_character_id": "@Искра",
                                        "currency": "coin", "amount": 20, "reason": "долг"}),
        ("m", "wallet_transfer", None, {"from_character_id": "@Бран", "to_character_id": "@Бран",
                                        "currency": "coin", "amount": 1}),
        ("m", "wallet_transfer", None, {"to_character_id": "@Искра", "currency": "coin", "amount": 1}),
        ("m", "wallet_transfer", "player", {"to_character_id": "@Искра", "currency": "coin", "amount": 1}),
        ("a", "wallet_transfer", None, {"to_character_id": "@Искра", "currency": "coin", "amount": 10}),
        ("a", "wallet_transfer", None, {"to_character_id": stray, "currency": "coin", "amount": 1}),
        ("a", "wallet_transfer", "master", {"from_character_id": "@Бран", "to_character_id": "@Искра",
                                            "currency": "coin", "amount": 1}),
        ("b", "wallet_transfer", None, {"to_character_id": "@Бран", "currency": "coin", "amount": 1000}),
        ("b", "wallet_transfer", None, {"to_character_id": "@Бран", "currency": "coin", "amount": -1}),
        ("m", "wallet_convert", None, {"character_id": "@Бран", "from_currency": "coin", "to_currency": "bar", "amount": 20}),
        ("m", "wallet_convert", None, {"character_id": "@Бран", "from_currency": "coin", "to_currency": "bar", "amount": 7}),
        ("m", "wallet_convert", None, {"from_currency": "coin", "to_currency": "bar", "amount": 10}),
        ("a", "wallet_convert", None, {"from_currency": "bar", "to_currency": "coin", "amount": 1}),
        ("a", "wallet_convert", None, {"from_currency": "bar", "to_currency": "bar", "amount": 1}),
        ("b", "wallet_convert", None, {"from_currency": "coin", "to_currency": "bar", "amount": 10}),
    ]
    for i, (who, kind, role, raw) in enumerate(steps):
        answers = []
        for t, seats in ((go_t, go_seats), (py_t, py_seats)):
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, role=role, **body_for(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    # Повтор: тот же client_msg_id после успеха — дубликат, после отказа — выполняется снова.
    for t, seats in ((go_t, go_seats), (py_t, py_seats)):
        m = seats["m"]
        body = body_for(t, {**bran_coin, "amount": 5})
        first = await m.ack(await m.send("wallet_adjust", msg_id=f"twice-{t.session_id}", **body))
        m.acks.clear()
        again = await m.ack(await m.send("wallet_adjust", msg_id=f"twice-{t.session_id}", **body))
        assert first["ok"] and again["duplicate"], (first, again)
        m.acks.clear()
        no = await m.ack(await m.send("wallet_adjust", msg_id=f"no-{t.session_id}", **{**body, "amount": -10**6}))
        m.acks.clear()
        yes = await m.ack(await m.send("wallet_adjust", msg_id=f"no-{t.session_id}", **body))
        assert not no["ok"] and yes["ok"] and not yes["duplicate"], (no, yes)

    for hero in ("Бран", "Искра"):
        go = await go_t.gm.get(f"/scenarios/{go_t.launched_id}/characters/{go_t.hero(hero)}/wallet")
        py = await py_t.gm.get(f"/scenarios/{py_t.launched_id}/characters/{py_t.hero(hero)}/wallet")
        assert wallet_mask(go) == wallet_mask(py), differ(go, py)
    # Деньги доходят до сокетов журналом: и новый кошелёк Искры, и чужой Бран — мастеру.
    for who, hero in (("m", "Бран"), ("m", "Искра"), ("a", "Бран"), ("b", "Искра")):
        def alike(who: str = who, hero: str = hero) -> bool:
            want = purse_of(py_seats[who], py_t.hero(hero))
            return bool(want) and purse_of(go_seats[who], go_t.hero(hero)) == want

        await stand.eventually(alike, what=f"кошелёк {hero} у {who}")
    assert not purse_of(go_t.a, go_t.hero("Искра")), "чужой кошелёк игроку не виден"
    for seat in py_seats.values():
        await seat.close()


UUID_TEXT = __import__("re").compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")


def ids_masked(body: Any) -> Any:
    if isinstance(body, dict):
        return {k: ids_masked(v) for k, v in body.items()}
    if isinstance(body, list):
        return [ids_masked(v) for v in body]
    if isinstance(body, str) and UUID_TEXT.match(body):
        return "<id>"
    return body


async def stored_scenes(session_id: str) -> list:
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        rows = await conn.fetch("SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id",
                                uuid.UUID(session_id))
    finally:
        await conn.close()
    out = [(json.loads(r["body"]), r["version"]) for r in rows]
    out.sort(key=lambda x: x[0].get("_position", 0))
    for body, _ in out:
        body.pop("datetime", None)  # время открытия сцены: столы открыты не в одну секунду
    return [(ids_masked(body), version) for body, version in out]


async def test_scene_flags_socket_answer_like_python(server):
    """Флаги сцены ставит Go. Те же сообщения столу на Python дают те же ответы и те же сцены."""
    tables = []
    for _ in range(2):
        t = await world.Table(server).gather()
        await t.start()
        forest = await t.open_scene("Лес")
        await t.m.act("scene_expand", scene_id=forest)
        cave = await stand.eventually(lambda t=t, forest=forest: next(
            (s["id"] for s in t.m.all("scene") if s["parent_scene_id"] == forest), None), what="подсцена")
        tables.append((t, forest, cave))
    (go_t, go_forest, go_cave), (py_t, py_forest, py_cave) = tables
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    seats = {"go": {"m": go_t.m, "a": go_t.a}, "py": {"m": py_m, "a": py_a}}
    places = {"go": {"forest": go_forest, "cave": go_cave}, "py": {"forest": py_forest, "cave": py_cave}}
    stray = str(uuid.uuid4())
    merge, parent_map = "set_merge_subscenes", "set_show_parent_scene_map"
    steps = [
        ("m", merge, None, {"scene_id": "forest", "value": True}),
        ("m", merge, None, {"scene_id": "forest", "value": True}),
        ("m", merge, None, {"scene_id": "forest", "value": "yes"}),
        ("m", merge, None, {"scene_id": "forest", "value": "maybe"}),
        ("m", merge, None, {"scene_id": "forest", "value": None}),
        ("m", merge, None, {"scene_id": "forest", "value": 2}),
        ("m", merge, None, {"scene_id": "forest"}),
        ("m", merge, None, {"scene_id": "forest", "value": 0}),
        ("m", merge, None, {"scene_id": "forest", "value": 1.0}),
        ("m", merge, None, {"scene_id": stray, "value": False}),
        ("m", merge, None, {"scene_id": "abc", "value": False}),
        ("m", merge, None, {"scene_id": None, "value": False}),
        ("m", merge, "player", {"scene_id": "forest", "value": False}),
        ("a", merge, "master", {"scene_id": "forest", "value": False}),
        ("a", merge, None, {"scene_id": "forest", "value": False}),
        ("m", parent_map, None, {"scene_id": "forest", "value": True}),
        ("m", parent_map, None, {"scene_id": "cave", "value": "on"}),
        ("m", parent_map, None, {"scene_id": "cave", "value": True}),
        ("m", parent_map, None, {"scene_id": "cave", "value": "off"}),
        ("m", parent_map, None, {"scene_id": "cave", "value": "t"}),
        ("m", merge, None, {"scene_id": "cave", "value": True}),
    ]
    for i, (who, kind, role, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            seat = seats[side][who]
            body = {k: places[side].get(v, v) if isinstance(v, str) else v for k, v in raw.items()}
            ack = await seat.ack(await seat.send(kind, role=role, **body))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    go, py = await stored_scenes(go_t.session_id), await stored_scenes(py_t.session_id)
    assert go == py, differ(go, py)
    for name in ("forest", "cave"):
        def alike(name: str = name) -> bool:
            flags = lambda seat, sid: (lambda s: s and (s["merge_subscenes"], s["show_parent_scene_map"]))(  # noqa: E731
                seat.one("scene", sid))
            want = flags(py_m, places["py"][name])
            return bool(want) and flags(go_t.m, places["go"][name]) == want

        await stand.eventually(alike, what=f"флаги сцены {name} у мастера")
    await py_m.close()
    await py_a.close()


UUID_ANYWHERE = __import__("re").compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")


async def table_names(t) -> dict[str, str]:
    """id → понятное имя за этим столом: так столы с разными id сравниваются по смыслу."""
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        launched = uuid.UUID(t.launched_id)
        names = {str(t.gm.id): "мастер", str(t.p1.id): "первый", str(t.p2.id): "вторая"}
        for table in ("location", "npc", "game_item", "obstacle"):
            for row in await conn.fetch(f"SELECT id, name FROM {table} WHERE scenario_id = $1", launched):
                names[str(row["id"])] = f"{table}:{row['name']}"
        for row in await conn.fetch(
                "SELECT pc.id, pc.name, pc.copied_from FROM player_character pc JOIN character_scenario cs"
                " ON cs.character_id = pc.id WHERE cs.scenario_id = $1", launched):
            names[str(row["id"])] = f"hero:{row['name']}"
            if row["copied_from"]:
                names[str(row["copied_from"])] = f"prep-hero:{row['name']}"
        for table in ("npc", "game_item"):
            for row in await conn.fetch(f"SELECT copied_from, name FROM {table} WHERE scenario_id = $1"
                                        " AND copied_from IS NOT NULL", launched):
                names[str(row["copied_from"])] = f"prep-{table}:{row['name']}"
        for row in await conn.fetch("SELECT id, body->>'name' AS name FROM session_scene WHERE session_id = $1",
                                    uuid.UUID(t.session_id)):
            names[str(row["id"])] = f"scene:{row['name']}"
    finally:
        await conn.close()
    return names


def by_names(body: Any, names: dict[str, str]) -> Any:
    if isinstance(body, dict):
        return {by_names(k, names): by_names(v, names) for k, v in body.items()}
    if isinstance(body, list):
        return [by_names(v, names) for v in body]
    if isinstance(body, str):
        return UUID_ANYWHERE.sub(lambda m: names.get(m.group(0), "<id>"), body)
    return body


async def table_state(t) -> dict:
    """Сцены, ходы, «видел» игроков и хроника стола — с именами вместо id."""
    names = await table_names(t)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        sid = uuid.UUID(t.session_id)
        scenes = [[json.loads(r["body"]), r["version"]] for r in await conn.fetch(
            "SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id", sid)]
        scenes.sort(key=lambda x: x[0].get("_position", 0))
        for body, _ in scenes:
            body.pop("datetime", None)
            body.pop("id", None)
        actions = [json.loads(r["body"]) for r in await conn.fetch(
            "SELECT body::text AS body FROM session_action WHERE session_id = $1", sid)]
        seen = [list(r) for r in await conn.fetch(
            "SELECT user_id::text, entity_type, entity_id::text, data_access FROM player_seen"
            " WHERE launched_scenario_id = $1", uuid.UUID(t.launched_id))]
        chronicle = [tuple(r) for r in await conn.fetch(
            "SELECT kind, text, subject_kind, subject_id::text, scene_id::text, location_id::text FROM chronicle_line"
            " WHERE scenario_id = $1 ORDER BY real_at", uuid.UUID(t.launched_id))]
    finally:
        await conn.close()
    out = by_names({"scenes": scenes, "actions": actions, "seen": seen,
                    "chronicle": [list(x) for x in chronicle]}, names)
    out["seen"].sort()
    return out


async def test_scene_actions_socket_answer_like_python(server):
    """Сцены ведёт Go. Те же действия столу на Python дают те же ответы, сцены, «видел» и хронику."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())

    async def scene_id(t, name: str) -> str | None:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            got = await conn.fetchval("SELECT id::text FROM session_scene WHERE session_id = $1 AND body->>'name' = $2",
                                      uuid.UUID(t.session_id), name)
        finally:
            await conn.close()
        return got

    async def resolve(t, raw: dict) -> dict:
        out = {}
        for k, v in raw.items():
            if isinstance(v, str) and ":" in v and v.split(":", 1)[0] in ("place", "npc", "item", "hero", "scene"):
                kind, name = v.split(":", 1)
                v = {"place": t.place, "npc": t.npc, "item": t.item, "hero": t.hero}.get(kind, None)
                v = (await scene_id(t, name)) if kind == "scene" else v(name)
                v = v or stray
            out[k] = v
        return out

    s1, s2, cave = "scene:Сцена 1", "scene:Сцена 2", "scene:Пещера"
    steps = [
        ("m", "add_scene", None, {"location_id": "place:Деревня"}),
        ("m", "add_scene", None, {"location_id": "place:Лес"}),
        ("m", "add_scene", None, {"location_id": stray}),
        ("m", "add_scene", None, {"location_id": "nope"}),
        ("a", "add_scene", None, {"location_id": "place:Лес"}),
        ("a", "add_scene", "master", {"location_id": "place:Лес"}),
        ("m", "move_to_scene", None, {"scene_id": s1, "npc_id": "npc:Гоблин"}),
        ("m", "move_to_scene", None, {"scene_id": s1, "npc_id": "npc:Гоблин"}),
        ("m", "move_to_scene", None, {"scene_id": s1, "item_id": "item:Факел", "npc_id": "npc:Волк"}),
        ("m", "move_to_scene", None, {"scene_id": stray, "npc_id": "npc:Волк"}),
        ("m", "move_to_scene", None, {"scene_id": s1, "npc_id": "x"}),
        ("m", "make_element_public", None, {"scene_id": s1, "npc_id": "npc:Гоблин", "public": True}),
        ("m", "make_element_public", None, {"scene_id": s1, "npc_id": "npc:Гоблин", "public": True}),
        ("m", "make_element_public", None, {"scene_id": s1, "item_id": "item:Сундук", "public": "yes"}),
        ("m", "make_element_public", None, {"scene_id": s1, "npc_id": "npc:Волк", "public": False}),
        ("m", "make_element_public", None, {"scene_id": s1, "npc_id": "npc:Гоблин"}),
        ("m", "move_out_scene", None, {"scene_id": s1, "npc_id": "npc:Волк"}),
        ("m", "move_out_scene", None, {"scene_id": s1, "npc_id": "npc:Волк"}),
        ("m", "move_out_scene", None, {"scene_id": s1, "item_id": "item:Факел", "obstacle_id": stray}),
        ("m", "move_character_to_scene", None, {"scene_id": s1, "character_id": "hero:Бран"}),
        ("m", "move_character_to_scene", None, {"scene_id": s2, "character_id": "hero:Бран"}),
        ("m", "move_character_to_scene", None, {"scene_id": s2, "character_id": "hero:Искра"}),
        ("m", "move_character_to_scene", None, {"scene_id": stray, "character_id": "hero:Искра"}),
        ("m", "update_scene_data", None, {"scene_id": s1, "data": {"weather": "дождь", "n": 1, "deep": {"b": 2, "a": 1}}}),
        ("m", "update_scene_data", None, {"scene_id": s1, "data": None}),
        ("m", "update_scene_data", None, {"scene_id": s1, "data": []}),
        ("m", "set_scene_time", None, {"scene_id": s1, "time": "1200-05-01T21:30:00"}),
        ("m", "set_scene_time", None, {"scene_id": s1, "time": "1200-13-01"}),
        ("m", "set_scene_time", None, {"scene_id": s2, "time": ""}),
        ("m", "set_scene_time", None, {"scene_id": s1, "time": 5}),
        ("m", "set_scene_location", None, {"scene_id": s1, "location_id": "place:Пещера"}),
        ("m", "move_to_scene", None, {"scene_id": s1, "npc_id": "npc:Староста"}),
        ("m", "set_scene_location", None, {"scene_id": s1, "location_id": "place:Деревня"}),
        ("m", "set_scene_location", None, {"scene_id": s1, "location_id": stray}),
        ("m", "scene_expand", None, {"scene_id": s2}),
        ("m", "scene_expand", None, {"scene_id": s2}),
        ("m", "set_show_parent_scene_map", None, {"scene_id": cave, "value": True}),
        ("m", "set_merge_subscenes", None, {"scene_id": s2, "value": True}),
        ("m", "move_character_to_scene", None, {"scene_id": cave, "character_id": "hero:Искра"}),
        ("m", "move_to_scene", None, {"scene_id": cave, "npc_id": "npc:Волк"}),
        ("m", "make_element_public", None, {"scene_id": cave, "npc_id": "npc:Волк", "public": True}),
        ("m", "clear_scene_side", None, {"scene_id": s1, "side": "public"}),
        ("m", "clear_scene_side", None, {"scene_id": s1, "side": "public"}),
        ("m", "clear_scene_side", None, {"scene_id": s1, "side": "middle"}),
        ("m", "scene_collapse", None, {"scene_id": s2}),
        ("m", "scene_collapse", None, {"scene_id": s2}),
        ("m", "scene_expand", None, {"scene_id": s2}),
        ("m", "del_scene", None, {"scene_id": cave, "slot": "top"}),
        ("m", "del_scene", None, {"scene_id": s1, "slot": "side"}),
        ("m", "del_scene", None, {"scene_id": s1}),
        ("m", "del_scene", None, {"scene_id": s1}),
    ]
    for i, (who, kind, role, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, role=role, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    go, py = await table_state(go_t), await table_state(py_t)
    assert go == py, differ(go, py)
    assert go["seen"] and go["chronicle"], go

    async def views(seat, t) -> list:
        names = await table_names(t)
        return sorted(json.dumps(by_names({k: v for k, v in s.items() if k not in ("datetime", "id")}, names),
                                 sort_keys=True, ensure_ascii=False) for s in seat.all("scene"))

    for who in ("m", "a"):
        async def alike(who: str = who) -> bool:
            return await views(sides["go"][1][who], go_t) == await views(sides["py"][1][who], py_t)

        for _ in range(100):
            if await alike():
                break
            await asyncio.sleep(0.1)
        assert await alike(), differ(await views(sides["go"][1][who], go_t), await views(sides["py"][1][who], py_t))
    await py_m.close()
    await py_a.close()


async def canvas_names(t) -> dict[str, str]:
    """Имена холстов и рисунков: их id случайны на каждом столе."""
    names = await table_names(t)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        sid = uuid.UUID(t.session_id)
        for row in await conn.fetch("SELECT body::text AS body FROM session_scene WHERE session_id = $1", sid):
            body = json.loads(row["body"])
            for i, canvas in enumerate(body.get("canvases") or []):
                names[str(canvas["id"])] = f"canvas:{body['name']}:{i}"
        for row in await conn.fetch("SELECT id::text, body->>'name' AS name FROM session_map_overlay"
                                    " WHERE session_id = $1", sid):
            names[row["id"]] = f"overlay:{row['name']}"
    finally:
        await conn.close()
    return names


async def canvas_state(t) -> dict:
    names = await canvas_names(t)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        sid = uuid.UUID(t.session_id)
        scenes = [[json.loads(r["body"]), r["version"]] for r in await conn.fetch(
            "SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id", sid)]
        scenes.sort(key=lambda x: x[0].get("_position", 0))
        for body, _ in scenes:
            body.pop("datetime", None)
            body.pop("id", None)
        overlays = [[json.loads(r["body"]), r["version"]] for r in await conn.fetch(
            "SELECT body::text AS body, version FROM session_map_overlay WHERE session_id = $1", sid)]
        overlays.sort(key=lambda x: x[0].get("_position", 0))
    finally:
        await conn.close()
    return by_names({"scenes": scenes, "overlays": overlays}, names)


async def test_canvas_actions_socket_answer_like_python(server):
    """Холсты и рисунки на карте ведёт Go. Те же действия столу на Python дают те же ответы и строки."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if isinstance(raw, list):
            return [await resolve(t, v) for v in raw]
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind in ("place", "npc", "item", "hero"):
            return {"place": t.place, "npc": t.npc, "item": t.item, "hero": t.hero}[kind](name) or stray
        if kind == "user":
            return str({"first": t.p1.id, "second": t.p2.id}[name])
        if kind in ("scene", "canvas", "overlay"):
            want = f"{kind}:{name}"
            got = next((k for k, v in (await canvas_names(t)).items() if v == want), None)
            return got or stray
        return raw

    s1, s2 = "scene:Сцена 1", "scene:Сцена 2"
    c0, c1 = "canvas:Сцена 1:0", "canvas:Сцена 1:1"
    picture = {"elements": [{"type": "rectangle", "id": "r1", "x": 1.5, "y": 2}], "appState": {"z": 1, "a": [2, 1]}}
    token = {"entity_type": "npc", "entity_id": "npc:Гоблин", "col": 2, "row": "3", "x": 1, "y": None}
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "add_scene", {"location_id": "place:Лес"}),
        ("m", "create_scene_canvases", {"scene_id": s1}),
        ("m", "create_scene_canvases", {"scene_id": s2, "all_maps": True}),
        ("m", "create_scene_canvases", {"scene_id": s2, "location_id": "place:Лес"}),
        ("m", "create_scene_canvases", {"scene_id": stray, "all_maps": True}),
        ("m", "create_scene_canvases", {"scene_id": s1, "all_maps": True}),
        ("m", "create_scene_canvases", {"scene_id": s1, "all_maps": True}),
        ("m", "create_scene_canvases", {"scene_id": s1, "location_id": "place:Деревня"}),
        ("m", "create_scene_canvases", {"scene_id": s1, "all_maps": "nope"}),
        ("a", "create_scene_canvases", {"scene_id": s1, "all_maps": True}),
        ("m", "set_shown_canvas", {"scene_id": s1, "canvas_id": c1}),
        ("m", "set_shown_canvas", {"scene_id": s1, "canvas_id": stray}),
        ("m", "set_shown_canvas", {"scene_id": s2, "canvas_id": c0}),
        ("m", "set_player_canvas", {"scene_id": s1, "player_id": "user:first", "canvas_id": c0}),
        ("m", "set_player_canvas", {"scene_id": s1, "player_id": "user:second", "canvas_id": c1}),
        ("m", "set_player_canvas", {"scene_id": s1, "player_id": "user:second", "canvas_id": stray}),
        ("m", "set_player_canvas", {"scene_id": s1, "player_id": "user:second", "canvas_id": None}),
        ("m", "set_player_canvas", {"scene_id": s1, "player_id": "user:second", "canvas_id": c1}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "tokens": [token], "grid_on": True,
                                      "name": "Площадь"}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0,
                                      "tokens": [{**token, "entity_type": "dragon"}]}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "tokens": [{**token, "col": None}]}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "tokens": [{**token, "col": 1.5}]}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "tokens": [{**token, "x": "2.5"}]}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "tokens": [{**token, "span_w": 2.0}]}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "tokens": "x"}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "grid_on": None, "name": None}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": stray, "grid_on": False}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "canvas_id": c0, "name": "дым",
                                               "scene": picture}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "canvas_id": c1, "name": "кровь"}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "name": "вода", "id": ""}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "nope", "name": "плохой"}}),
        ("m", "save_map_overlay", {"overlay": {"name": "без места"}}),
        ("m", "save_map_overlay", {"overlay": {"id": "overlay:дым", "location_id": "place:Лес", "canvas_id": None,
                                               "name": "дым", "scene": {"b": 1}}}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0,
                                      "mask_ids": ["overlay:дым", "overlay:вода"]}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c1, "mask_ids": ["overlay:кровь", 5]}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c1, "mask_ids": ["overlay:кровь"]}),
        ("m", "delete_map_overlay", {"overlay_id": "overlay:вода"}),
        ("m", "delete_map_overlay", {"overlay_id": stray}),
        ("a", "delete_map_overlay", {"overlay_id": "overlay:кровь"}),
        ("m", "delete_scene_canvas", {"scene_id": s1, "canvas_id": c1}),
        ("m", "delete_scene_canvas", {"scene_id": s1, "canvas_id": stray}),
        ("m", "delete_scene_canvas", {"scene_id": stray, "canvas_id": stray}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    go, py = await canvas_state(go_t), await canvas_state(py_t)
    assert go == py, differ(go, py)
    assert go["overlays"] and any(s[0].get("canvases") for s in go["scenes"]), go

    async def views(seat, t) -> dict:
        names = await canvas_names(t)
        strip = lambda s: {k: v for k, v in s.items() if k not in ("datetime", "id")}  # noqa: E731
        return by_names({"scenes": sorted(json.dumps(strip(s), sort_keys=True, ensure_ascii=False)
                                          for s in seat.all("scene")),
                         "overlays": sorted(json.dumps(o, sort_keys=True, ensure_ascii=False)
                                            for o in seat.init.get("map_overlays") or []),
                         "objects": sorted(json.dumps(o, sort_keys=True, ensure_ascii=False)
                                           for o in seat.all("map_overlay"))}, names)

    for who in ("m", "a"):
        async def alike(who: str = who) -> bool:
            return await views(sides["go"][1][who], go_t) == await views(sides["py"][1][who], py_t)

        for _ in range(100):
            if await alike():
                break
            await asyncio.sleep(0.1)
        assert await alike(), differ(await views(sides["go"][1][who], go_t), await views(sides["py"][1][who], py_t))
    await py_m.close()
    await py_a.close()


def json_pairs(text: str | None) -> Any:
    """JSON с порядком ключей: Go обязан писать словари в том же порядке, что и Python."""
    return None if text is None else json.loads(text, object_pairs_hook=lambda pairs: [list(p) for p in pairs])


async def map_state(t, names: dict[str, str]) -> dict:
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        launched, sid = uuid.UUID(t.launched_id), uuid.UUID(t.session_id)
        places = [[r["name"], json_pairs(r["data"]), json_pairs(r["map"]), r["version"]] for r in await conn.fetch(
            "SELECT name, data::text AS data, excalidraw_map_json::text AS map, version FROM location"
            " WHERE scenario_id = $1 ORDER BY name", launched)]
        polygons = [[r["place"], r["internal_id"], r["name"], r["name_is_manual"], r["color"],
                     json.loads(r["poly"]) if r["poly"] else None, r["target"], r["is_shown"], r["is_line"],
                     r["is_filled"], r["alpha"]] for r in await conn.fetch(
            "SELECT l.name AS place, p.internal_id, p.name, p.name_is_manual, p.color, p.polygon_list::text AS poly,"
            " p.target_location_id::text AS target, p.is_shown, p.is_line, p.is_filled, p.alpha"
            " FROM map_object_polygon p JOIN location l ON l.id = p.source_location_id WHERE l.scenario_id = $1",
            launched)]
        scenes = [[json_pairs(r["body"]), r["version"]] for r in await conn.fetch(
            "SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id", sid)]
        overlays = [[json_pairs(r["body"]), r["version"]] for r in await conn.fetch(
            "SELECT body::text AS body, version FROM session_map_overlay WHERE session_id = $1", sid)]
    finally:
        await conn.close()
    for body, _ in scenes:
        for pair in list(body):
            if pair[0] in ("datetime", "id"):
                body.remove(pair)
    for poly in polygons:
        # Автоимя берёт начало id элемента, а у влитого это начало случайного id рисунка.
        if poly[1] and UUID_ANYWHERE.match(poly[1]) and __import__("re").fullmatch(r"\w+ [0-9a-f]{4}", poly[2]):
            poly[2] = poly[2].split()[0] + " <id4>"
    out = by_names({"places": places, "polygons": polygons, "scenes": scenes, "overlays": overlays}, names)
    out["polygons"].sort(key=lambda p: json.dumps(p, ensure_ascii=False))
    return out


AUTO_POLYGON_NAME = __import__("re").compile(r'"name": "(rectangle|ellipse|diamond|freedraw|line|arrow) [0-9a-f]{4}"')


def polygons_view(body: dict, names: dict[str, str]) -> str:
    """Тело без id, с именами вместо id. Автоимя влитого полигона берёт начало случайного id рисунка,
    а полигоны с одинаковым именем идут по случайному id строки — их сравниваем без порядка."""
    out = by_names({k: v for k, v in body.items() if k != "id"}, names)
    text = lambda v: AUTO_POLYGON_NAME.sub(r'"name": "\1 <id4>"', json.dumps(  # noqa: E731
        v, sort_keys=True, ensure_ascii=False))
    if isinstance(out.get("map_objects"), list):
        out["map_objects"] = sorted(({k: v for k, v in p.items() if k != "id"} for p in out["map_objects"]), key=text)
    return text(out)


async def test_map_actions_socket_answer_like_python(server):
    """Сетку карты и вливание рисунка в карту ведёт Go: карта, полигоны и холсты как у Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    known: dict[str, dict[str, str]] = {"go": {}, "py": {}}
    stray = str(uuid.uuid4())

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if isinstance(raw, list):
            return [await resolve(t, v) for v in raw]
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind == "place":
            return t.place(name) or stray
        if kind in ("scene", "canvas", "overlay"):
            want = f"{kind}:{name}"
            return next((k for k, v in (await canvas_names(t)).items() if v == want), None) or stray
        return raw

    s1, c0 = "scene:Сцена 1", "canvas:Сцена 1:0"
    picture = {
        "elements": [
            {"id": "house", "type": "rectangle", "x": 10, "y": 10, "width": 100, "height": 50,
             "backgroundColor": "transparent", "strokeColor": "#123456"},
            {"id": "label1", "type": "text", "text": " Дом ", "containerId": "house",
             "x": 20, "y": 20, "width": 10, "height": 10},
            {"id": "pond", "type": "ellipse", "x": 200, "y": 100, "width": 60.5, "height": -40,
             "backgroundColor": "#00ff00"},
            {"id": "t2", "type": "text", "text": "Пруд", "x": 225, "y": 75, "width": 10, "height": 5},
            {"id": "road", "type": "line", "x": 0.25, "y": 0, "points": [[0, 0], [50, 25.5], [100, "3"]]},
            {"id": "gone", "type": "diamond", "isDeleted": True, "x": 0, "y": 0, "width": 5, "height": 5},
            {"id": "gem", "type": "diamond", "x": 300, "y": 300, "width": 20, "height": 20.1},
            {"type": "rectangle", "x": 1, "y": 1, "width": 2, "height": 2},
            {"id": "dot", "type": "freedraw", "x": 5, "y": 5, "points": [[0, 0]]},
            {"id": "pic", "type": "image", "x": 0, "y": 0, "fileId": "f1"},
            "junk",
        ],
        "files": {"f1": {"mimeType": "image/png", "id": "f1"}},
        "appState": {"viewBackgroundColor": "#fff", "zoom": 1},
    }
    second = {"elements": [
        {"id": "house", "type": "rectangle", "x": 500, "y": 500, "width": 10, "height": 10},
        {"id": "n", "type": "text", "text": 42, "x": 502, "y": 502, "width": 1, "height": 1},
        {"id": "arrow", "type": "arrow", "x": 1, "y": 2, "points": [[0, 0], [3, 4]], "strokeColor": "#abc"},
    ], "files": {"f1": {"id": "f1", "mimeType": "image/jpeg"}, "f2": {"id": "f2"}}}
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "create_scene_canvases", {"scene_id": s1, "all_maps": True}),
        ("m", "set_location_map_grid", {"location_id": "place:Деревня",
                                        "map_grid": {"size": 32, "shown": True, "origin": {"y": 2, "x": 0.5}}}),
        ("m", "set_location_map_grid", {"location_id": "place:Деревня", "map_grid": {"size": 48}}),
        ("m", "set_location_map_grid", {"location_id": "place:Лес", "map_grid": {}}),
        ("m", "set_location_map_grid", {"location_id": stray, "map_grid": {"size": 1}}),
        ("m", "set_location_map_grid", {"location_id": "place:Деревня", "map_grid": "x"}),
        ("a", "set_location_map_grid", {"location_id": "place:Деревня", "map_grid": {"size": 2}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "canvas_id": c0, "name": "дом",
                                               "scene": picture}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "name": "второй", "scene": second}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Лес", "name": "лесной",
                                               "scene": {"elements": [{"id": "r", "type": "rectangle", "x": 1,
                                                                       "y": 1, "width": 3, "height": 3}]}}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Пещера", "name": "пустой", "scene": {}}}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0,
                                      "mask_ids": ["overlay:дом", "overlay:второй"]}),
        ("m", "merge_map_overlay", {"overlay_id": "overlay:дом"}),
        ("m", "merge_map_overlay", {"overlay_id": "overlay:дом"}),
        ("m", "merge_map_overlay", {"overlay_id": "overlay:второй"}),
        ("m", "merge_map_overlay", {"overlay_id": "overlay:лесной"}),
        ("m", "merge_map_overlay", {"overlay_id": "overlay:пустой"}),
        ("m", "merge_map_overlay", {"overlay_id": stray}),
        ("m", "merge_map_overlay", {"overlay_id": "nope"}),
        ("a", "merge_map_overlay", {"overlay_id": stray}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            known[side].update(await canvas_names(t))
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    go, py = await map_state(go_t, known["go"]), await map_state(py_t, known["py"])
    assert go == py, differ(go, py)
    assert len(go["polygons"]) > 5 and not go["overlays"], go

    async def views(seat, side: str) -> list:
        return sorted(polygons_view(body, known[side]) for body in seat.all("location"))

    for who in ("m", "a"):
        async def alike(who: str = who) -> bool:
            return await views(sides["go"][1][who], "go") == await views(sides["py"][1][who], "py")

        for _ in range(100):
            if await alike():
                break
            await asyncio.sleep(0.1)
        assert await alike(), differ(await views(sides["go"][1][who], "go"), await views(sides["py"][1][who], "py"))
    await py_m.close()
    await py_a.close()


async def test_entity_actions_socket_answer_like_python(server):
    """Полигон карты, скрытая локация и мёртвый НПС из сокета: Go пишет строки сценария как Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())

    async def polygon(t, suffix: str) -> str:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            got = await conn.fetchval(
                "SELECT p.id::text FROM map_object_polygon p JOIN location l ON l.id = p.source_location_id"
                " WHERE l.scenario_id = $1 AND p.internal_id LIKE $2", uuid.UUID(t.launched_id), f"%:{suffix}")
        finally:
            await conn.close()
        return got or stray

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind in ("place", "npc"):
            return {"place": t.place, "npc": t.npc}[kind](name) or stray
        if kind == "poly":
            return await polygon(t, name)
        if kind == "overlay":
            return next((k for k, v in (await canvas_names(t)).items() if v == raw), None) or stray
        return raw

    picture = {"elements": [
        {"id": "house", "type": "rectangle", "x": 10, "y": 10, "width": 100, "height": 50},
        {"id": "well", "type": "ellipse", "x": 200, "y": 100, "width": 20, "height": 20},
    ]}
    steps = [
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "name": "дом", "scene": picture}}),
        ("m", "merge_map_overlay", {"overlay_id": "overlay:дом"}),
        ("m", "set_location_check", {"location_id": "place:Деревня", "polygon_id": "poly:house", "is_visible": False}),
        ("m", "set_location_check", {"location_id": "place:Деревня", "polygon_id": "poly:house", "is_visible": False}),
        ("m", "set_location_check", {"location_id": stray, "polygon_id": "poly:well", "is_visible": "no"}),
        ("m", "set_location_check", {"location_id": "place:Деревня", "polygon_id": "poly:well", "is_visible": True}),
        ("m", "set_location_check", {"location_id": "place:Деревня", "polygon_id": stray, "is_visible": True}),
        ("m", "set_location_check", {"location_id": "place:Деревня", "polygon_id": "poly:house", "is_visible": None}),
        ("a", "set_location_check", {"location_id": "place:Деревня", "polygon_id": "poly:house", "is_visible": True}),
        ("m", "toggle_location_hidden", {"location_id": "place:Лес", "hidden": True}),
        ("m", "toggle_location_hidden", {"location_id": "place:Лес", "hidden": True}),
        ("m", "toggle_location_hidden", {"location_id": "place:Деревня", "hidden": "yes"}),
        ("m", "toggle_location_hidden", {"location_id": "place:Деревня", "hidden": False}),
        ("m", "toggle_location_hidden", {"location_id": "place:Деревня", "hidden": False}),
        ("m", "toggle_location_hidden", {"location_id": "place:Пещера", "hidden": 1}),
        ("m", "toggle_location_hidden", {"location_id": stray, "hidden": True}),
        ("m", "toggle_location_hidden", {"location_id": "place:Лес"}),
        ("a", "toggle_location_hidden", {"location_id": "place:Лес", "hidden": False}),
        ("m", "make_npc_dead", {"npc_id": "npc:Гоблин", "is_dead": True}),
        ("m", "make_npc_dead", {"npc_id": "npc:Гоблин", "is_dead": True}),
        ("m", "make_npc_dead", {"npc_id": "npc:Волк", "is_dead": True}),
        ("m", "make_npc_dead", {"npc_id": "npc:Волк", "is_dead": False}),
        ("m", "make_npc_dead", {"npc_id": "npc:Староста", "is_dead": False}),
        ("m", "make_npc_dead", {"npc_id": stray, "is_dead": True}),
        ("m", "make_npc_dead", {"npc_id": "npc:Гоблин", "is_dead": "maybe"}),
        ("a", "make_npc_dead", {"npc_id": "npc:Гоблин", "is_dead": False}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def rows(t) -> dict:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            launched = uuid.UUID(t.launched_id)
            places = [list(r) for r in await conn.fetch(
                "SELECT name, tags::text, version FROM location WHERE scenario_id = $1 ORDER BY name", launched)]
            npcs = [list(r) for r in await conn.fetch(
                "SELECT name, tags::text, data::text, version FROM npc WHERE scenario_id = $1 ORDER BY name", launched)]
            polys = [list(r) for r in await conn.fetch(
                "SELECT p.internal_id, p.is_shown FROM map_object_polygon p JOIN location l"
                " ON l.id = p.source_location_id WHERE l.scenario_id = $1 ORDER BY 1", launched)]
        finally:
            await conn.close()
        for row in places + npcs:
            row[1] = json.loads(row[1]) if row[1] else row[1]
        for row in npcs:
            row[2] = json.loads(row[2]) if row[2] else row[2]
        for row in polys:
            row[0] = row[0].split(":", 1)[-1]
        return {"places": places, "npcs": npcs, "polys": polys}

    go, py = await rows(go_t), await rows(py_t)
    assert go == py, differ(go, py)
    assert ["dead"] in [n[1] for n in go["npcs"]] and [False] != [p[1] for p in go["polys"]], go

    async def views(seat, t) -> list:
        names = await table_names(t)
        return sorted(polygons_view(body, names) for kind in ("location", "npc") for body in seat.all(kind))

    for who in ("m", "a"):
        async def alike(who: str = who) -> bool:
            return await views(sides["go"][1][who], go_t) == await views(sides["py"][1][who], py_t)

        for _ in range(100):
            if await alike():
                break
            await asyncio.sleep(0.1)
        assert await alike(), differ(await views(sides["go"][1][who], go_t), await views(sides["py"][1][who], py_t))
    await py_m.close()
    await py_a.close()


async def test_obstacle_actions_socket_answer_like_python(server):
    """Препятствия из сокета ведёт Go: правила проверяют карточку, препятствие встаёт в сцену и в строки."""
    async def with_obstacles(t):
        # Препятствия заготовки: в мире стола их нет, а update_obstacle пишет data и теги строки.
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            for name, data, tags in (("Бурелом", "{}", '["старый"]'), ("Пень", "{}", None), ("Камень", '{"w": 1}', "[]")):
                await conn.execute("INSERT INTO obstacle (id, scenario_id, name, data, tags) VALUES ($1, $2, $3,"
                                   " $4::json, $5::json)", uuid.uuid4(), uuid.UUID(t.prep.id), name, data, tags)
        finally:
            await conn.close()
        await t.gm.post(f"/scenarios/{t.prep.id}/tags", {"key": "evening", "label": "Вечер"})
        return t

    go_t = await with_obstacles(await world.Table(server).gather())
    await go_t.start(tags=["evening"])
    py_t = await with_obstacles(await world.Table(server).gather())
    await py_t.start(tags=["evening"])
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray, fixed = str(uuid.uuid4()), str(uuid.uuid4())

    async def obstacle_row(t, name: str) -> str | None:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return await conn.fetchval("SELECT id::text FROM obstacle WHERE scenario_id = $1 AND name = $2",
                                       uuid.UUID(t.launched_id), name)
        finally:
            await conn.close()

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind == "place":
            return t.place(name) or stray
        if kind == "obst":
            return await obstacle_row(t, name) or stray
        if kind == "scene":
            return next((k for k, v in (await canvas_names(t)).items() if v == raw), None) or stray
        return raw

    s1 = "scene:Сцена 1"
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "create_obstacle", {"scene_id": s1, "obstacle": {
            "name": "Завал", "description_for_master": "тайна", "data": {"b": 1, "a": [2]}, "tags": ["камни"]}}),
        ("m", "create_obstacle", {"scene_id": s1, "obstacle": {"id": fixed, "name": "Стена", "tags": None}}),
        ("m", "update_obstacle", {"scene_id": s1, "obstacle": {"id": fixed, "name": "Стена-2", "tags": ["x", "x"]}}),
        ("m", "update_obstacle", {"scene_id": s1, "obstacle": {"name": "без id"}}),
        ("m", "create_obstacle", {"scene_id": stray, "obstacle": {"name": "Нигде"}}),
        ("m", "create_obstacle", {"scene_id": s1, "obstacle": None}),
        ("m", "create_obstacle", {"scene_id": s1, "obstacle": "abc"}),
        ("m", "create_obstacle", {"scene_id": s1, "obstacle": {"name": 5}}),
        ("m", "create_obstacle", {"scene_id": s1, "obstacle": {"id": "nope", "name": "кривой"}}),
        ("m", "create_obstacle", {"scene_id": s1}),
        ("m", "update_obstacle", {"scene_id": s1, "obstacle": {
            "id": "obst:Бурелом", "name": "Бурелом", "data": {"hp": 3}, "tags": ["лес"], "force": True}}),
        ("m", "make_element_public", {"scene_id": s1, "obstacle_id": fixed, "public": True}),
        ("m", "update_obstacle", {"scene_id": s1, "obstacle": {
            "id": fixed, "name": "Стена-3", "description_for_players": "серая"}}),
        ("m", "update_obstacle", {"scene_id": stray, "obstacle": {"id": fixed, "name": "Стена-4"}}),
        ("a", "create_obstacle", {"scene_id": s1, "obstacle": {"name": "игрок"}}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def rows(t) -> dict:
        names = await table_names(t)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            obstacles = [[r["name"], json_pairs(r["data"]), json_pairs(r["tags"]), r["version"]] for r in await conn.fetch(
                "SELECT name, data::text AS data, tags::text AS tags, version FROM obstacle WHERE scenario_id = $1"
                " ORDER BY name", uuid.UUID(t.launched_id))]
            scenes = [[json_pairs(r["body"]), r["version"]] for r in await conn.fetch(
                "SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id",
                uuid.UUID(t.session_id))]
        finally:
            await conn.close()
        for body, _ in scenes:
            for pair in list(body):
                if pair[0] in ("datetime", "id"):
                    body.remove(pair)
        return by_names({"obstacles": obstacles, "scenes": scenes}, names)

    go, py = await rows(go_t), await rows(py_t)
    assert go == py, differ(go, py)
    assert "Стена-3" in json.dumps(go, ensure_ascii=False) and "evening" in json.dumps(go, ensure_ascii=False), go
    assert ["Бурелом", [["hp", 3]], ["лес"]] in [o[:3] for o in go["obstacles"]], go["obstacles"]

    async def views(seat, t) -> list:
        names = await table_names(t)
        return sorted(json.dumps(by_names({k: v for k, v in s.items() if k not in ("datetime", "id")}, names),
                                 sort_keys=True, ensure_ascii=False) for s in seat.all("scene"))

    for who in ("m", "a"):
        async def alike(who: str = who) -> bool:
            return await views(sides["go"][1][who], go_t) == await views(sides["py"][1][who], py_t)

        for _ in range(100):
            if await alike():
                break
            await asyncio.sleep(0.1)
        assert await alike(), differ(await views(sides["go"][1][who], go_t), await views(sides["py"][1][who], py_t))
    await py_m.close()
    await py_a.close()


async def test_container_actions_socket_answer_like_python(server):
    """Контейнеры из сокета ведёт Go: завести, изменить, удалить, переложить предмет мастером и игроком."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())
    boxes_sql = (
        "SELECT i.id, i.name, coalesce(pc.name, n.name, '-') AS owner, i.open_to_players, i.is_default,"
        " i.data::text AS data, i.version FROM inventory i"
        " LEFT JOIN player_character pc ON pc.id = i.character_id LEFT JOIN npc n ON n.id = i.npc_id"
        " WHERE i.scenario_id = $1 OR i.character_id IN (SELECT character_id FROM character_scenario"
        " WHERE scenario_id = $1) OR i.npc_id IN (SELECT id FROM npc WHERE scenario_id = $1)")

    async def lookup(t, kind: str, name: str) -> str | None:
        launched = uuid.UUID(t.launched_id)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            if kind == "item":
                return await conn.fetchval("SELECT id::text FROM game_item WHERE scenario_id = $1 AND name = $2"
                                           " ORDER BY ctid LIMIT 1", launched, name)
            if kind == "hero":
                return await conn.fetchval("SELECT pc.id::text FROM player_character pc JOIN character_scenario cs"
                                           " ON cs.character_id = pc.id WHERE cs.scenario_id = $1 AND pc.name = $2",
                                           launched, name)
            if kind == "npc":
                return await conn.fetchval("SELECT id::text FROM npc WHERE scenario_id = $1 AND name = $2",
                                           launched, name)
            owner, box = name.split("/", 1)
            found = [str(r["id"]) for r in await conn.fetch(boxes_sql, launched)
                     if r["owner"] == owner and r["name"] == box]
            assert len(found) <= 1, (name, found)
            return found[0] if found else None
        finally:
            await conn.close()

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind == "place":
            return t.place(name) or stray
        if kind == "scene":
            return next((k for k, v in (await canvas_names(t)).items() if v == raw), None) or stray
        if kind in ("item", "hero", "npc", "box"):
            return await lookup(t, kind, name) or stray
        return raw

    s1 = "scene:Сцена 1"
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "move_to_scene", {"scene_id": s1, "item_id": "item:Факел"}),
        ("m", "move_to_scene", {"scene_id": s1, "item_id": "item:Сундук"}),
        ("m", "make_element_public", {"scene_id": s1, "item_id": "item:Сундук", "public": True}),
        ("m", "create_container", {"name": "  Общий ларь ", "open_to_players": True}),
        ("m", "create_container", {"name": "", "npc_id": "npc:Гоблин", "open_to_players": True}),
        ("m", "create_container", {"name": "Рюкзак", "character_id": "hero:Бран"}),
        ("m", "create_container", {"name": "двое", "character_id": "hero:Бран", "npc_id": "npc:Волк"}),
        ("m", "create_container", {"name": None}),
        ("m", "create_container", {"name": "Закрытый", "open_to_players": None}),
        ("m", "create_container", {"name": "Закрытый"}),
        ("m", "update_container", {"container_id": "box:-/Закрытый", "name": "  ", "data": {"b": 1, "a": [2]}}),
        ("m", "update_container", {"container_id": "box:Бран/Рюкзак", "open_to_players": True}),
        ("m", "update_container", {"container_id": stray, "name": "нет"}),
        ("m", "update_container", {"container_id": "box:-/Общий ларь", "open_to_players": False, "name": "Ларь"}),
        ("m", "update_container", {"container_id": "box:-/Ларь", "data": "x"}),
        ("m", "update_container", {"container_id": "box:-/Ларь", "open_to_players": "yes"}),
        ("m", "move_to_container", {"item_id": "item:Меч", "to_container_id": "box:Бран/Рюкзак"}),
        ("a", "move_to_container", {"item_id": "item:Меч", "to_container_id": "box:-/Ларь"}),
        ("m", "update_container", {"container_id": "box:-/Ларь", "open_to_players": True}),
        ("a", "move_to_container", {"item_id": "item:Меч", "to_container_id": "box:-/Ларь"}),
        ("a", "move_to_container", {"item_id": "item:Лук", "to_container_id": "box:Бран/Рюкзак"}),
        ("a", "move_to_container", {"item_id": "item:Факел", "to_container_id": "box:Бран/Рюкзак"}),
        ("a", "move_to_container", {"item_id": "item:Меч", "to_container_id": "box:Гоблин/Контейнер"}),
        ("m", "move_to_container", {"item_id": "item:Факел", "to_container_id": "box:Гоблин/Контейнер"}),
        ("m", "move_to_container", {"item_id": "item:Сундук", "to_container_id": "box:Бран/Рюкзак", "qty": 1}),
        ("m", "move_to_container", {"item_id": "item:Лук", "to_container_id": "box:-/Ларь", "qty": 0}),
        ("m", "move_to_container", {"item_id": "item:Лук", "to_container_id": stray}),
        ("m", "move_to_container", {"item_id": stray, "to_container_id": "box:-/Ларь"}),
        ("a", "move_to_container", {"item_id": "item:Меч", "to_container_id": "box:Бран/Снаряжение", "qty": "1"}),
        ("m", "delete_container", {"container_id": "box:-/Ларь"}),
        ("m", "delete_container", {"container_id": "box:Бран/Снаряжение"}),
        ("m", "delete_container", {"container_id": stray}),
        ("m", "delete_container", {"container_id": "box:Бран/Рюкзак"}),
        ("a", "create_container", {"name": "игрок"}),
        ("a", "delete_container", {"container_id": "box:-/Закрытый"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def names_of(t) -> dict[str, str]:
        names = await table_names(t)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            for r in await conn.fetch(boxes_sql, uuid.UUID(t.launched_id)):
                names[str(r["id"])] = f"box:{r['owner']}/{r['name']}"
        finally:
            await conn.close()
        return names

    async def rows(t) -> dict:
        names = await names_of(t)
        launched = uuid.UUID(t.launched_id)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            found = await conn.fetch(boxes_sql, launched)
            boxes = sorted([r["owner"], r["name"], r["open_to_players"], r["is_default"], json_pairs(r["data"]),
                            r["version"]] for r in found)
            links = sorted([names[str(r["inventory_id"])], r["name"], r["qty"], r["equipped"]] for r in await conn.fetch(
                "SELECT ii.inventory_id, g.name, ii.qty, ii.equipped FROM inventory_item ii JOIN game_item g"
                " ON g.id = ii.item_id WHERE ii.inventory_id = ANY($1::uuid[])", [r["id"] for r in found]))
            items = [list(r) for r in await conn.fetch(
                "SELECT name, count(*) FROM game_item WHERE scenario_id = $1 GROUP BY name ORDER BY name", launched)]
            scenes = [[json_pairs(r["body"]), r["version"]] for r in await conn.fetch(
                "SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id",
                uuid.UUID(t.session_id))]
        finally:
            await conn.close()
        for body, _ in scenes:
            for pair in list(body):
                if pair[0] in ("datetime", "id"):
                    body.remove(pair)
        return by_names({"boxes": boxes, "links": links, "items": items, "scenes": scenes}, names)

    go, py = await rows(go_t), await rows(py_t)
    assert go == py, differ(go, py)
    text = json.dumps(go, ensure_ascii=False)
    assert "Общий ларь" not in text and "box:Гоблин/Контейнер" in text and "Закрытый" in text, go
    assert ["box:Гоблин/Контейнер", "Факел", 1, False] in go["links"], go["links"]

    def loose(body: Any) -> Any:
        # Предметы в контейнере идут порядком строк inventory_item, а он после перекладываний
        # зависит от того, куда Postgres положил строку: так и у Python. Порядок в сценах строгий.
        if isinstance(body, dict):
            return {k: sorted((loose(x) for x in v), key=lambda x: json.dumps(x, sort_keys=True, ensure_ascii=False))
                    if k in ("items", "owned_items") and isinstance(v, list) else loose(v) for k, v in body.items()}
        if isinstance(body, list):
            return [loose(x) for x in body]
        return body

    async def views(seat, t) -> list:
        names = await names_of(t)
        return sorted(json.dumps(loose(by_names({k: v for k, v in body.items() if k not in ("datetime", "changed_at")},
                                                names)), sort_keys=True, ensure_ascii=False)
                      for kind in ("inventory", "scene", "player_character", "npc") for body in seat.all(kind))

    for who in ("m", "a"):
        # Под нагрузкой всего набора журнал догоняет места не сразу: сравнивается один и тот же снимок.
        for _ in range(300):
            seen_go, seen_py = await views(sides["go"][1][who], go_t), await views(sides["py"][1][who], py_t)
            if seen_go == seen_py:
                break
            await asyncio.sleep(0.1)
        assert seen_go == seen_py, differ(seen_go, seen_py)
    await py_m.close()
    await py_a.close()


async def test_item_actions_socket_answer_like_python(server):
    """Предметы из сокета ведёт Go: мастер перекладывает, игрок бросает в сцену и подбирает."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())

    async def lookup(t, kind: str, name: str) -> str | None:
        launched = uuid.UUID(t.launched_id)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            if kind == "item":
                return await conn.fetchval("SELECT id::text FROM game_item WHERE scenario_id = $1 AND name = $2"
                                           " ORDER BY ctid LIMIT 1", launched, name)
            if kind == "hero":
                return await conn.fetchval("SELECT pc.id::text FROM player_character pc JOIN character_scenario cs"
                                           " ON cs.character_id = pc.id WHERE cs.scenario_id = $1 AND pc.name = $2",
                                           launched, name)
            return await conn.fetchval("SELECT id::text FROM npc WHERE scenario_id = $1 AND name = $2", launched, name)
        finally:
            await conn.close()

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind == "place":
            return t.place(name) or stray
        if kind == "scene":
            return next((k for k, v in (await canvas_names(t)).items() if v == raw), None) or stray
        if kind in ("item", "hero", "npc"):
            return await lookup(t, kind, name) or stray
        return raw

    s1, s2 = "scene:Сцена 1", "scene:Сцена 2"
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "add_scene", {"location_id": "place:Лес"}),
        ("m", "move_to_scene", {"scene_id": s1, "item_id": "item:Факел"}),
        ("m", "move_item", {"item_id": "item:Факел", "to_character_id": "hero:Бран"}),
        ("a", "drop_item", {"item_id": "item:Факел"}),
        ("m", "move_character_to_scene", {"scene_id": s2, "character_id": "hero:Бран"}),
        ("a", "drop_item", {"item_id": "item:Меч"}),
        ("a", "drop_item", {"item_id": "item:Меч"}),
        ("a", "take_item", {"item_id": "item:Меч"}),
        ("a", "take_item", {"item_id": "item:Сундук"}),
        ("m", "move_item", {"item_id": "item:Сундук", "to_location_id": "place:Лес"}),
        ("a", "take_item", {"item_id": "item:Сундук"}),
        ("m", "move_item", {"item_id": "item:Лук", "to_npc_id": "npc:Гоблин"}),
        ("m", "move_item", {"item_id": "item:Лук", "to_location_id": "place:Деревня"}),
        ("m", "move_item", {"item_id": "item:Лук", "to_location_id": stray}),
        ("m", "move_item", {"item_id": stray, "to_character_id": "hero:Бран"}),
        ("m", "move_item", {"item_id": "item:Меч", "to_character_id": stray}),
        ("a", "move_item", {"item_id": "item:Меч", "to_location_id": "place:Лес"}),
        ("a", "drop_item", {"item_id": "item:Лук"}),
        ("m", "move_item", {"item_id": "item:Факел", "to_character_id": "hero:Искра", "to_npc_id": "npc:Гоблин"}),
        ("m", "drop_item", {"item_id": "item:Факел"}),
        ("a", "take_item", {"item_id": "x"}),
        ("a", "drop_item", {"item_id": "item:Сундук"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def rows(t) -> dict:
        names = await table_names(t)
        launched = uuid.UUID(t.launched_id)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            links = sorted([r["owner"], r["box"], r["name"], r["qty"]] for r in await conn.fetch(
                "SELECT coalesce(pc.name, n.name, '-') AS owner, i.name AS box, g.name, l.qty FROM inventory_item l"
                " JOIN inventory i ON i.id = l.inventory_id JOIN game_item g ON g.id = l.item_id"
                " LEFT JOIN player_character pc ON pc.id = i.character_id LEFT JOIN npc n ON n.id = i.npc_id"
                " WHERE g.scenario_id = $1", launched))
            boxes = sorted([r["owner"], r["name"], r["is_default"]] for r in await conn.fetch(
                "SELECT coalesce(pc.name, n.name, '-') AS owner, i.name, i.is_default FROM inventory i"
                " LEFT JOIN player_character pc ON pc.id = i.character_id LEFT JOIN npc n ON n.id = i.npc_id"
                " WHERE i.scenario_id = $1", launched))
            items = [list(r) for r in await conn.fetch(
                "SELECT name, version FROM game_item WHERE scenario_id = $1 ORDER BY name", launched)]
            scenes = [[json_pairs(r["body"]), r["version"]] for r in await conn.fetch(
                "SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id",
                uuid.UUID(t.session_id))]
            logs = [json_pairs(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_log_line WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int", uuid.UUID(t.session_id))]
            seen = sorted([str(r["user_id"]), r["entity_type"], str(r["entity_id"])] for r in await conn.fetch(
                "SELECT user_id, entity_type, entity_id FROM player_seen WHERE launched_scenario_id = $1", launched))
        finally:
            await conn.close()
        for body, _ in scenes:
            for pair in list(body):
                if pair[0] in ("datetime", "id"):
                    body.remove(pair)
        for body in logs:
            for pair in body:
                if pair[0] in ("id", "dt"):
                    pair[1] = "<" + pair[0] + ">" if pair[1] else pair[1]
        return by_names({"links": links, "boxes": boxes, "items": items, "scenes": scenes, "logs": logs,
                         "seen": sorted(by_names(seen, names))}, names)

    go, py = await rows(go_t), await rows(py_t)
    assert go == py, differ(go, py)
    text = json.dumps(go, ensure_ascii=False)
    assert "item_move" in text and ["Гоблин", "Снаряжение", "Лук", 1] not in go["links"], go
    assert ["Бран", "Снаряжение", "Меч", 1] in go["links"] and len(go["logs"]) >= 8 and go["seen"], go

    def loose(body: Any) -> Any:
        # Предметы в контейнере идут порядком строк inventory_item — он зависит от Postgres.
        if isinstance(body, dict):
            return {k: sorted((loose(x) for x in v), key=lambda x: json.dumps(x, sort_keys=True, ensure_ascii=False))
                    if k in ("items", "owned_items") and isinstance(v, list) else loose(v) for k, v in body.items()}
        if isinstance(body, list):
            return [loose(x) for x in body]
        return body

    async def views(seat, t) -> list:
        names = await table_names(t)
        return sorted(json.dumps(loose(by_names({k: v for k, v in body.items() if k not in ("datetime", "dt", "id")},
                                                names)), sort_keys=True, ensure_ascii=False)
                      for kind in ("game_item", "scene", "player_character", "npc", "log") for body in seat.all(kind))

    for who in ("m", "a"):
        for _ in range(300):
            seen_go, seen_py = await views(sides["go"][1][who], go_t), await views(sides["py"][1][who], py_t)
            if seen_go == seen_py:
                break
            await asyncio.sleep(0.1)
        assert seen_go == seen_py, differ(seen_go, seen_py)
    await py_m.close()
    await py_a.close()


async def test_session_time_socket_answers_like_python(server):
    """Время игры из сокета ведёт Go: документ стола и отметка времени — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    steps = [
        ("m", {"time": "2026-05-01T10:00"}),
        ("m", {"time": "2026-05-01T10:00:00.5Z"}),
        ("m", {"time": "2026-01-01T01:00:00.123+03:00"}),
        ("m", {"time": "2026-05-01 10:00:00-00:30"}),
        ("m", {"time": "2026-05-02"}),
        ("m", {"time": ""}),
        ("m", {"time": "вчера"}),
        ("m", {"time": "20260503T1015"}),
        ("m", {"time": "2026-02-30T10:00"}),
        ("m", {"time": None}),
        ("m", {}),
        ("a", {"time": "2026-06-01T00:00Z"}),
        ("m", {"time": "2026-05-04T08:30:15+00:00"}),
    ]
    for i, (who, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send("set_session_time", **raw))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def state(t) -> dict:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            doc = json.loads(await client.execute_command("JSON.GET", f"launched:{t.launched_id}") or "null")
        finally:
            await client.aclose()
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            marks = [r["game_time"] for r in await conn.fetch(
                "SELECT game_time FROM game_time_mark WHERE session_id = $1 ORDER BY real_at, ctid",
                uuid.UUID(t.session_id))]
        finally:
            await conn.close()
        lists = {k: doc.get(k) for k in ("scenes", "actions", "logs", "audio_queue", "map_overlays")}
        timeline = {k: v for k, v in doc["timeline"].items() if k != "scenario_started_at"}  # свой у каждого стола
        return {"timeline": timeline, "keys": sorted(doc), "lists": lists, "marks": marks}

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    assert go["timeline"]["current_time"] == "2026-05-04T08:30:15Z" and len(go["marks"]) >= 6, go
    await py_m.close()
    await py_a.close()


async def test_read_notifications_socket_answers_like_python(server):
    """Прочитанные уведомления отмечает Go: readed_by в документе стола — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    stray = str(uuid.uuid4())

    async def doc_notifications(t) -> list:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            return json.loads(await client.execute_command("JSON.GET", f"launched:{t.launched_id}", ".notifications")
                              or "[]")
        finally:
            await client.aclose()

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if isinstance(raw, list):
            return [await resolve(t, v) for v in raw]
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            if kind == "note":
                return await conn.fetchval("SELECT id::text FROM note WHERE scenario_id = $1 AND name = $2",
                                           uuid.UUID(t.launched_id), name) or stray
            if kind == "hero":
                return await conn.fetchval("SELECT pc.id::text FROM player_character pc JOIN character_scenario cs"
                                           " ON cs.character_id = pc.id WHERE cs.scenario_id = $1 AND pc.name = $2",
                                           uuid.UUID(t.launched_id), name) or stray
        finally:
            await conn.close()
        if kind == "notif":
            ids = list(dict.fromkeys(n["id"] for n in await doc_notifications(t)))
            return ids[int(name)] if int(name) < len(ids) else stray
        return raw

    steps = [
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": ["hero:Бран", "hero:Искра"]}),
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": ["hero:Бран"]}),
        ("a", "read_notifications", {"notifications_ids": ["notif:0"]}),
        ("a", "read_notifications", {"notifications_ids": ["notif:0"]}),
        ("a", "read_notifications", {"notifications_ids": [stray]}),
        ("m", "read_notifications", {"notifications_ids": ["notif:0"]}),
        ("a", "read_notifications", {"notifications_ids": []}),
        ("a", "read_notifications", {"notifications_ids": None}),
        ("a", "read_notifications", {}),
        ("a", "read_notifications", {"notifications_ids": "x"}),
        ("a", "read_notifications", {"notifications_ids": ["x"]}),
        ("b", "read_notifications", {"notifications_ids": ["notif:1", "notif:0"]}),
        ("a", "read_notifications", {"notifications_ids": ["notif:1", "notif:0", "notif:1"]}),
        ("b", "read_notifications", {"notifications_ids": ["notif:1"]}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def state(t) -> list:
        names = await table_names(t)
        listed = await doc_notifications(t)
        ids = list(dict.fromkeys(n["id"] for n in listed))
        names.update({nid: f"notif:{k}" for k, nid in enumerate(ids)})
        out = []
        for n in listed:
            # Порядок ключей — тоже ответ: тело пишут обратно целиком.
            pairs = [[k, v] for k, v in n.items() if k not in ("dt", "note")]
            out.append(by_names(pairs, names))
        return out

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    readers = [v for n in go for k, v in n if k == "readed_by"]
    assert ["первый"] in readers and ["вторая"] in readers, go
    for seat in (py_m, py_a, py_b):
        await seat.close()


async def test_settings_socket_answer_like_python(server):
    """Настройки стола ведёт Go: документ, теги игры в game_session и рассылка — как у Python."""
    import redis.asyncio as aioredis

    async def with_tags(t):
        for key, label in (("evening", "Вечер"), ("night", "Ночь")):
            await t.gm.post(f"/scenarios/{t.prep.id}/tags", {"key": key, "label": label})
        return t

    go_t = await with_tags(await world.Table(server).gather())
    await go_t.start(tags=["evening"])
    py_t = await with_tags(await world.Table(server).gather())
    await py_t.start(tags=["evening"])
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    full = {"show_action_to_everyone": True, "merge_scenes_for_players": True, "audio_mode": "observer",
            "hide_audio_name": False, "allow_character_swap": True, "edit_scenario": True,
            "master_filter_tags": ["b", "a", "b"], "session_tags": ["night", "чужой", "night", "evening"]}
    steps = [
        ("m", "set_settings", {"settings": full}),
        ("m", "set_settings", {"settings": {"audio_mode": "local", "extra": 1}}),
        ("m", "set_settings", {"settings": {"session_tags": []}}),
        ("m", "set_settings", {"settings": {"session_tags": ["evening"], "show_action_to_everyone": True}}),
        ("m", "set_settings", {"settings": {"hide_audio_name": "yes"}}),
        ("m", "set_settings", {"settings": {"audio_mode": "loud"}}),
        ("m", "set_settings", {"settings": None}),
        ("m", "set_settings", {}),
        ("m", "set_settings", {"settings": {"session_tags": None}}),
        ("m", "set_settings", {"settings": {"master_filter_tags": [1]}}),
        ("a", "set_settings", {"settings": {"edit_scenario": True}}),
        ("m", "set_settings", {"settings": {"session_tags": ["night"], "merge_scenes_for_players": 1}}),
        ("m", "set_default_settings", {}),
        ("a", "set_default_settings", {}),
    ]
    async def state(t) -> dict:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            settings = json.loads(await client.execute_command("JSON.GET", f"launched:{t.launched_id}", ".settings"))
        finally:
            await client.aclose()
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            tags = await conn.fetchval("SELECT default_tags::text FROM game_session WHERE id = $1", uuid.UUID(t.session_id))
        finally:
            await conn.close()
        return {"settings": list(settings.items()), "default_tags": json.loads(tags) if tags else tags}

    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **raw))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"
        # После каждого шага: иначе следующий шаг, который ведёт Python, затёр бы разницу.
        go, py = await state(go_t), await state(py_t)
        assert go == py, f"{i} {kind} {raw}\n" + differ(go, py)

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    assert dict(go["settings"])["session_tags"] == ["night"], go
    for who in ("m", "a"):
        for _ in range(100):
            seen = [sides[s][1][who].init.get("settings") for s in ("go", "py")]
            if seen[0] == seen[1] == dict(go["settings"]):
                break
            await asyncio.sleep(0.1)
        assert seen[0] == seen[1] == dict(go["settings"]), (who, seen)
    await py_m.close()
    await py_a.close()


async def test_player_actions_socket_answer_like_python(server):
    """Цвет игрока и снятие персонажа ведёт Go: документ, строки player, сцены и журнал — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())

    async def players(t) -> list:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            return json.loads(await client.execute_command("JSON.GET", f"launched:{t.launched_id}", ".players"),
                              object_pairs_hook=lambda pairs: [list(p) for p in pairs])
        finally:
            await client.aclose()

    async def names_of(t) -> dict:
        names = await table_names(t)
        for p in await players(t):
            body = dict((k, v) for k, v in p)
            user = dict((k, v) for k, v in body["user"]) if body.get("user") else {}
            names[str(body["id"])] = "player:" + names.get(str(user.get("id")), "?")
        return names

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind == "player":
            return next((k for k, v in (await names_of(t)).items() if v == raw), stray)
        if kind == "place":
            return t.place(name)
        if kind == "hero":
            return next((k for k, v in (await table_names(t)).items() if v == raw), stray)
        if kind == "scene":
            return next((k for k, v in (await canvas_names(t)).items() if v == raw), None) or stray
        return raw

    async def state(t) -> dict:
        names = await names_of(t)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = sorted([names.get(str(r["id"]), "?"), r["color"], names.get(str(r["character_id"]), r["character_id"]),
                           r["snapshot"], r["character_source_type"]] for r in await conn.fetch(
                "SELECT id, color, character_id, character_snapshot IS NOT NULL AS snapshot, character_source_type"
                " FROM player WHERE game_session_id = $1", uuid.UUID(t.session_id)))
            scenes = [[json_pairs(r["body"]), r["version"]] for r in await conn.fetch(
                "SELECT body::text AS body, version FROM session_scene WHERE session_id = $1"
                " ORDER BY (body->>'_position')::int, id", uuid.UUID(t.session_id))]
            journal = sorted(names.get(str(r["object_id"]), "?") for r in await conn.fetch(
                "SELECT object_id FROM object_change WHERE session_id = $1 AND object_type = 'player_character'"
                " AND version = 0 AND op = 'updated'", uuid.UUID(t.session_id)))
        finally:
            await conn.close()
        for body, _ in scenes:
            for pair in list(body):
                if pair[0] in ("datetime", "id"):
                    body.remove(pair)
        def strip(body: Any) -> Any:
            # Люди, время входа и снимка — свои у каждого стола.
            if isinstance(body, list) and all(isinstance(x, list) and len(x) == 2 and isinstance(x[0], str) for x in body):
                return [[k, strip(v)] for k, v in body
                        if k not in ("captured_at", "joined_at", "name", "email", "full_name", "tg", "telegram_id")]
            if isinstance(body, list):
                return [strip(x) for x in body]
            return body

        docs = [strip(p) for p in await players(t)]
        return by_names({"rows": rows, "players": docs, "scenes": scenes, "journal": journal}, names)

    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "move_character_to_scene", {"scene_id": "scene:Сцена 1", "character_id": "hero:Бран"}),
        ("m", "master_set_player_color", {"player_id": "player:первый", "color": "#123456"}),
        ("m", "master_set_player_color", {"player_id": stray, "color": "#000000"}),
        ("m", "master_set_player_color", {"player_id": "player:первый", "color": 5}),
        ("m", "master_set_player_color", {"player_id": "player:первый"}),
        ("a", "master_set_player_color", {"player_id": "player:первый", "color": "#ffffff"}),
        ("m", "master_deselect_character", {"player_id": "player:первый"}),
        ("m", "master_deselect_character", {"player_id": "player:первый"}),
        ("m", "master_deselect_character", {"player_id": stray}),
        ("m", "master_set_player_color", {"player_id": "player:вторая", "color": "тёмно-синий"}),
        ("m", "master_assign_character", {"player_id": "player:первый", "character_id": "hero:Бран"}),
        ("m", "master_set_player_color", {"player_id": "player:первый", "color": "#0000ff"}),
        ("m", "master_set_player_color", {"player_id": "player:первый", "color": "#00ff00"}),
        ("m", "master_deselect_character", {"player_id": "player:вторая"}),
        ("m", "master_set_player_color", {"player_id": "player:вторая", "color": "#333333"}),
        ("m", "master_set_player_color", {"player_id": "player:первый", "color": "#444444"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"
        go, py = await state(go_t), await state(py_t)
        assert go == py, f"{i} {kind} {raw}\n" + differ(go, py)
    assert "#444444" in json.dumps(go, ensure_ascii=False) and go["journal"], go
    await py_m.close()
    await py_a.close()


async def test_observer_actions_socket_answer_like_python(server):
    """Наблюдателей ведёт Go: список в документе стола — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}

    async def observers(t) -> list:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            raw = await client.execute_command("JSON.GET", f"launched:{t.launched_id}", ".observers")
        finally:
            await client.aclose()
        return json.loads(raw, object_pairs_hook=lambda pairs: [list(p) for p in pairs]) if raw else raw

    async def code(t, n: int, mangle: bool) -> str:
        found = [dict(o)["code"] for o in await observers(t) or []]
        if n >= len(found):
            return "NOPE42"
        c = found[n]
        # Тот же код, как его набрал бы человек: строчными, с дефисом и пробелами.
        return f"  {c[:3].lower()}-{c[3:]} " if mangle else c

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if isinstance(raw, str) and raw.startswith(("obs:", "typed:")):
            kind, n = raw.split(":")
            return await code(t, int(n), kind == "typed")
        if isinstance(raw, str) and raw.startswith("place:"):
            return t.place(raw.split(":", 1)[1])
        if isinstance(raw, str) and raw.startswith("scene:"):
            return next((k for k, v in (await canvas_names(t)).items() if v == raw), None)
        return raw

    async def state(t) -> Any:
        names = await table_names(t)
        listed = await observers(t)
        if not listed:
            return listed
        out = by_names(listed, names)
        for i, o in enumerate(out):
            for pair in o:
                if pair[0] == "code":
                    # Код случайный, но вид тот же: шесть знаков из алфавита без 0/O и 1/I/L.
                    assert re.fullmatch(r"[23456789ABCDEFGHJKMNPQRSTUVWXYZ]{6}", pair[1]), pair
                    pair[1] = f"code:{i}"
        return out

    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "create_observer", {}),
        ("m", "create_observer", {}),
        ("m", "create_observer", {}),
        ("m", "update_observer", {"observer": {"code": "obs:0", "scene_id": "scene:Сцена 1"}}),
        ("m", "update_observer", {"observer": {"code": "obs:0", "scene_id": "scene:Сцена 1"}}),
        ("m", "update_observer", {"observer": {"code": "typed:1", "location_id": "place:Лес"}}),
        ("m", "update_observer", {"observer": {"code": "typed:0"}}),
        ("m", "update_observer", {"observer": {"code": "NOPE42", "scene_id": None}}),
        ("m", "update_observer", {"observer": {"code": 5}}),
        ("m", "update_observer", {"observer": {"code": "obs:2", "scene_id": "x"}}),
        ("m", "update_observer", {"observer": None}),
        ("m", "update_observer", {}),
        ("m", "delete_observer", {"code": "typed:1"}),
        ("m", "delete_observer", {"code": "typed:5"}),
        ("m", "delete_observer", {"code": None}),
        ("a", "create_observer", {}),
        ("a", "delete_observer", {"code": "obs:0"}),
        ("m", "delete_observer", {"code": "obs:0"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"
        go, py = await state(go_t), await state(py_t)
        assert go == py, f"{i} {kind} {raw}\n" + differ(go, py)
    assert go and len(go) == 1 and "location:Лес" not in json.dumps(go, ensure_ascii=False), go
    await py_m.close()
    await py_a.close()


NOTE_TIMES = {"sent_at", "dt", "created_at", "edited_at", "deleted_at", "revoked_at"}


def note_pairs(value: Any, key: str = "") -> Any:
    """Тело с ключами по порядку и без самих времён: остаётся только, проставлено ли время."""
    if isinstance(value, dict):
        if key == "read_at_by":
            return list(value)  # порядок сверяет named_pairs: id у столов свои, сортировать по ним нельзя
        return [[k, note_pairs(v, k)] for k, v in value.items()]
    if isinstance(value, list):
        return [note_pairs(v) for v in value]
    if key in NOTE_TIMES:
        return value is not None
    if key in ("author_name", "sender_name") and isinstance(value, str):
        return value.rsplit(" ", 1)[0]  # у каждого стола свои люди: имя с хвостом из id
    return value


def named_pairs(value: Any) -> Any:
    """После замены id на имена: кто прочитал (read_at_by) — по именам, без порядка прочтения."""
    if isinstance(value, list):
        if len(value) == 2 and value[0] == "read_at_by" and isinstance(value[1], list):
            return ["read_at_by", sorted(value[1])]
        return [named_pairs(v) for v in value]
    return value


async def test_note_actions_socket_answer_like_python(server):
    """Ответы, отзыв и прочтение рассылки, статус заметки ведёт Go: документ стола и теги — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    stray = str(uuid.uuid4())

    async def doc(t) -> dict:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            raw = await client.execute_command("JSON.GET", f"launched:{t.launched_id}",
                                               ".dispatches", ".message_replies", ".notifications")
        finally:
            await client.aclose()
        got = {k.lstrip("."): v for k, v in json.loads(raw).items()}
        return {k: got[k] for k in ("dispatches", "message_replies", "notifications")}

    async def note_names(t) -> dict[str, str]:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return {str(r["id"]): f"note:{r['name']}" for r in await conn.fetch(
                "SELECT id, name FROM note WHERE scenario_id = $1", uuid.UUID(t.launched_id))}
        finally:
            await conn.close()

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if isinstance(raw, list):
            return [await resolve(t, v) for v in raw]
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind == "note":
            return next((k for k, v in (await note_names(t)).items() if v == raw), stray)
        if kind == "hero":
            return next((k for k, v in (await table_names(t)).items() if v == raw), stray)
        if kind in ("dispatch", "reply"):
            listed = (await doc(t))["dispatches" if kind == "dispatch" else "message_replies"]
            return listed[int(name)]["id"] if int(name) < len(listed) else stray
        return raw

    steps = [
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": ["hero:Бран", "hero:Искра"]}),
        ("m", "note_create", {"note": {"name": "Тайна", "text": "Ключ под камнем", "tags": ["task"]}}),
        ("m", "note_shown", {"note_id": "note:Тайна", "characters_ids": ["hero:Бран"]}),
        ("a", "note_create", {"note": {"name": "Догадка", "text": "Это мельник", "tags": ["улика"]}}),
        ("a", "add_message_reply", {"note_id": "note:Слух", "text": "  Видел следы  "}),
        ("a", "add_message_reply", {"note_id": "note:Слух", "text": "   "}),
        ("a", "add_message_reply", {"note_id": "note:Слух", "text": 5}),
        ("a", "add_message_reply", {"note_id": "note:Слух"}),
        ("b", "add_message_reply", {"note_id": "note:Тайна", "text": "Можно мне?"}),
        ("b", "add_message_reply", {"note_id": "note:Догадка", "text": "Чужая"}),
        ("a", "add_message_reply", {"note_id": "note:Догадка", "text": "Своя"}),
        ("b", "mark_dispatch_opened", {"dispatch_id": "dispatch:0"}),
        ("b", "mark_dispatch_opened", {"dispatch_id": "dispatch:0"}),
        ("b", "mark_dispatch_opened", {"dispatch_id": "dispatch:1"}),
        ("a", "mark_dispatch_opened", {"dispatch_id": "dispatch:1"}),
        ("m", "mark_dispatch_opened", {"dispatch_id": "dispatch:1"}),
        ("a", "mark_dispatch_opened", {"dispatch_id": stray}),
        ("m", "add_message_reply", {"note_id": "note:Слух", "text": "Ответ мастера"}),
        ("m", "add_message_reply", {"note_id": stray, "text": "В пустоту"}),
        ("a", "edit_message_reply", {"reply_id": "reply:0", "text": " Исправил "}),
        ("a", "edit_message_reply", {"reply_id": "reply:0", "text": ""}),
        ("b", "edit_message_reply", {"reply_id": "reply:0", "text": "Чужой"}),
        ("a", "edit_message_reply", {"reply_id": stray, "text": "Нет такого"}),
        ("m", "delete_message_reply", {"reply_id": "reply:0"}),
        ("a", "delete_message_reply", {"reply_id": "reply:0"}),
        ("a", "edit_message_reply", {"reply_id": "reply:0", "text": "После удаления"}),
        ("a", "change_note_status", {"note_id": "note:Слух", "status": "pending"}),
        ("a", "change_note_status", {"note_id": "note:Слух", "status": "completed"}),
        ("b", "change_note_status", {"note_id": "note:Тайна", "status": "pending"}),
        ("a", "change_note_status", {"note_id": "note:Догадка", "status": "pending"}),
        ("b", "change_note_status", {"note_id": "note:Догадка"}),
        ("m", "change_note_status", {"note_id": "note:Тайна", "status": "completed"}),
        ("m", "change_note_status", {"note_id": "note:Тайна", "status": "pending"}),
        ("m", "change_note_status", {"note_id": "note:Слух", "status": None}),
        ("m", "change_note_status", {"note_id": "note:Слух", "status": "done"}),
        ("m", "change_note_status", {"note_id": stray, "status": "pending"}),
        ("a", "revoke_dispatch", {"dispatch_id": "dispatch:1"}),
        ("m", "revoke_dispatch", {"dispatch_id": "dispatch:1"}),
        ("m", "revoke_dispatch", {"dispatch_id": "dispatch:1"}),
        ("a", "add_message_reply", {"note_id": "note:Тайна", "text": "После отзыва"}),
        ("a", "mark_dispatch_opened", {"dispatch_id": "dispatch:1"}),
        ("m", "add_message_reply", {"note_id": "note:Тайна", "text": "Мастер после отзыва"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def state(t) -> Any:
        names = {**await table_names(t), **await note_names(t)}
        body = await doc(t)
        ids = [d["id"] for d in body["dispatches"]] + [r["id"] for r in body["message_replies"]]
        names.update({x: f"obj:{k}" for k, x in enumerate(ids)})
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            tags = {f"note:{r['name']}": json.loads(r["tags"]) if r["tags"] else r["tags"] for r in await conn.fetch(
                "SELECT name, tags::text AS tags FROM note WHERE scenario_id = $1", uuid.UUID(t.launched_id))}
        finally:
            await conn.close()
        return {"doc": named_pairs(by_names(note_pairs(body), names)), "tags": tags}

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    replies = dict(go["doc"])["message_replies"]
    assert len(replies) == 5 and [dict(r)["text"] for r in replies][0] == "После удаления", replies
    assert "pending" in go["tags"]["note:Тайна"] and "completed" not in go["tags"]["note:Тайна"], go["tags"]
    for seat in (py_m, py_a, py_b):
        await seat.close()


async def test_note_publish_socket_answer_like_python(server):
    """Показать, завести и править заметку, послание игрока ведёт Go: документ стола и строки заметок — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    stray = str(uuid.uuid4())
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        # Тег игры из лобби: его получает всё, что заведено за столом.
        for t in (go_t, py_t):
            await conn.execute("UPDATE game_session SET default_tags = $2 WHERE id = $1",
                               uuid.UUID(t.session_id), json.dumps(["вечер"]))
    finally:
        await conn.close()

    async def doc(t) -> dict:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            raw = await client.execute_command("JSON.GET", f"launched:{t.launched_id}",
                                               ".dispatches", ".message_replies", ".notifications")
        finally:
            await client.aclose()
        got = {k.lstrip("."): v for k, v in json.loads(raw).items()}
        return {k: got[k] for k in ("dispatches", "message_replies", "notifications")}

    async def note_names(t) -> dict[str, str]:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return {str(r["id"]): f"note:{r['name']}" for r in await conn.fetch(
                "SELECT id, name FROM note WHERE scenario_id = $1", uuid.UUID(t.launched_id))}
        finally:
            await conn.close()

    async def resolve(t, raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(t, v) for k, v in raw.items()}
        if isinstance(raw, list):
            return [await resolve(t, v) for v in raw]
        if not isinstance(raw, str) or ":" not in raw or raw.startswith("http"):
            return raw
        kind, name = raw.split(":", 1)
        if kind == "note":
            return next((k for k, v in (await note_names(t)).items() if v == raw), stray)
        if kind == "hero":
            return next((k for k, v in (await table_names(t)).items() if v == raw), stray)
        if kind == "dispatch":
            listed = (await doc(t))["dispatches"]
            return listed[int(name)]["id"] if int(name) < len(listed) else stray
        return raw

    steps = [
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": ["hero:Бран", "hero:Искра"]}),
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": []}),
        ("m", "note_shown", {"note_id": "note:Слух"}),
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": None}),
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": ["hero:Бран", "hero:Бран", stray]}),
        ("m", "note_shown", {"note_id": stray, "characters_ids": ["hero:Бран"]}),
        ("m", "note_create", {"note": {"name": "Тайна", "text": "Ключ под камнем", "tags": ["task"],
                                       "icon_url": "http://example.com", "sort_order": 3, "is_checked": True}}),
        ("m", "note_create", {"note": {"name": "Пустая"}}),
        ("m", "note_create", {"note": {"name": 5}}),
        ("m", "note_create", {"note": {"text": "без имени"}}),
        ("m", "note_create", {}),
        ("m", "note_shown", {"note_id": "note:Тайна", "characters_ids": ["hero:Бран"]}),
        ("a", "note_create", {"note": {"name": "Догадка", "text": "Это мельник", "tags": ["улика", " ", "улика"]}}),
        ("a", "note_create", {"note": {"name": "Своя", "tags": ["улика"]}}),
        ("a", "note_create", {"note": {"name": "Без тега", "tags": []}}),
        ("a", "note_create", {"note": {"name": "Пробел", "tags": ["  "]}}),
        ("a", "note_shown", {"note_id": "note:Догадка"}),
        ("a", "note_shown", {"note_id": "note:Догадка", "characters_ids": ["hero:Искра"], "include_master": False}),
        ("a", "note_shown", {"note_id": "note:Догадка", "characters_ids": [], "include_master": False}),
        ("a", "note_shown", {"note_id": "note:Догадка", "include_master": "yes"}),
        ("a", "note_shown", {"note_id": "note:Догадка", "include_master": None}),
        ("a", "note_shown", {"note_id": "note:Слух"}),
        ("a", "dispatch_note", {"note": {"name": "Весть", "text": "Иду к мельнице", "tags": ["срочно"],
                                         "allowed_character_shown_json": ["hero:Искра"]}, "include_master": False}),
        ("a", "dispatch_note", {"note": {"name": "Мастеру", "tags": ["вопрос"]}}),
        ("a", "dispatch_note", {"note": {"name": "Пусто", "tags": []}}),
        ("m", "dispatch_note", {"note": {"name": "Мастер", "tags": ["x"]}}),
        ("b", "mark_dispatch_opened", {"dispatch_id": "dispatch:0"}),
        ("m", "edit_note", {"note_id": "note:Слух", "note": {"name": "Слух", "text": "В лесу волки", "tags": ["лес"]}}),
        ("m", "edit_note", {"note_id": "note:Слух", "note": {"name": "Слух", "text": "В лесу волки", "tags": ["лес"]}}),
        ("a", "edit_note", {"note_id": "note:Слух", "note": {"name": "Не моё"}}),
        ("a", "edit_note", {"note_id": "note:Догадка", "note": {"name": "Догадка", "text": "Это мельник и его сын",
                                                               "tags": ["улика"]}}),
        ("a", "edit_dispatch", {"dispatch_id": "dispatch:6", "note": {"name": "Весть", "text": "Иду к реке",
                                                                     "tags": ["срочно"]}}),
        ("m", "edit_dispatch", {"dispatch_id": stray, "note": {"name": "Нет"}}),
        ("m", "edit_dispatch", {"dispatch_id": "dispatch:2", "note": {"name": "Тайна", "tags": ["task", "ключ"]}}),
        ("m", "revoke_dispatch", {"dispatch_id": "dispatch:2"}),
        ("m", "edit_note", {"note_id": "note:Тайна", "note": {"name": "Тайна", "text": "После отзыва"}}),
        ("m", "edit_dispatch", {"dispatch_id": "dispatch:2", "note": {"name": "Тайна"}}),
        ("m", "edit_note", {"note_id": "note:Пустая", "note": {"name": "Пустая", "parent_note_id": "note:Тайна"}}),
        ("m", "edit_note", {"note_id": stray, "note": {"name": "Нет"}}),
        ("a", "add_message_reply", {"note_id": "note:Весть", "text": "Жду"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def state(t) -> Any:
        names = {**await table_names(t), **await note_names(t)}
        body = await doc(t)
        ids = [d["id"] for d in body["dispatches"]] + [r["id"] for r in body["message_replies"]]
        names.update({x: f"obj:{k}" for k, x in enumerate(ids)})
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = [list(r) for r in await conn.fetch(
                "SELECT name, text, allowed_character_shown_json::text, icon_url, img_url, tags::text,"
                " owner_user_id::text, owner_role, parent_note_id::text, sort_order, source_entity_id::text"
                " FROM note WHERE scenario_id = $1 ORDER BY name", uuid.UUID(t.launched_id))]
        finally:
            await conn.close()
        for row in rows:
            # JSON сравнивается по смыслу: SQL NULL и JSON null Python читает одинаково.
            row[2], row[5] = [json.loads(v) if v else None for v in (row[2], row[5])]
        return {"doc": named_pairs(by_names(note_pairs(body), names)), "notes": by_names(rows, names)}

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    dispatches = dict(go["doc"])["dispatches"]
    assert len(dispatches) >= 5, dispatches
    assert ["улика", "kind:dispatch", "вечер"] in [n[5] for n in go["notes"]], go["notes"]
    for seat in (py_m, py_a, py_b):
        await seat.close()


async def test_presentation_socket_answer_like_python(server):
    """Показ сущности ведёт Go: показ в документе стола, «видел» с характеристиками и журнал — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())

    async def scene_id(t, name: str) -> str | None:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return await conn.fetchval("SELECT id::text FROM session_scene WHERE session_id = $1 AND body->>'name' = $2",
                                       uuid.UUID(t.session_id), name)
        finally:
            await conn.close()

    async def resolve(t, raw: dict) -> dict:
        out = {}
        for k, v in raw.items():
            if isinstance(v, str) and ":" in v and v.split(":", 1)[0] in ("place", "npc", "item", "hero", "scene"):
                kind, name = v.split(":", 1)
                v = (await scene_id(t, name)) if kind == "scene" else \
                    {"place": t.place, "npc": t.npc, "item": t.item, "hero": t.hero}[kind](name)
                v = v or stray
            out[k] = v
        return out

    # Копия НПС и персонажа со ссылкой на заготовку: «видел» пишется по канонический id.
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            await conn.execute("UPDATE npc SET copied_from = $2 WHERE id = $1",
                               uuid.UUID(t.npc("Гоблин")), uuid.UUID(t.npc("Староста")))
            await conn.execute("UPDATE player_character SET copied_from = $2 WHERE id = $1",
                               uuid.UUID(t.hero("Бран")), uuid.UUID(t.hero("Искра")))
    finally:
        await conn.close()
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    try:
        for t in (go_t, py_t):
            await client.publish("core:session_changed",
                                 json.dumps({"session_id": t.session_id, "fields": ["npcs", "characters"]}))
    finally:
        await client.aclose()
    await asyncio.sleep(0.5)

    async def presented(t) -> Any:
        names = await table_names(t)
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            raw = await client.execute_command("JSON.GET", f"launched:{t.launched_id}", ".presented_entity")
        finally:
            await client.aclose()
        got = json.loads(raw, object_pairs_hook=lambda pairs: [list(p) for p in pairs])
        for pair in got or []:
            if pair[0] == "presentation_id":
                pair[1] = bool(pair[1])
        return by_names(got, names)

    s1 = "scene:Сцена 1"
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "move_to_scene", {"scene_id": s1, "npc_id": "npc:Гоблин"}),
        ("m", "move_to_scene", {"scene_id": s1, "item_id": "item:Факел", "npc_id": "npc:Волк"}),
        ("m", "make_element_public", {"scene_id": s1, "npc_id": "npc:Гоблин", "public": True}),
        ("m", "make_element_public", {"scene_id": s1, "item_id": "item:Факел", "public": True}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": "hero:Бран"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин", "data_access": "full"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Волк"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "game_item", "entity_id": "item:Факел"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "player_character", "entity_id": "hero:Бран",
                                 "data_access": "full"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "player_character", "entity_id": "hero:Искра"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "location", "entity_id": "place:Деревня"}),
        ("m", "present_entity", {"scene_id": stray, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "x", "entity_id": "npc:Гоблин"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин", "data_access": "half"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин", "data_access": None}),
        ("a", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("m", "grant_entity_data_access", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("m", "grant_entity_data_access", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("m", "grant_entity_data_access", {"scene_id": s1, "entity_type": "player_character", "entity_id": "hero:Бран"}),
        ("m", "grant_entity_data_access", {"scene_id": s1, "entity_type": "game_item", "entity_id": "item:Факел"}),
        ("m", "revoke_entity_data_access", {"scene_id": s1, "entity_type": "game_item", "entity_id": "item:Факел"}),
        ("m", "revoke_entity_data_access", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Волк"}),
        ("m", "grant_entity_data_access", {"scene_id": s1, "entity_type": "location", "entity_id": "place:Деревня"}),
        ("m", "grant_entity_data_access", {"scene_id": stray, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("a", "grant_entity_data_access", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("m", "dismiss_presented_entity", {}),
        ("m", "dismiss_presented_entity", {}),
        ("a", "dismiss_presented_entity", {}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"
        if kind in ("present_entity", "dismiss_presented_entity") and answers[0]["ok"]:
            go, py = await presented(go_t), await presented(py_t)
            assert go == py, f"{i} {kind}: " + differ(go, py)

    async def state(t) -> Any:
        names = await table_names(t)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            seen = sorted(list(r) for r in await conn.fetch(
                "SELECT user_id::text, entity_type, entity_id::text, data_access FROM player_seen"
                " WHERE launched_scenario_id = $1", uuid.UUID(t.launched_id)))
            journal = sorted(list(r) for r in await conn.fetch(
                "SELECT object_type, object_id::text, op, count(*) FROM object_change"
                " WHERE session_id = $1 AND version = 0 GROUP BY 1, 2, 3", uuid.UUID(t.session_id)))
        finally:
            await conn.close()
        out = by_names({"presented": await presented(t), "seen": seen, "journal": journal}, names)
        out["seen"].sort()
        out["journal"].sort()
        return out

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    assert go["presented"] and dict(go["presented"])["entity_type"] == "npc", go["presented"]
    full = sorted(r[:3] for r in go["seen"] if r[3] == "full")
    assert ["первый", "npc", "prep-npc:Гоблин"] in full and ["первый", "player_character", "hero:Бран"] in full, go["seen"]
    for seat in (py_m, py_a):
        await seat.close()


async def test_factory_socket_answer_like_python(server):
    """Объект из фабрики заводит Go: копия шаблона из включённого набора, теги игры и фронта, место в сцене."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())

    # Шаблоны общие для обоих столов: включённый набор, выключенный и шаблон с вещью в сумке.
    on, off = uuid.uuid4(), uuid.uuid4()
    tpl = {k: uuid.uuid4() for k in ("Огр", "Канат", "Наёмник", "Тролль", "Скрытый", "Верёвка", "Рыцарь", "Щит")}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute("INSERT INTO entity_pack (id, rule_id_str, name) VALUES ($1, 'dungeon_world', 'Звери'), "
                           "($2, 'dungeon_world', 'Спрятанные')", on, off)
        await conn.execute("""INSERT INTO npc (id, name, description_for_master, description_for_players, icon_url, data, tags)
            VALUES ($1, 'Огр', 'боится огня', 'большой', 'http://img.example',
                    '{"hp": 12, "hp_current": 20, "instinct": "ломать"}', '["злой", "культ"]'),
                   ($2, 'Тролль', NULL, NULL, NULL, '{}', '[]'), ($3, 'Скрытый', NULL, NULL, NULL, NULL, NULL)""",
                           tpl["Огр"], tpl["Тролль"], tpl["Скрытый"])
        await conn.execute("""INSERT INTO game_item (id, name, description_for_players, quest_html_mark, data, tags) VALUES
            ($1, 'Канат', 'длинный', '<b>!</b>', '{"вес": 2}', '["template", "культ"]'), ($2, 'Верёвка', NULL, NULL, '{}', '[]')""",
                           tpl["Канат"], tpl["Верёвка"])
        await conn.execute("""INSERT INTO player_character (id, name, short_desc, story, data, tags, bound_user_id)
            VALUES ($1, 'Наёмник', 'за деньги', 'долгая', '{"rule_id_str": "x", "hp": 3}', NULL, $2)""",
                           tpl["Наёмник"], go_t.gm.id)
        await conn.execute("""INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id) VALUES
            ($1, $6, 'npc', $8), ($2, $6, 'game_item', $9), ($3, $6, 'player_character', $10), ($4, $6, 'npc', $11),
            ($5, $7, 'npc', $12)""", *[uuid.uuid4() for _ in range(5)], on, off,
                           tpl["Огр"], tpl["Канат"], tpl["Наёмник"], tpl["Тролль"], tpl["Скрытый"])
        await conn.execute("""INSERT INTO item_ownership (id, item_id, npc_id, character_id, qty, equipped)
            VALUES ($1, $2, $3, NULL, 3, true)""", uuid.uuid4(), tpl["Верёвка"], tpl["Тролль"])
        # Персонаж-шаблон с вещью: тоже копируется вместе с ней.
        await conn.execute("""INSERT INTO player_character (id, name, data, tags) VALUES ($1, 'Рыцарь', '{"hp": 5}', '[]')""",
                           tpl["Рыцарь"])
        await conn.execute("INSERT INTO game_item (id, name, data, tags) VALUES ($1, 'Щит', '{}', '[]')", tpl["Щит"])
        await conn.execute("INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id) VALUES ($1, $2, 'player_character', $3)",
                           uuid.uuid4(), on, tpl["Рыцарь"])
        await conn.execute("""INSERT INTO item_ownership (id, item_id, npc_id, character_id, qty, equipped)
            VALUES ($1, $2, NULL, $3, 1, false)""", uuid.uuid4(), tpl["Щит"], tpl["Рыцарь"])
        for t in (go_t, py_t):
            s = uuid.UUID(t.launched_id)
            await conn.execute("""INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num)
                VALUES ($1, $3, $4, true, 10), ($2, $3, $5, false, 11)""", uuid.uuid4(), uuid.uuid4(), s, on, off)
            tag, front = uuid.uuid4(), uuid.uuid4()
            await conn.execute("INSERT INTO scenario_tag (id, scenario_id, key, label, kind) VALUES ($1, $2, 'культ', 'Культ', 'front')",
                               tag, s)
            await conn.execute("""INSERT INTO front (id, scenario_id, name, description_for_master, color, tag_id)
                VALUES ($1, $2, 'Культ', 'тайна', '#112233', $3)""", front, s, tag)
            await conn.execute("UPDATE scenario_tag SET front_id = $1 WHERE id = $2", front, tag)
            await conn.execute("UPDATE game_session SET default_tags = $2 WHERE id = $1",
                               uuid.UUID(t.session_id), json.dumps(["вечер"]))
    finally:
        await conn.close()
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    try:
        for t in (go_t, py_t):
            await client.publish("core:session_changed", json.dumps({"session_id": t.session_id, "fields": ["npcs"]}))
    finally:
        await client.aclose()
    await asyncio.sleep(0.5)

    async def scene_id(t, name: str) -> str | None:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return await conn.fetchval("SELECT id::text FROM session_scene WHERE session_id = $1 AND body->>'name' = $2",
                                       uuid.UUID(t.session_id), name)
        finally:
            await conn.close()

    async def resolve(t, raw: dict) -> dict:
        out = {}
        for k, v in raw.items():
            if isinstance(v, str) and ":" in v and v.split(":", 1)[0] in ("place", "tpl", "scene"):
                kind, name = v.split(":", 1)
                v = (await scene_id(t, name)) if kind == "scene" else t.place(name) if kind == "place" else str(tpl[name])
                v = v or stray
            out[k] = v
        return out

    s1 = "scene:Сцена 1"
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "create_factory_object", {"kind": "npc", "object_id": "tpl:Огр"}),
        ("m", "create_factory_object", {"kind": "npc", "object_id": "tpl:Огр", "scene_id": s1}),
        ("m", "create_factory_object", {"kind": "item", "object_id": "tpl:Канат", "scene_id": s1}),
        ("m", "create_factory_object", {"kind": "item", "object_id": "tpl:Канат"}),
        ("m", "create_factory_object", {"kind": "character", "object_id": "tpl:Наёмник", "scene_id": s1}),
        ("m", "create_factory_object", {"kind": "character", "object_id": "tpl:Наёмник"}),
        ("m", "create_factory_object", {"kind": "npc", "object_id": "tpl:Огр", "scene_id": stray}),
        ("m", "create_factory_object", {"kind": "npc", "object_id": "tpl:Канат"}),
        ("m", "create_factory_object", {"kind": "item", "object_id": "tpl:Огр", "scene_id": s1}),
        ("m", "create_factory_object", {"kind": "x", "object_id": "tpl:Огр"}),
        ("m", "create_factory_object", {"kind": "npc", "object_id": "tpl:Скрытый"}),
        ("m", "create_factory_object", {"kind": "npc", "object_id": stray}),
        ("m", "create_factory_object", {"object_id": "tpl:Огр"}),
        ("m", "create_factory_object", {"kind": "npc", "object_id": "xyz"}),
        ("a", "create_factory_object", {"kind": "npc", "object_id": "tpl:Огр"}),
        ("m", "create_factory_object", {"kind": "item", "object_id": "tpl:Канат", "scene_id": s1}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def state(t) -> Any:
        names = await table_names(t)
        names.update({str(v): f"tpl:{k}" for k, v in tpl.items()})
        names[str(go_t.gm.id)] = "мастер стола"
        launched = uuid.UUID(t.launched_id)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            def rows(rs) -> list:
                out = []
                for r in rs:
                    r = dict(r)
                    for k in ("data", "tags"):
                        r[k] = json.loads(r[k]) if r[k] is not None else None
                    out.append(r)
                return out
            npcs = rows(await conn.fetch(
                "SELECT name, description_for_master, description_for_players, icon_url, img_url, source_entity_id::text,"
                " copied_from::text, data::text, tags::text FROM npc"
                " WHERE scenario_id = $1 AND copied_from = ANY($2::uuid[])", launched, list(tpl.values())))
            items = rows(await conn.fetch(
                "SELECT name, description_for_master, description_for_players, icon_url, img_url, quest_html_mark,"
                " source_entity_id::text, copied_from::text, data::text, tags::text FROM game_item"
                " WHERE scenario_id = $1 AND copied_from = ANY($2::uuid[])", launched, list(tpl.values())))
            heroes = rows(await conn.fetch(
                "SELECT pc.name, pc.short_desc, pc.story, pc.icon_url, pc.location_id::text, pc.bound_user_id::text,"
                " pc.copied_from::text, cs.origin, pc.data::text, pc.tags::text FROM player_character pc"
                " JOIN character_scenario cs ON cs.character_id = pc.id"
                " WHERE cs.scenario_id = $1 AND pc.copied_from = ANY($2::uuid[])", launched, list(tpl.values())))
            fronts = sorted(list(r) for r in await conn.fetch(
                "SELECT m.entity_type, m.entity_id::text FROM front_member m JOIN front f ON f.id = m.front_id"
                " WHERE f.scenario_id = $1", launched))
            scenes = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_scene WHERE session_id = $1", uuid.UUID(t.session_id))]
        finally:
            await conn.close()
        for body in scenes:
            body.pop("datetime", None)
        out = by_names({"npcs": npcs, "items": items, "heroes": heroes, "fronts": fronts, "scenes": scenes}, names)
        for k in ("npcs", "items", "heroes"):
            out[k].sort(key=lambda r: json.dumps(r, ensure_ascii=False, sort_keys=True))
        out["fronts"].sort()
        return out

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    assert len(go["npcs"]) == 3 and len(go["items"]) == 3 and len(go["heroes"]) == 2, go
    assert all(r["tags"] and "вечер" in r["tags"] for r in go["npcs"] + go["items"]), go
    assert all(r["data"]["hp_current"] == 12 for r in go["npcs"]), go["npcs"]
    assert ["npc", "npc:Огр"] in go["fronts"] and ["item", "game_item:Канат"] in go["fronts"], go["fronts"]
    scene = next(s for s in go["scenes"] if s.get("name") == "Сцена 1")
    assert scene["private"]["npc_ids"] == ["npc:Огр"] and scene["private"]["item_ids"] == ["game_item:Канат"] * 2, scene
    assert scene["character_ids"][-1:] == ["hero:Наёмник"], scene

    # Шаблон с вещью в сумке Python не копирует: вещи клона не проходят его модель, мастер получает
    # ошибку. Go копирует НПС вместе с вещью — нарочно иначе.
    for kind, name in (("npc", "Тролль"), ("character", "Рыцарь")):
        answers = {}
        for side in ("go", "py"):
            t, seats = sides[side]
            ack = await seats["m"].ack(await seats["m"].send("create_factory_object", kind=kind, object_id=str(tpl[name]),
                                                           scene_id=await scene_id(t, "Сцена 1")))
            answers[side] = ack["ok"]
        assert answers == {"go": True, "py": False}, (name, answers)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        troll = await conn.fetchrow("SELECT id, tags::text FROM npc WHERE scenario_id = $1 AND copied_from = $2",
                                    uuid.UUID(go_t.launched_id), tpl["Тролль"])
        held = await conn.fetch("""SELECT i.id, i.name, i.tags::text, i.copied_from, i.scenario_id, o.qty, o.equipped
            FROM item_ownership o JOIN game_item i ON i.id = o.item_id WHERE o.npc_id = $1""", troll["id"])
        template = await conn.fetchval("SELECT count(*) FROM item_ownership WHERE npc_id = $1", tpl["Тролль"])
        knight = await conn.fetchval("""SELECT pc.id FROM player_character pc JOIN character_scenario cs ON cs.character_id = pc.id
            WHERE cs.scenario_id = $1 AND pc.copied_from = $2""", uuid.UUID(go_t.launched_id), tpl["Рыцарь"])
        shield = await conn.fetch("""SELECT i.name, i.copied_from FROM item_ownership o JOIN game_item i ON i.id = o.item_id
            WHERE o.character_id = $1""", knight)
    finally:
        await conn.close()
    assert troll and "вечер" in json.loads(troll["tags"]), troll
    assert [(r["name"], r["copied_from"], r["scenario_id"], r["qty"], r["equipped"]) for r in held] == [
        ("Верёвка", tpl["Верёвка"], uuid.UUID(go_t.launched_id), 3, True)], held
    assert held[0]["id"] != tpl["Верёвка"] and "вечер" in json.loads(held[0]["tags"]) and template == 1, held
    assert [(r["name"], r["copied_from"]) for r in shield] == [("Щит", tpl["Щит"])], shield
    # Мастер видит копию с вещью: журнал довёз и НПС, и его сумку.
    await go_t.settle()
    copy = next(n for n in go_t.m.all("npc") if n["id"] == str(troll["id"]))
    assert [i["name"] for i in copy["owned_items"]] == ["Верёвка"], copy
    for seat in (py_m, py_a):
        await seat.close()


async def test_exposition_socket_answer_like_python(server):
    """Экспозицию применяет Go: НПС, свободные предметы, копии шаблонов, препятствия и музыка — как у Python."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather(extras=True)
    await go_t.start()
    py_t = await world.Table(server).gather(extras=True)
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    stray = str(uuid.uuid4())
    extra: dict[str, dict[str, str]] = {}

    # Ещё заготовки в запущенном сценарии: у подлокации, у сюжетной точки и пустая — у деревни.
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            s = uuid.UUID(t.launched_id)
            ids = {k: uuid.uuid4() for k in ("beat", "Эхо", "Гонец", "Тишина")}
            await conn.execute("INSERT INTO story_beat (id, scenario_id, name, order_num, tags) VALUES ($1, $2, 'Встреча', 0, '[]')",
                               ids["beat"], s)
            await conn.execute("""INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, location_id, story_beat_id)
                VALUES ($1, $4, 'Эхо', 1, '[]', $5, NULL), ($2, $4, 'Гонец', 0, '["вечер"]', NULL, $6),
                       ($3, $4, 'Тишина', 0, NULL, $7, NULL)""",
                               ids["Эхо"], ids["Гонец"], ids["Тишина"], s, uuid.UUID(t.place("Пещера")), ids["beat"],
                               uuid.UUID(t.place("Деревня")))
            await conn.execute("INSERT INTO scene_exposure_npc (scene_exposure_id, npc_id) VALUES ($1, $2), ($3, $4)",
                               ids["Эхо"], uuid.UUID(t.npc("Гоблин")), ids["Гонец"], uuid.UUID(t.npc("Волк")))
            sword = await conn.fetchval("SELECT id FROM game_item WHERE scenario_id = $1 AND name = 'Меч'", s)
            await conn.execute("INSERT INTO scene_exposure_item (scene_exposure_id, item_id) VALUES ($1, $2), ($3, $4)",
                               ids["Эхо"], sword, ids["Гонец"], uuid.UUID(t.item("Факел")))
            await conn.execute("""INSERT INTO scene_exposure_template_npc (id, scene_exposure_id, template_npc_id, qty)
                VALUES ($1, $2, $3, 1)""", uuid.uuid4(), ids["Эхо"], uuid.UUID(t.prep.templates["npc"]))
            await conn.execute("""INSERT INTO scene_exposure_template_item (id, scene_exposure_id, template_item_id, qty)
                VALUES ($1, $2, $3, 2)""", uuid.uuid4(), ids["Гонец"], uuid.UUID(t.prep.templates["item"]))
            # Шаблон НПС с вещью в сумке: Python его не копирует, Go — да (проверка в конце).
            pack = await conn.fetchval("SELECT pack_id FROM scenario_entity_pack_link WHERE scenario_id = $1 LIMIT 1", s)
            ogre, club, lair = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
            await conn.execute("INSERT INTO npc (id, name, data, tags) VALUES ($1, 'Огр', '{}', '[]')", ogre)
            await conn.execute("INSERT INTO game_item (id, name, data, tags) VALUES ($1, 'Дубина', '{}', '[]')", club)
            await conn.execute("INSERT INTO entity_pack_member (id, pack_id, entity_kind, entity_id) VALUES ($1, $2, 'npc', $3)",
                               uuid.uuid4(), pack, ogre)
            await conn.execute("""INSERT INTO item_ownership (id, item_id, npc_id, character_id, qty, equipped)
                VALUES ($1, $2, $3, NULL, 1, false)""", uuid.uuid4(), club, ogre)
            await conn.execute("""INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, location_id)
                VALUES ($1, $2, 'Логово', 2, '[]', $3)""", lair, s, uuid.UUID(t.place("Деревня")))
            await conn.execute("""INSERT INTO scene_exposure_template_npc (id, scene_exposure_id, template_npc_id, qty)
                VALUES ($1, $2, $3, 1)""", uuid.uuid4(), lair, ogre)
            ids["Логово"] = lair
            extra[t.session_id] = {k: str(v) for k, v in ids.items()}
    finally:
        await conn.close()
    for t in (go_t, py_t):
        preset = (await t.gm.http.post("/audio/presets", json={
            "audio_track_id": t.prep.track, "name": "Гул", "start_sec": 1.5, "end_sec": 4, "loop": False, "volume": 0.25})).json()
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            await conn.execute("""INSERT INTO scene_exposure_audio (scene_exposure_id, audio_track_id, volume, loop, fade_in,
                fade_out, order_num, preset_id) VALUES ($1, $2, 0.7, true, 1, 1, 0, $3)""",
                               uuid.UUID(extra[t.session_id]["Гонец"]), uuid.UUID(t.prep.track), uuid.UUID(preset["id"]))
        finally:
            await conn.close()
        extra[t.session_id]["preset"] = preset["id"]
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    try:
        for t in (go_t, py_t):
            await client.publish("core:session_changed", json.dumps({"session_id": t.session_id, "fields": ["npcs"]}))
    finally:
        await client.aclose()
    await asyncio.sleep(0.5)

    async def scene_id(t, name: str) -> str | None:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return await conn.fetchval("SELECT id::text FROM session_scene WHERE session_id = $1 AND body->>'name' = $2",
                                       uuid.UUID(t.session_id), name)
        finally:
            await conn.close()

    async def ambush(t) -> str:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return await conn.fetchval("SELECT id::text FROM scene_exposure WHERE scenario_id = $1 AND name = 'Засада'",
                                       uuid.UUID(t.launched_id))
        finally:
            await conn.close()

    async def resolve(t, raw: dict) -> dict:
        out = {}
        for k, v in raw.items():
            if isinstance(v, str) and ":" in v and v.split(":", 1)[0] in ("place", "scene", "ex", "beat"):
                kind, name = v.split(":", 1)
                if kind == "scene":
                    v = await scene_id(t, name)
                elif kind == "place":
                    v = t.place(name)
                elif kind == "beat":
                    v = extra[t.session_id]["beat"]
                else:
                    v = await ambush(t) if name == "Засада" else extra[t.session_id][name]
                v = v or stray
            out[k] = v
        return out

    s1, s2 = "scene:Сцена 1", "scene:Сцена 2"
    steps = [
        ("m", "add_scene", {"location_id": "place:Лес"}),
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": None}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Лес", "exposition_id": "ex:Засада"}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Лес", "exposition_id": "ex:Засада"}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Пещера", "exposition_id": "ex:Эхо"}),
        ("m", "apply_exposition", {"scene_id": s2, "from_location_id": "place:Пещера", "exposition_id": "ex:Эхо"}),
        ("m", "apply_exposition", {"scene_id": s2, "from_story_beat": "beat:Встреча", "exposition_id": "ex:Гонец"}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Деревня", "from_story_beat": "beat:Встреча",
                                   "exposition_id": "ex:Гонец"}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": stray, "from_story_beat": "beat:Встреча",
                                   "exposition_id": "ex:Гонец"}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Лес", "exposition_id": "ex:Гонец"}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Лес", "exposition_id": stray}),
        ("m", "apply_exposition", {"scene_id": stray, "from_location_id": "place:Лес", "exposition_id": "ex:Засада"}),
        ("m", "apply_exposition", {"scene_id": s1, "exposition_id": "ex:Засада"}),
        ("m", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Лес", "exposition_id": "xyz"}),
        ("a", "apply_exposition", {"scene_id": s1, "from_location_id": "place:Лес", "exposition_id": "ex:Засада"}),
        ("m", "apply_exposition", {"scene_id": s2, "from_location_id": "place:Деревня", "exposition_id": "ex:Тишина"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            body = await resolve(t, raw)
            if kind == "move_character_to_scene":
                body["character_id"] = t.hero("Бран")
            ack = await seat.ack(await seat.send(kind, **body))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"

    async def state(t) -> Any:
        names = await table_names(t)
        names.update({t.prep.templates["npc"]: "tpl:Тролль", t.prep.templates["item"]: "tpl:Верёвка",
                      t.prep.track: "track", extra[t.session_id]["preset"]: "preset"})
        names.update({v: f"ex:{k}" for k, v in extra[t.session_id].items() if k not in ("preset",)})
        names[await ambush(t)] = "ex:Засада"
        launched = uuid.UUID(t.launched_id)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            def rows(rs) -> list:
                out = []
                for r in rs:
                    r = dict(r)
                    for k in ("data", "tags"):
                        r[k] = json.loads(r[k]) if r[k] is not None else None
                    out.append(r)
                return out
            clones = rows(await conn.fetch(
                "SELECT 'npc' AS kind, name, copied_from::text, data::text, tags::text FROM npc"
                " WHERE scenario_id = $1 AND copied_from = ANY($2::uuid[]) UNION ALL"
                " SELECT 'item', name, copied_from::text, data::text, tags::text FROM game_item"
                " WHERE scenario_id = $1 AND copied_from = ANY($2::uuid[])", launched,
                [uuid.UUID(t.prep.templates["npc"]), uuid.UUID(t.prep.templates["item"])]))
            scenes = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_scene WHERE session_id = $1", uuid.UUID(t.session_id))]
            queue = [[r["position"], json.loads(r["body"])] for r in await conn.fetch(
                "SELECT position, body::text AS body FROM session_audio_queue WHERE session_id = $1 ORDER BY position",
                uuid.UUID(t.session_id))]
        finally:
            await conn.close()
        for body in scenes:
            body.pop("datetime", None)
        own = (await t.gm.http.get(f"/audio/{t.prep.track}")).json()["url"]
        for _, body in queue:
            body["added_at"] = bool(body.get("added_at"))
            # У каждого стола свой файл: адрес сверяется с треком своего стола.
            body["track_url"] = "свой трек" if body["track_url"] == own else body["track_url"]
        out = by_names({"clones": clones, "scenes": scenes, "queue": queue}, names)
        out["clones"].sort(key=lambda r: json.dumps(r, ensure_ascii=False, sort_keys=True))
        out["scenes"].sort(key=lambda b: b.get("_position", 0))
        return out

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    first = next(s for s in go["scenes"] if s["name"] == "Сцена 1")
    second = next(s for s in go["scenes"] if s["name"] == "Сцена 2")
    assert first["private"]["npc_ids"][:3] == ["npc:Староста", "npc:Тролль", "npc:Тролль"], first["private"]
    cave = next(b for b in first["containers"] if b["location_id"] == "location:Пещера")
    assert cave["private"]["npc_ids"] == ["npc:Гоблин", "npc:Тролль"] and cave["private"]["item_ids"] == [], cave
    assert second["private"]["item_ids"][-2:] == ["game_item:Верёвка", "game_item:Верёвка"], second["private"]
    assert [q[1]["reason"]["source_type"] for q in go["queue"]][-2:] == ["story_beat", "location"], go["queue"]
    assert go["queue"][-1][1]["start_sec"] == 1.5 and go["queue"][-1][1]["volume"] == 0.25, go["queue"][-1]

    # Шаблон НПС с вещью в сумке Python не копирует и отвечает ошибкой. Go копирует НПС вместе с вещью.
    answers = {}
    for side in ("go", "py"):
        t, seats = sides[side]
        body = await resolve(t, {"scene_id": s2, "from_location_id": "place:Деревня", "exposition_id": "ex:Логово"})
        answers[side] = (await seats["m"].ack(await seats["m"].send("apply_exposition", **body)))["ok"]
    assert answers == {"go": True, "py": False}, answers
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        ogre = await conn.fetchrow("""SELECT n.id FROM npc n JOIN npc t ON t.id = n.copied_from
            WHERE n.scenario_id = $1 AND t.name = 'Огр'""", uuid.UUID(go_t.launched_id))
        held = await conn.fetch("""SELECT i.name, t.name AS template FROM item_ownership o JOIN game_item i ON i.id = o.item_id
            JOIN game_item t ON t.id = i.copied_from WHERE o.npc_id = $1""", ogre["id"])
        lair = await conn.fetchval("SELECT body::text FROM session_scene WHERE session_id = $1 AND body->>'name' = 'Сцена 2'",
                                   uuid.UUID(go_t.session_id))
    finally:
        await conn.close()
    assert [(r["name"], r["template"]) for r in held] == [("Дубина", "Дубина")], held
    assert str(ogre["id"]) in json.loads(lair)["private"]["npc_ids"], lair
    for seat in (py_m, py_a):
        await seat.close()


async def test_player_assign_and_kick_socket_answer_like_python(server):
    """Выдать персонажа и выгнать игрока ведёт Go: список игроков, строки player, сцены и сокет выгнанного."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    stray = str(uuid.uuid4())

    async def doc_players(t) -> list:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            raw = await client.execute_command("JSON.GET", f"launched:{t.launched_id}", ".players")
        finally:
            await client.aclose()
        return json.loads(raw)

    async def player_id(t, who: str) -> str:
        person = {"first": t.p1, "second": t.p2}[who]
        for p in await doc_players(t):
            if str((p.get("user") or {}).get("id")) == str(person.id):
                return p["id"]
        return stray

    async def resolve(t, raw: dict) -> dict:
        out = {}
        for k, v in raw.items():
            if isinstance(v, str) and ":" in v and v.split(":", 1)[0] in ("hero", "scene", "player"):
                kind, name = v.split(":", 1)
                if kind == "hero":
                    v = t.hero(name)
                elif kind == "player":
                    v = await player_id(t, name)
                else:
                    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
                    try:
                        v = await conn.fetchval("SELECT id::text FROM session_scene WHERE session_id = $1"
                                                " AND body->>'name' = $2", uuid.UUID(t.session_id), name)
                    finally:
                        await conn.close()
                v = v or stray
            out[k] = v
        return out

    def masked(value: Any) -> Any:
        if isinstance(value, dict):
            return {k: (bool(v) if k in ("captured_at", "joined_at") else masked(v)) for k, v in value.items()}
        if isinstance(value, list):
            return [masked(v) for v in value]
        return value

    async def player_rows(t) -> list:
        names = await table_names(t)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = []
            for r in await conn.fetch("SELECT user_id::text, character_id::text, character_source_type,"
                                      " character_snapshot::text FROM player WHERE game_session_id = $1",
                                      uuid.UUID(t.session_id)):
                r = dict(r)
                snap = json.loads(r["character_snapshot"]) if r["character_snapshot"] else None
                # снимок — по порядку ключей, как его записали
                r["character_snapshot"] = [[k, v] for k, v in snap.items()] if isinstance(snap, dict) else snap
                rows.append(r)
        finally:
            await conn.close()
        out = by_names(masked(rows), names)
        for r in out:
            if isinstance(r["character_snapshot"], list):
                r["character_snapshot"] = [[k, bool(v) if k == "captured_at" else v] for k, v in r["character_snapshot"]]
        out.sort(key=lambda r: json.dumps(r, ensure_ascii=False, sort_keys=True))
        return out

    async def players_view(t) -> Any:
        names = await table_names(t)
        out = [await player_rows(t)]
        for p in await doc_players(t):
            p = masked(p)
            p["name"] = p["name"].rsplit(" ", 1)[0] if isinstance(p.get("name"), str) else p.get("name")
            if isinstance(p.get("user"), dict):
                p["user"] = {k: (v.rsplit(" ", 1)[0] if k == "full_name" and isinstance(v, str) else
                                 None if k == "email" else v) for k, v in p["user"].items()}
            out.append([list(p.keys()), p])
        return by_names(out, names)

    s1 = "scene:Сцена 1"
    # Выдать и выгнать Go берётся, только когда список игроков в виде модели. Снятие и выдача
    # персонажа оставляют в нём лишние ключи; цвет ведёт тогда Python и пишет список заново.
    paint = lambda who: ("m", "master_set_player_color", {"player_id": f"player:{who}", "color": "#123456"})  # noqa: E731
    steps = [
        ("m", "add_scene", {"location_id": None}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": "hero:Бран"}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": "hero:Искра"}),
        ("m", "kick_player", {"player_id": stray}),
        ("m", "master_assign_character", {"player_id": "player:first", "character_id": "hero:Искра"}),
        ("m", "master_assign_character", {"player_id": stray, "character_id": "hero:Бран"}),
        ("m", "master_assign_character", {"player_id": "player:first", "character_id": stray}),
        ("m", "master_deselect_character", {"player_id": "player:second"}),
        paint("first"),
        ("m", "master_assign_character", {"player_id": "player:first", "character_id": "hero:Искра"}),
        paint("first"),
        ("m", "master_assign_character", {"player_id": "player:first", "character_id": "hero:Искра"}),
        paint("second"),
        ("m", "master_assign_character", {"player_id": "player:second", "character_id": "hero:Бран"}),
        ("a", "master_assign_character", {"player_id": "player:first", "character_id": "hero:Бран"}),
        ("m", "master_assign_character", {"player_id": "player:first", "character_id": "xyz"}),
        paint("first"),
        ("m", "kick_player", {"player_id": "player:second"}),
        ("m", "kick_player", {"player_id": "player:second"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            body = await resolve(t, raw)
            if kind == "add_scene":
                body["location_id"] = t.place("Деревня")
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **body))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"
        if kind == "master_assign_character" and answers[0]["ok"]:
            go, py = await players_view(go_t), await players_view(py_t)
            assert go == py, f"{i} {kind}: " + differ(go, py)

    # Выгнанная узнаёт причину, и сокет её закрыт — и через Go, и у Python.
    for seat in (go_t.b, py_b):
        await stand.eventually(lambda: seat.closed_by_server, what="сокет выгнанной закрыт")
        assert seat.refused and seat.refused["reason"] == "kicked", seat.messages[-3:]
    go_t.seats.remove(go_t.b)
    await asyncio.sleep(0.5)
    assert not go_t.a.closed_by_server and not py_a.closed_by_server, "первый игрок остаётся за столом"

    async def state(t) -> Any:
        names = await table_names(t)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = []
            for r in await conn.fetch("SELECT user_id::text, character_id::text, character_source_type,"
                                      " character_snapshot::text FROM player WHERE game_session_id = $1",
                                      uuid.UUID(t.session_id)):
                r = dict(r)
                r["character_snapshot"] = json.loads(r["character_snapshot"]) if r["character_snapshot"] else None
                rows.append(r)
            scenes = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_scene WHERE session_id = $1", uuid.UUID(t.session_id))]
            journal = sorted(list(r) for r in await conn.fetch(
                "SELECT object_type, object_id::text, op, count(*) FROM object_change"
                " WHERE session_id = $1 AND version = 0 AND op = 'updated' GROUP BY 1, 2, 3", uuid.UUID(t.session_id)))
            # appeared и gone пишет пересборка зон в своё время: их число от действия не зависит.
        finally:
            await conn.close()
        for body in scenes:
            body.pop("datetime", None)
        players = [[list(p.keys()), p] for p in await doc_players(t)]
        out = by_names(masked({"players": players, "rows": rows, "scenes": scenes, "journal": journal}), names)
        for p in out["players"]:
            # имена людей у столов свои: только без хвоста
            for k in ("name",):
                if isinstance(p[1].get(k), str):
                    p[1][k] = p[1][k].rsplit(" ", 1)[0]
            if isinstance(p[1].get("user"), dict):
                p[1]["user"] = {k: (v.rsplit(" ", 1)[0] if k == "full_name" and isinstance(v, str) else
                                    None if k == "email" else v) for k, v in p[1]["user"].items()}
        out["rows"].sort(key=lambda r: json.dumps(r, ensure_ascii=False, sort_keys=True))
        out["journal"].sort()
        return out

    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    assert [r["character_id"] for r in go["rows"]] == ["hero:Искра"], go["rows"]
    for seat in (py_m, py_a):
        await seat.close()


async def test_scene_cue_socket_answer_like_python(server):
    """Знак игрока рассылает Go: тост с именем, значком и цветом — мастеру и всем игрокам, как у Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            await conn.execute("UPDATE player_character SET icon_url = NULL, img_url = 'http://img.example' WHERE id = $1",
                               uuid.UUID(t.hero("Бран")))
    finally:
        await conn.close()
    import redis.asyncio as aioredis
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    try:
        for t in (go_t, py_t):
            await client.publish("core:session_changed", json.dumps({"session_id": t.session_id, "fields": ["characters"]}))
    finally:
        await client.aclose()
    await asyncio.sleep(0.5)

    async def player_id(t, person) -> str:
        return next(p["id"] for p in sides["go" if t is go_t else "py"][1]["m"].init["players"]
                    if str(p["user"]["id"]) == str(person.id))

    def cues(seat) -> list:
        return [m for m in seat.messages if m.get("msg_type") == "scene_cue"]

    steps = [
        ("m", "master_set_player_color", {"player_id": "first", "color": "#aa5500"}),
        ("a", "scene_cue", {"kind": "hand"}),
        ("b", "scene_cue", {"kind": "up"}),
        ("m", "scene_cue", {"kind": "down", "user_role": "player"}),
        ("a", "scene_cue", {"kind": "x"}),
        ("m", "master_deselect_character", {"player_id": "second"}),
        ("b", "scene_cue", {"kind": "down"}),
        ("a", "scene_cue", {"kind": "down"}),
    ]
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            body = dict(raw)
            if body.get("player_id") in ("first", "second"):
                body["player_id"] = await player_id(t, t.p1 if body["player_id"] == "first" else t.p2)
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **body))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"
    await asyncio.sleep(0.5)
    go = {who: cues(seat) for who, seat in sides["go"][1].items()}
    py = {who: cues(seat) for who, seat in sides["py"][1].items()}
    assert go == py, differ(go, py)
    assert [c["kind"] for c in go["m"]] == ["hand", "up", "down"], go["m"]
    assert go["m"][0]["name"] == "Бран" and go["m"][0]["icon_url"] == "http://img.example/", go["m"][0]
    assert go["m"][0]["color"] == "#aa5500", go["m"][0]
    assert go["a"] == go["m"] == go["b"], go
    for seat in (py_m, py_a, py_b):
        await seat.close()


async def test_cancel_action_socket_answer_like_python(server):
    """Отмену хода ведёт Go: мастер отменяет любой ход, начавший — пока кубы не брошены, как у Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    for t in (go_t, py_t):
        t.village = await t.open_scene("Деревня")
        for hero in ("Бран", "Искра"):
            await t.m.act("move_character_to_scene", scene_id=t.village, character_id=t.hero(hero))
        await t.settle()
    labels = {"go": {}, "py": {}}
    png = "data:image/png;base64," + base64.b64encode(b"\x89PNG" + b"0" * 120).decode()

    async def action_ids(t) -> list[str]:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return [r["id"] for r in await conn.fetch(
                "SELECT body->>'id' AS id FROM session_action WHERE session_id = $1"
                " ORDER BY coalesce((body->>'_position')::int, 0)", uuid.UUID(t.session_id))]
        finally:
            await conn.close()

    async def bodies(t) -> list:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_action WHERE session_id = $1"
                " ORDER BY coalesce((body->>'_position')::int, 0)", uuid.UUID(t.session_id))]
        finally:
            await conn.close()
        text = json.dumps(rows, ensure_ascii=False)
        side = "go" if t is go_t else "py"
        names = {t.session_id: "сессия", t.village: "Деревня", str(t.gm.id): "мастер", str(t.p1.id): "a",
                 str(t.p2.id): "b", t.hero("Бран"): "Бран", t.hero("Искра"): "Искра"}
        names.update({v: k for k, v in labels[side].items()})
        for old, new in names.items():
            text = text.replace(old, new)
        # Жест броска — своя строка у каждого стола.
        text = re.sub(r'("\w*gesture_id": )"[0-9a-f-]{36}"', r'\1"жест"', text)
        return json.loads(text)

    # (кто, что, ход по метке, вход). «run» начинает ход, метка — его имя.
    steps = [
        ("a", "run", "A1", None),
        ("b", "cancel_action_step", "A1", None),
        ("m", "cancel_action_step", "мимо", None),
        ("a", "cancel_action_step", "A1", None),
        ("a", "cancel_action_step", "A1", None),
        ("b", "cancel_action_step", "A1", None),
        ("a", "run", "A2", None),
        ("a", "patch_action_step", "A2", {"declaration": "Бран прыгает", "expression": "2d6"}),
        ("a", "cancel_action_step", "A2", None),
        ("a", "run", "A3", None),
        ("a", "patch_action_step", "A3", {"declaration": "Бран прыгает", "expression": "2d6"}),
        ("a", "submit_action_step", "A3", {}),
        ("a", "submit_action_step", "A3", {"roll_seed": "seed-1"}),
        ("a", "cancel_action_step", "A3", None),
        ("b", "cancel_action_step", "A3", None),
        ("m", "cancel_action_step", "A3", None),
        ("m", "run", "M1", None),
        ("a", "cancel_action_step", "M1", None),
        ("m", "cancel_action_step", "M1", None),
        ("b", "run", "B1", None),
        ("m", "cancel_action_step", "B1", None),
        ("b", "cancel_action_step", "B1", None),
        ("a", "move", "D1", None),
        ("a", "submit_action_step", "D1", {"_stageKey": "perform_move.declare", "move_ids": ["go_aggro"], "stat_id": "str"}),
        ("a", "cancel_action_step", "D1", None),
        ("a", "move", "D2", None),
        ("a", "submit_action_step", "D2", {"_stageKey": "perform_move.declare", "move_ids": ["go_aggro"], "stat_id": "str"}),
        ("a", "submit_action_step", "D2", {"_stageKey": "perform_move.aid", "request_aid": False}),
        ("a", "submit_action_step", "D2", {"_stageKey": "perform_move.roll", "roll_seed": png}),
        ("a", "cancel_action_step", "D2", None),
        ("m", "cancel_action_step", "D2", None),
    ]
    for i, (who, kind, label, data) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            if kind in ("run", "move"):
                before = await action_ids(t)
                ack = await seat.ack(await seat.send("run_scene_action", scene_id=t.village, action_key=(
                    "common.free_dice_roll" if kind == "run" else "perform_move")))
                after = await action_ids(t)
                labels[side][label] = next(x for x in after if x not in before)
            else:
                action = labels[side].get(label, str(uuid.uuid5(uuid.NAMESPACE_DNS, label)))
                body = {"action_id": action}
                if data is not None:
                    body["input"] = data
                ack = await seat.ack(await seat.send(kind, **body))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1], f"{i} {who} {kind} {label}: Go {answers[0]}, Python {answers[1]}"
    go, py = await bodies(go_t), await bodies(py_t)
    assert go == py, differ(go, py)
    status = {a["id"]: a["status"] for a in go}
    assert set(status.values()) == {"canceled"} and len(status) == 7, status
    by = {a["id"]: a["lastError"]["issues"][0]["byUserId"] for a in go}
    # Свободный бросок начавший отменяет и после кубов: Python запирает только ход с entry.roll.
    assert by == {"A1": "a", "A2": "a", "A3": "a", "M1": "мастер", "B1": "мастер", "D1": "a", "D2": "мастер"}, by
    d2 = next(a for a in go if a["id"] == "D2")["workflow"]
    assert d2["status"] == "canceled" and d2["context"]["entry"]["roll"]["dice"], d2
    for seat in (py_m, py_a, py_b):
        await seat.close()


async def test_start_action_socket_answer_like_python(server):
    """Начало хода ведёт Go: тот же запрос к правилам, броски по просьбе правил и та же запись хода, что у Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}
    for t in (go_t, py_t):
        t.village = await t.open_scene("Деревня")
        for hero in ("Бран", "Искра"):
            await t.m.act("move_character_to_scene", scene_id=t.village, character_id=t.hero(hero))
        await t.settle()
    png = "data:image/png;base64," + base64.b64encode(b"\x89PNG" + b"1" * 90).decode()

    def names(t) -> dict:
        return {t.session_id: "сессия", t.village: "Деревня", str(t.gm.id): "мастер", str(t.p1.id): "a",
                str(t.p2.id): "b", t.hero("Бран"): "Бран", t.hero("Искра"): "Искра", t.launched_id: "сценарий"}

    def masked(t, value):
        text = json.dumps(value, ensure_ascii=False, sort_keys=True)
        for old, new in names(t).items():
            text = text.replace(old, new)
        for person, label in ((t.gm, "Мастер"), (t.p1, "Первый"), (t.p2, "Вторая")):
            text = text.replace(person.name, label)
        seen: dict[str, str] = {}
        text = re.sub(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
                      lambda m: seen.setdefault(m.group(0), f"id{len(seen)}"), text)
        return json.loads(text)

    async def bodies(t) -> list:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_action WHERE session_id = $1"
                " ORDER BY coalesce((body->>'_position')::int, 0)", uuid.UUID(t.session_id))]
        finally:
            await conn.close()
        for row in rows:
            row["id"] = "ход"
        return masked(t, rows)

    asked = {"go": [], "py": []}

    def side_of(request) -> str | None:
        scene = (request.get("scene") or {}).get("id")
        return "go" if scene == go_t.village else "py" if scene == py_t.village else None

    def record(request):
        side = side_of(request)
        if side:
            asked[side].append(masked(go_t if side == "go" else py_t, request))

    def passing(request):
        record(request)
        return None

    def rolling(request):
        record(request)
        if not request["rolls"]:
            return {"ok": True, "need": [{"id": "r1", "expression": "2d6+1d8", "seed": png, "salt": "s1"},
                                          {"id": "r2", "expression": "d20", "seed": "простой"}]}
        return {"ok": True, "issues": [], "participantIds": [request["actorUserId"].upper()], "can_close": True,
                "workflow": {"actionKey": request["actionKey"], "stageKey": "x", "stageData": {"z": 1, "a": [2, {"b": 3}]},
                             "context": {"rolls": request["rolls"]}, "status": "active", "tags": ["t", "a"]}}

    def bare(request):
        record(request)
        return {"ok": True, "workflow": {"actionKey": request["actionKey"], "stageKey": "голый"}}

    def endless(request):
        record(request)
        return {"ok": True, "need": [{"id": f"r{len(request['rolls'])}", "expression": "1d6", "seed": "x"}]}

    def refusing(request):
        record(request)
        return {"ok": False, "issues": [{"path": "", "level": "error", "message": "нельзя"}],
                "workflow": {"actionKey": request["actionKey"], "stageKey": ""}}

    def closed(request):
        record(request)
        return {"ok": True, "workflow": {"actionKey": request["actionKey"], "stageKey": "done", "status": "completed"},
                "participantIds": [], "can_close": False}

    steps = [
        ("m", "common.free_dice_roll", "village", passing),
        ("a", "common.free_dice_roll", "village", passing),
        ("a", "perform_move", "village", passing),
        ("a", "common.free_dice_roll", "мимо", passing),
        ("a", "нет_такого", "village", passing),
        ("a", "свой", "village", rolling),
        ("m", "свой", "village", bare),
        ("m", "свой", "village", endless),
        ("m", "свой", "village", refusing),
        ("a", "свой", "village", closed),
        ("a", "common.free_dice_roll", "village", "down"),
    ]
    try:
        for i, (who, key, where, answer) in enumerate(steps):
            answers = []
            for side in ("go", "py"):
                t, seats = sides[side]
                server.rules.down = answer == "down"
                server.rules.answer = passing if answer == "down" else answer
                scene = t.village if where == "village" else str(uuid.uuid5(uuid.NAMESPACE_DNS, where))
                seat = seats[who]
                drawing = server.media / "rolls" / (hashlib.sha256(png.encode()).hexdigest()[:32] + ".png")
                drawing.unlink(missing_ok=True)
                ack = await seat.ack(await seat.send("run_scene_action", scene_id=scene, action_key=key))
                answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
                if answer is rolling:
                    assert drawing.read_bytes() == base64.b64decode(png.split(",", 1)[1]), f"{side}: рисунок броска"
            assert answers[0] == answers[1], f"{i} {who} {key} {where}: Go {answers[0]}, Python {answers[1]}"
    finally:
        await server.rules.recover()
    assert asked["go"] == asked["py"], differ(asked["go"], asked["py"])
    go, py = await bodies(go_t), await bodies(py_t)
    assert go == py, differ(go, py)
    keys = [a["actionKey"] for a in go]
    assert keys == ["common.free_dice_roll", "common.free_dice_roll", "perform_move", "свой", "свой", "свой"], keys
    rolled = go[3]["workflow"]["context"]["rolls"]
    assert rolled["r1"]["gesture"] and rolled["r1"]["seed_image"].startswith("rolls/") and rolled["r2"]["seed_image"] is None, rolled
    assert go[3]["participantIds"] == ["a"] and go[3]["tags"] == ["t", "a"] and go[3]["can_close"], go[3]
    assert go[4]["workflow"] == {"actionKey": "свой", "stageKey": "голый", "stageData": {}, "context": {},
                                 "status": "active", "tags": []}, go[4]
    assert go[5]["status"] == "completed", go[5]
    for seat in (py_m, py_a):
        await seat.close()


async def test_action_step_socket_answer_like_python(server):
    """Шаг хода ведёт Go: запрос к правилам, жесты, журнал, история бросков и запись хода — как у Python.
    Чего Go пока не умеет (описанное неверно, странные строки журнала), он отдаёт Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    for t in (go_t, py_t):
        t.village = await t.open_scene("Деревня")
        for hero in ("Бран", "Искра"):
            await t.m.act("move_character_to_scene", scene_id=t.village, character_id=t.hero(hero))
        await t.m.act("make_element_public", scene_id=t.village, npc_id=t.npc("Волк"), public=True)
        await t.settle()
    png = "data:image/png;base64," + base64.b64encode(b"\x89PNG" + b"2" * 120).decode()
    other = "data:image/png;base64," + base64.b64encode(b"\x89PNG" + b"3" * 60).decode()
    stocked = "data:image/png;base64," + base64.b64encode(b"\x89PNG" + b"4" * 70).decode()
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            await conn.execute(
                "INSERT INTO prepared_roll_seed (id, player_id, position, image) SELECT $1, id, 0, $2 FROM player"
                " WHERE game_session_id = $3 AND user_id = $4", uuid.uuid4(), stocked, uuid.UUID(t.session_id), t.p1.id)
    finally:
        await conn.close()
    labels = {"go": {}, "py": {}}

    def masked(t, value):
        side = "go" if t is go_t else "py"
        text = json.dumps(value, ensure_ascii=False, sort_keys=True)
        known = {t.session_id: "сессия", t.village: "Деревня", str(t.gm.id): "мастер", str(t.p1.id): "a",
                 str(t.p2.id): "b", t.hero("Бран"): "Бран", t.hero("Искра"): "Искра", t.npc("Волк"): "Волк"}
        known.update({v: k for k, v in labels[side].items()})
        for old, new in known.items():
            text = text.replace(old, new)
        for person, label in ((t.gm, "Мастер"), (t.p1, "Первый"), (t.p2, "Вторая")):
            text = text.replace(person.name, label)
        seen: dict[str, str] = {}
        text = re.sub(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
                      lambda m: seen.setdefault(m.group(0), f"id{len(seen)}"), text)
        text = re.sub(r'"(dt|created_at|changed_at)": "[^"]*"', r'"\1": "время"', text)
        return json.loads(text)

    async def fetch(query: str, t) -> list:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return [dict(r) for r in await conn.fetch(query, uuid.UUID(t.session_id))]
        finally:
            await conn.close()

    async def state(t) -> dict:
        actions = [json.loads(r["body"]) for r in await fetch(
            "SELECT body::text AS body FROM session_action WHERE session_id = $1"
            " ORDER BY coalesce((body->>'_position')::int, 0)", t)]
        logs = [json.loads(r["body"]) for r in await fetch(
            "SELECT body::text AS body FROM session_log_line WHERE session_id = $1"
            " ORDER BY coalesce((body->>'_position')::int, 0)", t)]
        # dice и meta — колонки json: сравнивается разобранное, Go пишет их без пробелов.
        rolls = [{k: (str(v) if isinstance(v, uuid.UUID) else json.loads(v) if k in ("dice", "meta") else v)
                  for k, v in r.items()} for r in await fetch(
            "SELECT user_id, player_id, character_id, action_id, action_key, roll_kind, system_id, title, expression,"
            " dice::text AS dice, total, outcome, seed_hash, seed_image_ref, meta::text AS meta FROM roll_record"
            " WHERE session_id = $1 ORDER BY created_at", t)]
        gestures = sorted([{k: (str(v) if isinstance(v, uuid.UUID) else v) for k, v in r.items()} for r in await fetch(
            "SELECT user_id, seed_hash, image_ref, reason, version FROM roll_gesture WHERE session_id = $1", t)],
            key=lambda g: json.dumps(g, sort_keys=True, default=str))
        return masked(t, {"actions": actions, "logs": logs, "rolls": rolls, "gestures": gestures})

    asked = {"go": [], "py": []}

    def side_of(request) -> str | None:
        scene = (request.get("scene") or {}).get("id")
        return "go" if scene == go_t.village else "py" if scene == py_t.village else None

    def record(request):
        side = side_of(request)
        if side:
            asked[side].append(masked(go_t if side == "go" else py_t, request))

    def passing(request):
        record(request)
        return None

    def faking(answer):
        def run(request):
            record(request)
            if request["kind"] == "start":
                return {"ok": True, "workflow": {"actionKey": request["actionKey"], "stageKey": "s"}, "participantIds": []}
            done = answer(request)
            done.setdefault("ok", True)
            done.setdefault("workflow", {**request["workflow"], "stageData": {"шаг": request["kind"]}})
            return done
        return run

    def logged(request):
        return {"logEvents": [
            {"log_type": "action_text", "text": "Бран смотрит", "tags": ["x"]},
            {"log_type": "roll", "title": "Проверка", "roll_kind": "dw.move", "dice": [3, 4], "total": 9, "outcome": "7-9",
             "seed": png, "meta": {"character_id": request["actorUserId"], "expression": "2d6", "system_id": "dungeon_world"}},
            {"log_type": "roll", "seed": "простой", "action_id": None, "action_key": None, "meta": {"stat_id": "str"}},
            {"log_type": "roll", "seed": "x" * 300, "dice": [], "meta": {"expression": 5}},
            {"log_type": "чужой", "text": "мимо"},
        ], "participantIds": [request["actorUserId"]]}

    def seeded(request):
        return {"workflow": {**request["workflow"], "context": {"entry": {"roll": {"roll_seed": png, "gesture_id": "старый"},
                                                                          "damage": [{"damage_seed": other}, {"seed": other}]}}}}

    def finishing(request):
        return {"workflow": {**request["workflow"], "status": "completed",
                             "context": {"entry": {"log_lines": ["первая", "  ", "вторая"]}}}, "can_close": True}

    def odd_lines(request):
        return {"workflow": {**request["workflow"], "status": "completed", "context": {"entry": {"log_lines": ["а", 5]}}}}

    def odd_log(request):
        own = str(uuid.uuid5(uuid.NAMESPACE_DNS, f"строка-{side_of(request)}"))
        labels[side_of(request)]["СТРОКА"] = own
        return {"logEvents": [{"log_type": "action_text", "text": "свой id", "id": own}]}

    def operating(request):
        return {"operations": [{"op": "tags.add", "kind": "npc", "id": go_npc(request), "tags": ["ранен"]}]}

    def go_npc(request):
        return go_t.npc("Волк") if side_of(request) == "go" else py_t.npc("Волк")

    def broken(request):
        return {"logEvents": ["не объект"]}

    def refusing(request):
        return {"ok": False, "issues": [{"path": "x", "message": "нельзя", "level": "error"}],
                "participantIds": [request["actorUserId"]]}

    def untagged(request):
        return {"workflow": {**request["workflow"], "stageKey": "другая", "tags": []}}

    def tagged(request):
        return {"workflow": {**request["workflow"], "stageKey": "другая", "tags": ["свой"]}}

    # (кто, что, ход, вход, ответ правил). «start:ключ» начинает ход с меткой.
    steps = [
        ("a", "start:common.free_dice_roll", "F1", None, passing),
        ("a", "patch_action_step", "F1", {"declaration": "Бран прыгает", "expression": "2d6+1d4"}, passing),
        ("a", "submit_action_step", "F1", {}, passing),
        ("a", "submit_action_step", "F1", {"usePreparedSeed": False}, passing),
        ("a", "submit_action_step", "F1", {"roll_seed": png}, passing),
        ("a", "submit_action_step", "F1", {}, passing),
        ("a", "submit_action_step", "мимо", {}, passing),
        ("a", "start:common.free_dice_roll", "F2", None, passing),
        ("a", "patch_action_step", "F2", {"declaration": "Бран бежит"}, passing),
        ("a", "submit_action_step", "F2", {}, passing),
        ("a", "submit_action_step", "F2", {"roll_seed": png, "usePreparedSeed": True}, passing),
        ("a", "start:common.free_dice_roll", "F3", None, passing),
        ("a", "patch_action_step", "F3", {"declaration": "Бран из запаса", "expression": "1d6"}, passing),
        ("a", "submit_action_step", "F3", {}, passing),
        ("a", "submit_action_step", "F3", {"usePreparedSeed": True}, passing),
        ("m", "start:свой", "S1", None, faking(logged)),
        ("m", "submit_action_step", "S1", {"x": 1}, faking(logged)),
        ("m", "patch_action_step", "S1", {"x": 2}, faking(logged)),
        ("m", "submit_action_step", "S1", {"seed": png}, faking(seeded)),
        ("m", "patch_action_step", "S1", {}, faking(refusing)),
        ("m", "submit_action_step", "S1", {}, faking(refusing)),
        ("m", "submit_action_step", "S1", {}, "down"),
        ("m", "patch_action_step", "S1", {}, "down"),
        ("m", "submit_action_step", "S1", {}, faking(odd_log)),
        ("m", "submit_action_step", "S1", {}, faking(broken)),
        ("m", "patch_action_step", "S1", {}, faking(broken)),
        ("m", "submit_action_step", "S1", {}, faking(operating)),
        ("m", "submit_action_step", "S1", {}, faking(finishing)),
        ("m", "start:свой", "S3", None, faking(seeded)),
        ("m", "submit_action_step", "S3", {"seed": other}, faking(seeded)),
        ("m", "patch_action_step", "S3", {}, faking(tagged)),
        ("m", "patch_action_step", "S3", {}, faking(untagged)),
        ("m", "start:свой", "S2", None, faking(odd_lines)),
        ("m", "submit_action_step", "S2", {}, faking(odd_lines)),
        ("a", "start:perform_move", "D1", None, passing),
        ("a", "submit_action_step", "D1", {"_stageKey": "perform_move.declare", "move_ids": ["go_aggro"], "stat_id": "str"}, passing),
        ("a", "submit_action_step", "D1", {"_stageKey": "perform_move.aid", "request_aid": False}, passing),
        ("a", "submit_action_step", "D1", {"_stageKey": "perform_move.roll", "roll_seed": png}, passing),
    ]
    try:
        for i, (who, kind, label, data, answer) in enumerate(steps):
            answers = []
            for side in ("go", "py"):
                t, seats = sides[side]
                server.rules.down = answer == "down"
                server.rules.answer = passing if answer == "down" else answer
                seat = seats[who]
                if kind.startswith("start:"):
                    before = {a["id"] for a in (await state(t))["actions"]}
                    raw = await fetch("SELECT body->>'id' AS id FROM session_action WHERE session_id = $1", t)
                    known = {r["id"] for r in raw}
                    ack = await seat.ack(await seat.send("run_scene_action", scene_id=t.village, action_key=kind[6:]))
                    raw = await fetch("SELECT body->>'id' AS id FROM session_action WHERE session_id = $1", t)
                    labels[side][label] = next((r["id"] for r in raw if r["id"] not in known), None)
                    assert labels[side][label], f"{i} {side}: ход {label} не начат"
                    del before
                else:
                    action = labels[side].get(label, str(uuid.uuid5(uuid.NAMESPACE_DNS, label)))
                    ack = await seat.ack(await seat.send(kind, action_id=action, input=data))
                answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
            assert answers[0] == answers[1], f"{i} {who} {kind} {label}: Go {answers[0]}, Python {answers[1]}" + (
                "\n" + server.log_tail(6000) if answers[1].get("failed") else "")
    finally:
        await server.rules.recover()
    # Шаг, который Go отдал Python, правила слышат дважды подряд: от Go и от Python.
    def once(requests: list) -> list:
        return [r for i, r in enumerate(requests) if i == 0 or r != requests[i - 1]]

    assert len(asked["go"]) > len(once(asked["go"])), "Go отдал Python хоть один шаг"
    assert once(asked["go"]) == once(asked["py"]), differ(once(asked["go"]), once(asked["py"]))
    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    by = {a["id"]: a for a in go["actions"]}
    assert by["F1"]["status"] == "completed" and by["S1"]["status"] == "completed" and by["S2"]["status"] == "completed", by
    roll = by["S1"]["workflow"]["context"]
    assert [r["log_type"] for r in go["logs"]].count("roll") >= 4, go["logs"]
    assert any(r.get("text") == "вторая" and r["tags"] == ["workflow"] for r in go["logs"]), go["logs"]
    assert any(g["reason"] == "Проверка" for g in go["gestures"]), go["gestures"]
    assert (by["F3"]["workflow"]["context"].get("roll") or {}).get("dice"), json.dumps(by["F3"], ensure_ascii=False)[:3000]  # бросок из запаса
    assert by["S3"]["tags"] == ["свой"] and by["S3"]["workflow"]["stageKey"] == "s", by["S3"]
    assert any(r["id"] == "СТРОКА" for r in go["logs"]), "строка со своим id"
    entry = by["S3"]["workflow"]["context"]["entry"]
    assert sorted(entry["damage"][0]) == ["damage_seed", "damage_seed_gesture_id", "damage_seed_gesture_url"], entry
    assert sorted(entry["damage"][1]) == ["gesture_id", "gesture_url", "seed", "seed_gesture_id", "seed_gesture_url"], entry
    # Python: прежний gesture_id, стоящий после roll_seed, перебивает новый. Go повторяет.
    assert entry["roll"]["gesture_id"] == "старый" and entry["roll"]["roll_seed_gesture_id"] != "старый", entry
    del roll
    for seat in (py_m, py_a, py_b):
        await seat.close()


async def test_action_operations_socket_answer_like_python(server):
    """Операции правил применяет Go: данные и теги персонажей, НПС, сцен и препятствий, строка летописи;
    отказы — тем же текстом, что у Python. Описанное неверно Go отдаёт Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    sides = {"go": (go_t, go_t.m), "py": (py_t, py_m)}
    for t in (go_t, py_t):
        t.village = await t.open_scene("Деревня")
        for hero in ("Бран", "Искра"):
            await t.m.act("move_character_to_scene", scene_id=t.village, character_id=t.hero(hero))
        await t.m.act("make_element_public", scene_id=t.village, npc_id=t.npc("Волк"), public=True)
        await t.m.act("create_obstacle", scene_id=t.village, obstacle={"name": "Ров", "data": {"глубина": 2}, "force": True})
        await t.settle()
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            await conn.execute("""UPDATE player_character SET data = jsonb_set(jsonb_set(data::jsonb, '{слово}', '"текст"'),
                '{дробь}', '1.5')::json WHERE id = $1""", uuid.UUID(t.hero("Бран")))
            body = json.loads(await conn.fetchval(
                "SELECT body::text FROM session_scene WHERE id = $1 AND session_id = $2", uuid.UUID(t.village),
                uuid.UUID(t.session_id)))
            t.ditch = next(o["id"] for side in ("public", "private") for o in (body.get(side) or {}).get("obstacles") or [])
    finally:
        await conn.close()

    def ids(t) -> dict:
        return {"Бран": t.hero("Бран"), "Искра": t.hero("Искра"), "Волк": t.npc("Волк"), "Деревня": t.village,
                "Ров": t.ditch, "чужой": (py_t if t is go_t else go_t).npc("Волк")}

    def side_of(request) -> str | None:
        scene = (request.get("scene") or {}).get("id")
        return "go" if scene == go_t.village else "py" if scene == py_t.village else None

    def masked(t, value):
        text = json.dumps(value, ensure_ascii=False, sort_keys=True)
        for name, oid in ids(t).items():
            text = text.replace(oid, name)
        for old, new in {t.session_id: "сессия", str(t.gm.id): "мастер", t.launched_id: "сценарий"}.items():
            text = text.replace(old, new)
        seen: dict[str, str] = {}
        text = re.sub(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
                      lambda m: seen.setdefault(m.group(0), f"id{len(seen)}"), text)
        text = re.sub(r'"(game_time|datetime|scene_time)": "[^"]*"', r'"\1": "время"', text)
        return json.loads(text)

    async def state(t) -> dict:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            sid = uuid.UUID(t.session_id)
            actions = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_action WHERE session_id = $1"
                " ORDER BY coalesce((body->>'_position')::int, 0)", sid)]
            scenes = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_scene WHERE session_id = $1 ORDER BY id", sid)]
            for sc in scenes:
                sc.pop("available_actions_by_role", None)
            rows = {}
            for name in ("Бран", "Искра"):
                r = await conn.fetchrow("SELECT data::text, tags::text, version FROM player_character WHERE id = $1",
                                        uuid.UUID(ids(t)[name]))
                rows[name] = [json.loads(r["data"]), json.loads(r["tags"] or "null"), r["version"]]
            r = await conn.fetchrow("SELECT data::text, tags::text, version FROM npc WHERE id = $1", uuid.UUID(t.npc("Волк")))
            rows["Волк"] = [json.loads(r["data"]), json.loads(r["tags"] or "null"), r["version"]]
            chronicle = [dict(r) for r in await conn.fetch(
                "SELECT kind, text, subject_kind, subject_id::text, scene_id::text, location_id::text, game_time::text,"
                " payload::text, author_user_id::text FROM chronicle_line WHERE scenario_id = $1 ORDER BY real_at",
                uuid.UUID(t.launched_id))]
            for c in chronicle:
                c["payload"] = json.loads(c["payload"])
        finally:
            await conn.close()
        return masked(t, {"actions": actions, "scenes": scenes, "rows": rows, "chronicle": chronicle})

    def ops_for(make):
        def run(request):
            if side_of(request) is None:
                return None
            t = go_t if side_of(request) == "go" else py_t
            if request["kind"] == "start":
                return {"ok": True, "workflow": {"actionKey": request["actionKey"], "stageKey": "s"}, "participantIds": []}
            return {"ok": True, "workflow": {**request["workflow"], "stageData": {"n": len(asked)}},
                    "operations": make(ids(t))}
        return run

    asked: list = []
    cases = [
        lambda i: [{"op": "data.set", "kind": "character", "id": i["Бран"], "path": ["hp"], "value": 5},
                   {"op": "data.set", "kind": "character", "id": i["Бран"], "path": ["state", "новое", "поле"], "value": [1, {"a": 2}]},
                   {"op": "data.add", "kind": "character", "id": i["Бран"], "path": ["hp"], "by": 2},
                   {"op": "data.add", "kind": "character", "id": i["Искра"], "path": ["нет", "счёт"], "by": -3},
                   {"op": "data.unset", "kind": "character", "id": i["Искра"], "path": ["нет"]},
                   {"op": "data.unset", "kind": "character", "id": i["Искра"], "path": ["пусто", "x"]}],
        lambda i: [{"op": "tags.add", "kind": "npc", "id": i["Волк"], "tags": ["ранен", "злой", "ранен"]},
                   {"op": "tags.remove", "kind": "npc", "id": i["Волк"], "tags": ["злой"]},
                   {"op": "data.set", "kind": "npc", "id": i["Волк"], "path": ["hp_current"], "value": 3},
                   {"op": "tags.set", "kind": "character", "id": i["Искра"], "tags": ["б", "а", "б"]}],
        lambda i: [{"op": "data.set", "kind": "scene", "id": i["Деревня"], "path": ["погода"], "value": "дождь"},
                   {"op": "data.add", "kind": "obstacle", "id": i["Ров"], "path": ["глубина"], "by": 3},
                   {"op": "tags.add", "kind": "obstacle", "id": i["Ров"], "tags": ["вода"]}],
        lambda i: [{"op": "chronicle.add", "line": {"kind": "свой", "text": "  Бран нашёл след  ", "subject_kind": "npc",
                                                    "subject_id": i["Волк"], "payload": {"x": 1}}},
                   {"op": "chronicle.add", "line": {"kind": "plugin:dw:xp", "payload": {"amount": 2}}}],
        lambda i: [{"op": "data.set", "kind": "character", "id": i["Бран"], "path": ["hp"], "value": 99},
                   {"op": "data.add", "kind": "character", "id": i["Бран"], "path": ["слово"], "by": 1}],
        lambda i: [{"op": "data.set", "kind": "character", "id": i["Бран"], "path": ["глубоко", "b"], "value": 5},
                   {"op": "data.add", "kind": "character", "id": i["Бран"], "path": ["глубоко", "b", "c"], "by": 1}],
        lambda i: [{"op": "data.set", "kind": "npc", "id": i["чужой"], "path": ["hp"], "value": 1}],
        lambda i: [{"op": "data.set", "kind": "npc", "id": str(uuid.uuid5(uuid.NAMESPACE_DNS, "нет")), "path": ["hp"], "value": 1}],
        lambda i: [{"op": "data.set", "kind": "npc", "id": "не-id", "path": ["hp"], "value": 1}],
        lambda i: [{"op": "data.set", "kind": "location", "id": i["Волк"], "path": ["hp"], "value": 1}],
        lambda i: [{"op": "data.set", "kind": "npc", "id": i["Волк"], "path": [], "value": 1}],
        lambda i: [{"op": "tags.add", "kind": "scene", "id": i["Деревня"], "tags": ["x"]}],
        lambda i: [{"op": "летать", "kind": "npc"}],
        lambda i: [{"kind": "npc"}],
        lambda i: [{"op": "data.set", "kind": "obstacle", "id": str(uuid.uuid5(uuid.NAMESPACE_DNS, "ров")), "path": ["a"], "value": 1}],
        lambda i: [{"op": "data.add", "kind": "character", "id": i["Бран"], "path": ["дробь"], "by": 1}],
        lambda i: [{"op": "data.set", "kind": "character", "id": i["Бран"], "path": ["hp"]}],
        lambda i: [{"op": "money.add", "id": i["Бран"], "currency": "нет", "amount": 1}],
        lambda i: [{"op": "data.set", "kind": "character", "id": i["Бран"], "path": ["hp"], "value": 7},
                   {"op": "item.remove", "id": i["Волк"]}],
    ]
    try:
        for n, make in enumerate(cases):
            answers = []
            for side in ("go", "py"):
                t, seat = sides[side]
                server.rules.answer = ops_for(make)
                conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
                try:
                    known = {r["id"] for r in await conn.fetch(
                        "SELECT body->>'id' AS id FROM session_action WHERE session_id = $1", uuid.UUID(t.session_id))}
                    await seat.act("run_scene_action", scene_id=t.village, action_key="свой")
                    action = next(r["id"] for r in await conn.fetch(
                        "SELECT body->>'id' AS id FROM session_action WHERE session_id = $1", uuid.UUID(t.session_id))
                        if r["id"] not in known)
                finally:
                    await conn.close()
                ack = await seat.ack(await seat.send("submit_action_step", action_id=action, input={}))
                answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
            assert answers[0] == answers[1], f"{n}: Go {answers[0]}, Python {answers[1]}"
    finally:
        await server.rules.recover()
    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    errors = [((a.get("lastError") or {}).get("issues") or [{}])[0].get("message") for a in go["actions"]]
    want = {0: None, 1: None, 2: None, 3: None, 4: "В поле слово не число", 5: "Поле глубоко.b — не объект",
            6: "Объекта npc чужой нет в этой игре", 8: "Неверный id не-id", 9: "Неизвестный вид объекта location",
            10: "Не указано поле в data", 11: "У сцен и контейнеров тегов нет", 12: "Неизвестная операция летать",
            13: "Неизвестная операция None"}
    assert {i: errors[i] for i in want} == want, errors
    assert errors[7].startswith("Объекта npc id") and errors[14].startswith("Объекта obstacle id"), errors
    assert go["rows"]["Бран"][0]["hp"] == 7 and go["rows"]["Волк"][1] == ["ранен"], go["rows"]
    for seat in (py_m,):
        await seat.close()


async def test_action_item_money_operations_like_python(server):
    """Предметы и деньги правил Go применяет сам: передать (в том числе часть стопки и в контейнер), убрать,
    завести, начислить и списать. Отказы — тем же текстом, что у Python, а отказ откатывает весь ход.
    Отданный и потраченный предмет уходит из сцен. Описанное неверно Go отдаёт Python."""
    go_t = await world.Table(server).gather(extras=True)
    await go_t.start()
    py_t = await world.Table(server).gather(extras=True)
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    sides = {"go": (go_t, go_t.m), "py": (py_t, py_m)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            t.village = await t.open_scene("Деревня")
            for hero in ("Бран", "Искра"):
                await t.m.act("move_character_to_scene", scene_id=t.village, character_id=t.hero(hero))
            t.things = {name: str(await conn.fetchval(
                "SELECT id FROM game_item WHERE scenario_id = $1 AND name = $2", uuid.UUID(t.launched_id), name))
                for name in ("Меч", "Лук", "Факел", "Сундук")}
            for name in ("Факел", "Сундук"):
                await t.m.act("make_element_public", scene_id=t.village, item_id=t.things[name], public=True)
            await t.settle()
            await conn.execute("UPDATE inventory_item SET qty = 3 WHERE item_id = $1", uuid.UUID(t.things["Меч"]))
            t.box = str(await conn.fetchval("SELECT id FROM inventory WHERE character_id = $1 AND is_default",
                                            uuid.UUID(t.hero("Бран"))))
    finally:
        await conn.close()

    def ids(t) -> dict:
        other = py_t if t is go_t else go_t
        return {"Бран": t.hero("Бран"), "Искра": t.hero("Искра"), "Волк": t.npc("Волк"), "Деревня": t.village,
                "сумка": t.box, **t.things, "чужой": other.things["Факел"]}

    def side_of(request) -> str | None:
        scene = (request.get("scene") or {}).get("id")
        return "go" if scene == go_t.village else "py" if scene == py_t.village else None

    def masked(t, value):
        text = json.dumps(value, ensure_ascii=False, sort_keys=True)
        for name, oid in ids(t).items():
            text = text.replace(oid, name)
        for old, new in {t.session_id: "сессия", str(t.gm.id): "мастер", t.launched_id: "сценарий"}.items():
            text = text.replace(old, new)
        seen: dict[str, str] = {}
        text = re.sub(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
                      lambda m: seen.setdefault(m.group(0), f"id{len(seen)}"), text)
        text = re.sub(r'"(game_time|datetime|scene_time)": "[^"]*"', r'"\1": "время"', text)
        return json.loads(text)

    async def state(t) -> dict:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            sid, scenario = uuid.UUID(t.session_id), uuid.UUID(t.launched_id)
            heroes = [uuid.UUID(t.hero("Бран")), uuid.UUID(t.hero("Искра"))]
            actions = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_action WHERE session_id = $1"
                " ORDER BY coalesce((body->>'_position')::int, 0)", sid)]
            scenes = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_scene WHERE session_id = $1 ORDER BY id", sid)]
            for sc in scenes:
                sc.pop("available_actions_by_role", None)
            items = sorted(json.dumps({**dict(r), "data": json.loads(r["data"] or "null"), "tags": json.loads(r["tags"] or "null")},
                                      ensure_ascii=False, sort_keys=True, default=str) for r in await conn.fetch(
                """SELECT gi.name, gi.description_for_players, gi.description_for_master, gi.data::text AS data,
                    gi.tags::text AS tags, gi.icon_url, gi.copied_from IS NOT NULL AS copied,
                    coalesce(pc.name, n.name) AS owner, inv.name AS box, inv.is_default, inv.scenario_id::text AS box_scenario,
                    ii.qty, ii.equipped, ii.stack_key IS NOT NULL AS stacked,
                    (SELECT count(*) FROM item_ownership o WHERE o.item_id = gi.id) AS owned
                FROM game_item gi LEFT JOIN inventory_item ii ON ii.item_id = gi.id
                LEFT JOIN inventory inv ON inv.id = ii.inventory_id
                LEFT JOIN player_character pc ON pc.id = inv.character_id LEFT JOIN npc n ON n.id = inv.npc_id
                WHERE gi.scenario_id = $1 OR inv.character_id = ANY($2)""", scenario, heroes))
            wallets = [{**dict(r), "data": json.loads(r["data"])} for r in await conn.fetch(
                """SELECT pc.name, w.data::text AS data, w.version FROM wallet w
                JOIN player_character pc ON pc.id = w.character_id WHERE pc.id = ANY($1) ORDER BY pc.name""", heroes)]
            entries = [dict(r) for r in await conn.fetch(
                """SELECT pc.name, e.currency_id, e.amount, e.kind, e.reason, e.created_by_user_id::text AS who,
                    e.counterparty_wallet_id IS NULL AS alone
                FROM wallet_entry e JOIN wallet w ON w.id = e.wallet_id JOIN player_character pc ON pc.id = w.character_id
                WHERE pc.id = ANY($1) ORDER BY e.created_at""", heroes)]
            journal = [dict(r) for r in await conn.fetch(
                """SELECT object_type, op, count(*) AS n FROM object_change WHERE object_type IN ('wallet', 'inventory')
                AND object_id IN (SELECT id FROM wallet WHERE character_id = ANY($1)
                    UNION SELECT id FROM inventory WHERE character_id = ANY($1)) GROUP BY 1, 2 ORDER BY 1, 2""", heroes)]
        finally:
            await conn.close()
        return masked(t, {"actions": actions, "scenes": scenes, "items": [json.loads(i) for i in items],
                          "wallets": wallets, "entries": entries, "journal": journal})

    def ops_for(make):
        def run(request):
            if side_of(request) is None:
                return None
            t = go_t if side_of(request) == "go" else py_t
            if request["kind"] == "start":
                return {"ok": True, "workflow": {"actionKey": request["actionKey"], "stageKey": "s"}, "participantIds": []}
            return {"ok": True, "workflow": {**request["workflow"], "stageData": {}}, "operations": make(ids(t))}
        return run

    def move(item, kind, to, **extra):
        return {"op": "item.move", "id": item, "to": {"kind": kind, "id": to}, **extra}

    def money(hero, amount, currency="coin", **extra):
        return {"op": "money.add", "id": hero, "currency": currency, "amount": amount, **extra}

    nowhere = str(uuid.uuid5(uuid.NAMESPACE_DNS, "нет предмета"))
    cases = [
        lambda i: [money(i["Бран"], 5, reason="награда"), money(i["Бран"], 2, "bar")],
        lambda i: [money(i["Бран"], -2)],
        lambda i: [money(i["Бран"], -10)],
        lambda i: [money(i["Бран"], 0)],
        lambda i: [money(i["Бран"], 1, "нет")],
        lambda i: [money(i["Волк"], 1)],
        lambda i: [money(i["Бран"], None)],
        lambda i: [move(i["Меч"], "character", i["Искра"], qty=1)],
        lambda i: [move(i["Факел"], "character", i["Бран"])],
        lambda i: [move(i["Лук"], "character", i["Бран"])],
        lambda i: [move(i["Меч"], "character", i["Искра"], qty=5)],
        lambda i: [move(i["Меч"], "item", i["Сундук"])],
        lambda i: [move(i["Меч"], "location", i["Деревня"])],
        lambda i: [move(i["Меч"], "character", "не-id")],
        lambda i: [move(nowhere, "character", "не-id")],
        lambda i: [move(i["чужой"], "character", i["Бран"])],
        lambda i: [move(i["Меч"], "npc", i["Волк"])],
        lambda i: [{"op": "item.remove", "id": i["Сундук"], "qty": 0}],
        lambda i: [{"op": "item.remove", "id": i["Меч"], "qty": 5}],
        lambda i: [{"op": "item.remove", "id": i["Меч"], "qty": 1}],
        lambda i: [{"op": "item.remove", "id": i["Сундук"]}],
        lambda i: [{"op": "item.add", "to": {"kind": "character", "id": i["Искра"]},
                    "item": {"name": "Зелье", "description": "лечит", "data": {"heal": 2}, "tags": ["лут"], "qty": 2}},
                   {"op": "item.add", "to": {"kind": "npc", "id": i["Волк"]}, "item": {"name": "Клык"}}],
        lambda i: [{"op": "item.add", "to": {"kind": "location", "id": i["Деревня"]}, "item": {"name": "Камень"}}],
        lambda i: [money(i["Искра"], 3), move(i["Лук"], "character", i["Искра"]),
                   {"op": "item.remove", "id": nowhere}],
        lambda i: [{"op": "item.add", "to": {"kind": "character", "id": i["Искра"]}, "item": {"description": "без имени"}}],
        lambda i: [move(i["Лук"], "character", i["Искра"], qty="2")],
        lambda i: [{"op": "item.remove", "id": "не-id"}, {"op": "item.remove"}],
    ]

    async def begin(t, seat) -> str:
        """Новый ход «свой» в деревне: его id."""
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            query = "SELECT body->>'id' AS id FROM session_action WHERE session_id = $1"
            known = {r["id"] for r in await conn.fetch(query, uuid.UUID(t.session_id))}
            await seat.act("run_scene_action", scene_id=t.village, action_key="свой")
            return next(r["id"] for r in await conn.fetch(query, uuid.UUID(t.session_id)) if r["id"] not in known)
        finally:
            await conn.close()

    handed: set[int] = set()
    try:
        for n, make in enumerate(cases):
            answers = []
            for side in ("go", "py"):
                t, seat = sides[side]
                server.rules.answer = ops_for(make)
                action = await begin(t, seat)
                mark = server.log_path.stat().st_size
                ack = await seat.ack(await seat.send("submit_action_step", action_id=action, input={}))
                answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
                if side == "go":
                    text = server.log_path.read_bytes()[mark:].decode(errors="replace")
                    gave = any("действие отдано Python" in line and t.session_id in line for line in text.splitlines())
                    assert gave == (n in handed), f"{n}: Go {'отдал' if gave else 'взял'} шаг"
            assert answers[0] == answers[1], f"{n}: Go {answers[0]}, Python {answers[1]}"
            await go_t.settle()
    finally:
        await server.rules.recover()
    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    errors = [((a.get("lastError") or {}).get("issues") or [{}])[0].get("message") for a in go["actions"]]
    want = {0: None, 1: None, 2: "Не хватает: есть 3", 3: "Сумма не может быть нулевой", 4: "Неизвестная валюта: нет",
            5: "Объекта character Волк нет в этой игре", 6: "Сумма не может быть нулевой", 7: None, 8: None, 9: None,
            10: "В стопке 2, перенести 5 нельзя", 11: "Предмет можно отдать персонажу, NPC или в контейнер",
            12: "Неизвестный вид объекта location", 13: "Неверный id не-id",
            15: "Объекта item чужой нет в этой игре", 16: None, 17: "«Сундук»: есть 1, убрать 0 нельзя",
            18: "«Меч»: есть 2, убрать 5 нельзя", 19: None, 20: None, 21: None,
            22: "Неизвестный вид объекта location", 25: "В стопке 1, перенести 2 нельзя", 26: "Неверный id не-id"}
    assert {i: errors[i] for i in want} == want, errors
    assert errors[14].startswith("Объекта item id") and errors[23].startswith("Объекта item id"), errors
    assert errors[24].startswith("Операция item.add описана неверно"), errors
    held = {(i["name"], i["owner"], i["qty"]) for i in go["items"]}
    assert {("Меч", "Искра", 1), ("Меч", "Волк", 1), ("Факел", "Бран", 1), ("Лук", "Бран", 1),
            ("Зелье", "Искра", 2), ("Клык", "Волк", 1)} <= held, held
    assert not any(i["name"] == "Сундук" for i in go["items"]), go["items"]
    potion = next(i for i in go["items"] if i["name"] == "Зелье")
    assert potion["description_for_players"] == potion["description_for_master"] == "лечит", potion
    assert potion["data"] == {"heal": 2} and potion["tags"] == ["лут"], potion
    village = next(s for s in go["scenes"] if s["id"] == "Деревня")
    assert not (village["public"]["item_ids"] or village["private"]["item_ids"]), village
    assert go["wallets"][0]["data"]["balances"] == {"coin": 3, "bar": 2}, go["wallets"]
    assert [e["amount"] for e in go["entries"]] == [5, 2, -2], go["entries"]

    # Нарочно иначе: у Python строка контейнера не запирается (FOR UPDATE и жадная связь через внешнее соединение),
    # и любая операция над контейнером роняет ход. Go кладёт предмет в сумку и правит её данные.
    async def box_step(side: str) -> dict:
        t, seat = sides[side]
        server.rules.answer = ops_for(lambda i: [
            {"op": "data.set", "kind": "container", "id": i["сумка"], "path": ["метка"], "value": 1},
            move(i["Меч"], "container", i["сумка"])])
        action = await begin(t, seat)
        ack = await seat.ack(await seat.send("submit_action_step", action_id=action, input={}))
        return {k: ack[k] for k in ("ok", "failed")}
    try:
        assert await box_step("go") == {"ok": True, "failed": False}
        assert await box_step("py") == {"ok": False, "failed": True}
    finally:
        await server.rules.recover()
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        box = await conn.fetchrow("SELECT data::text AS data, character_id FROM inventory WHERE id = $1", uuid.UUID(go_t.box))
        sword = await conn.fetchval("SELECT inventory_id FROM inventory_item WHERE item_id = $1", uuid.UUID(go_t.things["Меч"]))
    finally:
        await conn.close()
    assert json.loads(box["data"]) == {"метка": 1} and str(sword) == go_t.box, (box, sword)
    await py_m.close()


async def test_prepared_seeds_in_turn_like_python(server):
    """Заготовленные жесты в шаге хода забирает Go: стадия по ходу и мастеру шагов, пустые слоты по порядку
    JSON, уже сделанный бросок, пустой запас. Если шаг не принят (отказ правил, правила молчат, отказ операции)
    или ушёл Python, жесты возвращаются в начало запаса."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, go_t.a), "py": (py_t, py_a)}
    images = ["data:image/png;base64," + base64.b64encode(b"\x89PNG" + bytes([65 + n]) * (40 + n)).decode()
              for n in range(9)]
    names = {image: f"жест{n}" for n, image in enumerate(images)}
    for n, image in enumerate(images):
        raw = base64.b64decode(image.split(",", 1)[1])
        for digest in (hashlib.sha256(image.encode()).hexdigest(), hashlib.sha256(raw).hexdigest()):
            names["image:" + digest] = f"жест{n}"
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            t.village = await t.open_scene("Деревня")
            for hero in ("Бран", "Искра"):
                await t.m.act("move_character_to_scene", scene_id=t.village, character_id=t.hero(hero))
            await t.settle()
            for n, image in enumerate(images):
                await conn.execute(
                    "INSERT INTO prepared_roll_seed (id, player_id, position, image) SELECT $1, id, $2, $3 FROM player"
                    " WHERE game_session_id = $4 AND user_id = $5", uuid.uuid4(), n, image, uuid.UUID(t.session_id), t.p1.id)
    finally:
        await conn.close()
    labels = {"go": {}, "py": {}}
    asked = {"go": [], "py": []}

    def side_of(request) -> str | None:
        scene = (request.get("scene") or {}).get("id")
        return "go" if scene == go_t.village else "py" if scene == py_t.village else None

    def masked(t, value):
        side = "go" if t is go_t else "py"
        text = json.dumps(value, ensure_ascii=False, sort_keys=True)
        for image, name in names.items():
            text = text.replace(image, name)
        known = {t.session_id: "сессия", t.village: "Деревня", str(t.gm.id): "мастер", str(t.p1.id): "a",
                 str(t.p2.id): "b", t.hero("Бран"): "Бран", t.hero("Искра"): "Искра", t.npc("Волк"): "Волк",
                 t.launched_id: "сценарий"}
        known.update({v: k for k, v in labels[side].items()})
        for old, new in known.items():
            text = text.replace(old, new)
        for person, label in ((t.gm, "Мастер"), (t.p1, "Первый"), (t.p2, "Вторая")):
            text = text.replace(person.name, label)
        seen: dict[str, str] = {}
        text = re.sub(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
                      lambda m: seen.setdefault(m.group(0), f"id{len(seen)}"), text)
        text = re.sub(r'"(dt|created_at|changed_at|game_time|datetime)": "[^"]*"', r'"\1": "время"', text)
        return json.loads(text)

    async def state(t) -> dict:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            sid = uuid.UUID(t.session_id)
            actions = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_action WHERE session_id = $1"
                " ORDER BY coalesce((body->>'_position')::int, 0)", sid)]
            stock = [r["image"] for r in await conn.fetch(
                """SELECT s.image FROM prepared_roll_seed s JOIN player p ON p.id = s.player_id
                WHERE p.game_session_id = $1 AND p.user_id = $2 ORDER BY s.position, s.created_at, s.id""", sid, t.p1.id)]
            positions = [r["position"] for r in await conn.fetch(
                """SELECT s.position FROM prepared_roll_seed s JOIN player p ON p.id = s.player_id
                WHERE p.game_session_id = $1 AND p.user_id = $2 ORDER BY s.position""", sid, t.p1.id)]
            gestures = await conn.fetchval("SELECT count(*) FROM roll_gesture WHERE session_id = $1", sid)
        finally:
            await conn.close()
        return masked(t, {"actions": actions, "stock": stock, "positions": positions, "gestures": gestures})

    def rules(start: dict, step=None):
        def run(request):
            side = side_of(request)
            if side is None:
                return None
            asked[side].append(masked(go_t if side == "go" else py_t, request))
            if request["kind"] == "start":
                return {"ok": True, "workflow": {"actionKey": request["actionKey"], **start}, "participantIds": []}
            done = dict(step(request) if step else {})
            done.setdefault("ok", True)
            done.setdefault("workflow", request["workflow"])
            return done
        return run

    def refusing(_request):
        return {"ok": False, "issues": [{"path": "", "message": "нельзя", "level": "error"}]}

    def failing_op(_request):
        return {"operations": [{"op": "item.remove", "id": str(uuid.uuid5(uuid.NAMESPACE_DNS, "нет"))}]}

    def broken(_request):
        return {"operations": [{"op": "item.remove"}]}

    def own_line(request):
        own = str(uuid.uuid5(uuid.NAMESPACE_DNS, f"строка-{side_of(request)}"))
        return {"logEvents": [{"log_type": "action_text", "text": "свой id", "id": own}]}

    damage = {"stageKey": "perform_move.damage_roll"}
    terrify = {"stageKey": "gumshoe.terrify.roll"}
    manifest = {"stageKey": "свой", "stageData": {"wizard": {"currentKey": "perform_move.change_manifest"}}}
    initiative = {"stageKey": "initiative.roll"}
    rolled = {"stageKey": "perform_move.roll", "context": {"entry": {"roll": {"dice": [1, 2]}}}}
    attack = {"stageKey": "свой", "stageData": {"wizard": {"currentKey": "gumshoe.attack.roll"}}}
    free = {"stageKey": "common.free_dice_roll.roll"}
    use = {"usePreparedSeed": True}
    # (что, ход, вход, правила): «start» начинает ход. Отдать Python Go должен только отмеченные шаги.
    steps = [
        ("start", "D", None, rules(damage)),
        ("submit_action_step", "D", {**use, "rollsById": {"z": {"committed": True}, "a": {"committed": True, "roll_seed": "есть"},
                                                          "m": {"committed": 1}, "q": {"committed": False}, "s": "строка"}},
         rules(damage)),
        ("start", "T", None, rules(terrify)),
        ("submit_action_step", "T", {**use, "seeds": {"b": "", "a": None, "c": "x", "d": 0}}, rules(terrify, refusing)),
        ("submit_action_step", "T", {**use, "seeds": {"b": "", "a": None}}, "down"),
        ("patch_action_step", "T", {**use, "seeds": {"b": "", "a": None}}, rules(terrify, refusing)),
        ("patch_action_step", "T", {**use, "seeds": {"b": "", "a": None}}, rules(terrify)),
        ("start", "M", None, rules(manifest)),
        ("submit_action_step", "M", {**use, "_stageKey": "другая", "commit_roll": {"id": "r0"}}, rules(manifest)),
        ("submit_action_step", "M", {**use, "_stageKey": "perform_move.change_manifest", "commit_roll": {"id": "r1"}},
         rules(manifest)),
        ("submit_action_step", "M", {**use, "commit_roll": {"id": "", "roll_seed": ""}}, rules(manifest)),
        ("start", "I", None, rules(initiative)),
        ("submit_action_step", "I", {**use, "op": "wait"}, rules(initiative)),
        ("submit_action_step", "I", {**use, "op": "roll", "roll_seed": ""}, rules(initiative)),
        ("start", "R", None, rules(rolled)),
        ("submit_action_step", "R", {**use}, rules(rolled)),
        ("start", "A", None, rules(attack)),
        ("submit_action_step", "A", {**use, "canvas_seed": "своё"}, rules(attack)),
        ("submit_action_step", "A", {**use}, rules(attack, failing_op)),
        ("submit_action_step", "A", {**use, "_stageKey": 5}, rules(attack)),
        ("submit_action_step", "A", {**use}, rules(attack, broken)),
        ("patch_action_step", "T", {**use, "seeds": {"b": ""}}, rules(terrify, own_line)),
        ("start", "F", None, rules(free)),
        ("submit_action_step", "F", {"usePreparedSeed": 0, "x": 1}, rules(free)),
        ("submit_action_step", "F", {**use}, rules(free)),
        ("submit_action_step", "F", {**use}, rules(free)),
        ("submit_action_step", "F", {**use}, rules(free)),
    ]
    handed: set[int] = set()  # шаги, которые Go отдал бы Python: таких не осталось
    try:
        for n, (kind, label, data, answer) in enumerate(steps):
            answers, stocks = [], []
            for side in ("go", "py"):
                t, seat = sides[side]
                server.rules.down = answer == "down"
                server.rules.answer = rules({}) if answer == "down" else answer
                conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
                try:
                    query = "SELECT body->>'id' AS id FROM session_action WHERE session_id = $1"
                    if kind == "start":
                        known = {r["id"] for r in await conn.fetch(query, uuid.UUID(t.session_id))}
                        ack = await seat.ack(await seat.send("run_scene_action", scene_id=t.village,
                                                             action_key="common.free_dice_roll"))
                        labels[side][label] = next((r["id"] for r in await conn.fetch(query, uuid.UUID(t.session_id))
                                                    if r["id"] not in known), None)
                        assert labels[side][label], f"{n} {side}: ход не начат, {ack}"
                    else:
                        mark = server.log_path.stat().st_size
                        ack = await seat.ack(await seat.send(kind, action_id=labels[side][label], input=data))
                        if side == "go":
                            text = server.log_path.read_bytes()[mark:].decode(errors="replace")
                            gave = any("действие отдано Python" in line and t.session_id in line
                                       for line in text.splitlines())
                            assert gave == (n in handed), f"{n}: Go {'отдал' if gave else 'взял'} шаг"
                finally:
                    await conn.close()
                answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
                stocks.append((await state(t))["stock"])
            assert answers[0] == answers[1], f"{n}: Go {answers[0]}, Python {answers[1]}"
            assert stocks[0] == stocks[1], f"{n}: запас Go {stocks[0]}, Python {stocks[1]}"
    finally:
        await server.rules.recover()

    def once(requests: list) -> list:
        return [r for i, r in enumerate(requests) if i == 0 or r != requests[i - 1]]

    assert once(asked["go"]) == once(asked["py"]), differ(once(asked["go"]), once(asked["py"]))
    go, py = await state(go_t), await state(py_t)
    assert go == py, differ(go, py)
    inputs = [r["input"] for r in once(asked["go"]) if r["kind"] != "start"]
    assert inputs[0]["rollsById"]["z"]["roll_seed"] == "жест0" and inputs[0]["rollsById"]["m"]["roll_seed"] == "жест1", inputs[0]
    assert "roll_seed" not in inputs[0]["rollsById"]["q"] and "usePreparedSeed" not in inputs[0], inputs[0]
    assert inputs[1]["seeds"] == {"b": "жест2", "a": "жест3", "c": "x", "d": "жест4"}, inputs[1]
    assert go["stock"] == [f"жест{n}" for n in range(9 - len(go["stock"]), 9)], go["stock"]
    await py_a.close()


@pytest.mark.skipif(stand.NO_PYTHON, reason="сверка Go с Python внутри одного сокета: без Python её нет")
async def test_session_shell_sent_by_go(server):
    """Оболочку session_init и пакеты session_update клиенту собирает Go: Python по-прежнему шлёт свои,
    но до клиента доходят сообщения Go, а сверка с Python идёт в журнал (sent=go)."""
    t = await world.Table(server).gather()
    await t.start()
    mark = server.log_path.stat().st_size
    seats = {"мастер": await t.gm.sit(t.session_id, "master"), "игрок": await t.p1.sit(t.session_id, "player")}
    await seats["мастер"].act("master_set_player_color", player_id=seats["мастер"].init["players"][0]["id"],
                              color="#00ff00")
    for _ in range(100):
        if all(any('"msg_type":"session_update"' in r for r in seat.shell_raw) for seat in seats.values()):
            break
        await asyncio.sleep(0.05)
    for who, seat in seats.items():
        kinds = [json.loads(r)["msg_type"] for r in seat.shell_raw]
        assert kinds[0] == "session_init" and "session_update" in kinds, (who, kinds)
    sent = sum(len(seat.shell_raw) for seat in seats.values())
    lines: list[str] = []
    for _ in range(60):
        text = server.log_path.read_bytes()[mark:].decode(errors="replace")
        lines = [line for line in text.splitlines() if t.session_id in line and ("session_init:" in line
                                                                                  or "session_update:" in line)]
        if len(lines) >= sent:
            break
        await asyncio.sleep(0.1)
    assert len(lines) >= sent and all("sent=go" in line and "Go совпал с Python" in line for line in lines), lines

    # Python держит снимок сценария в памяти, Go читает базу: имя, сменённое мимо ядра, видно только у Go.
    # Значит, клиент получил оболочку Go. Расхождение со снимком Python тут ожидаемо.
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute("UPDATE scenario SET name = 'Тракт мимо ядра' WHERE id = $1", uuid.UUID(t.launched_id))
    finally:
        await conn.close()
    late = await t.p2.sit(t.session_id, "player")
    direct = await stand.Seat(t.gm, t.session_id, "master", python=True).open()
    assert direct.init["session"]["name"] != "Тракт мимо ядра", direct.init["session"]
    assert late.init["session"]["name"] == "Тракт мимо ядра", late.init["session"]
    for seat in (*seats.values(), late, direct):
        await seat.close()


async def test_session_finish_answers_like_python(server):
    """Конец игры ведёт Go: итог персонажа в строке игрока, заявка на ту же строку с историей игр, персонаж
    и цвет на следующий подход, перенос кампании, мир запущенного сценария без игроков. Отказы — как у Python."""
    from stand import eventually
    import redis.asyncio as aioredis
    table = await world.Table(server).gather(extras=True)
    twin, guest = Twin(table.gm), Twin(table.p1)
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    sockets: list = []
    try:
        await conn.execute("UPDATE scenario SET scenario_starts_at = '2020-01-01T10:00:00Z' WHERE id = $1", uuid.UUID(table.prep.id))
        final = (await table.gm.post("/scenarios", {"name": "Финал", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        body = {"name": "Сага", "scenarios": [{"scenario_id": table.prep.id, "order_num": 1},
                                             {"scenario_id": final, "order_num": 2}]}
        ours = (await table.gm.post("/campaigns", body))["id"]
        theirs = (await table.gm.post("/campaigns", body))["id"]
        a, sa = await ready_lobby(table)
        b, sb = await ready_lobby(table)
        sockets += sa + sb
        go = await table.gm.http.post(f"/campaigns/{ours}/start-session", json={"lobby_id": a})
        py = await twin.py.post(f"/campaigns/{theirs}/start-session", json={"lobby_id": b})
        assert go.status_code == py.status_code == 200, (go.text, py.text)
        gs, ps = go.json()["session_id"], py.json()["session_id"]
        sides = {gs: ours, ps: theirs}

        async def launched_of(session: str) -> str:
            return str(await conn.fetchval("SELECT launched_scenario_id FROM game_session WHERE id = $1", uuid.UUID(session)))

        async def copy_of(session: str, hero: str) -> uuid.UUID:
            return await conn.fetchval("""SELECT pc.id FROM player_character pc JOIN character_scenario cs
                ON cs.character_id = pc.id WHERE cs.scenario_id = $1 AND pc.source_entity_id = $2""",
                uuid.UUID(await launched_of(session)), uuid.UUID(table.prep.heroes[hero]))

        # Сокеты открыты заранее: Python уже держит снимок сценария обеих игр.
        seats = {gs: await table.p1.sit(gs, "player"),
                 ps: await stand.Seat(table.p1, ps, "player", python=True).open()}
        sockets += list(seats.values())
        masters = {gs: await table.gm.sit(gs, "master"),
                   ps: await stand.Seat(table.gm, ps, "master", python=True).open()}
        sockets += list(masters.values())

        # Итог отличается от заготовки; у Искры уже есть заявка со своей историей, у Брана — нет.
        # Цвет игрока в мире стола свой, Волк в перенос кампании не едет.
        for session in (gs, ps):
            bran, iskra = await copy_of(session, "Бран"), await copy_of(session, "Искра")
            await conn.execute("""UPDATE player_character SET data = jsonb_set(coalesce(data, '{}')::jsonb, '{hp}', '3')::json,
                short_desc = 'ранен' WHERE id = $1""", bran)
            await conn.execute("""INSERT INTO character_application (id, user_id, rule_id_str, name, status, created_at,
                    updated_at, data, player_character_id)
                VALUES ($1, $2, 'dungeon_world', 'Старая', 'approved', now(), now(),
                    '{"старое": 1, "_history": [{"kind": "manual", "n": 1}]}', $3)""",
                uuid.uuid4(), uuid.UUID(table.p2.id), iskra)
            await conn.execute("""UPDATE npc SET tags = '["campaign_skip"]' WHERE scenario_id = $1 AND name = 'Волк'""",
                               uuid.UUID(await launched_of(session)))
            signal = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
            try:
                await signal.execute_command("JSON.SET", f"launched:{await launched_of(session)}", "$.players[*].color",
                                             '"#123456"')
                # Строки правим мимо ядра. Python сбрасывает снимок по тому же сигналу, что шлёт Go, но только у своей
                # игры: отдай Go финиш Python, тот взял бы прежнего Брана.
                if session == ps:
                    await signal.publish("core:scenario_changed", json.dumps(
                        {"scenario_id": await launched_of(session), "fields": ["characters", "npcs"], "deleted_id": None}))
            finally:
                await signal.aclose()


        # Отказы — на живой игре Go, ничего не меняя.
        unknown = str(uuid.uuid4())
        for what, (client, method, path, sent) in {
            "игрок": (guest, "POST", f"/session/{gs}/finish", {"forced": False}),
            "нет": (twin, "POST", f"/session/{unknown}/finish", {"forced": False}),
            "не bool": (twin, "POST", f"/session/{gs}/finish", {"forced": "может"}),
            "не объект": (twin, "POST", f"/session/{gs}/finish", [1]),
            "не id": (twin, "POST", "/session/abc/finish", {}),
            "удалить: игрок": (guest, "DELETE", f"/session/{gs}", None),
            "удалить: нет": (twin, "DELETE", f"/session/{unknown}", None),
            "удалить: не id": (twin, "DELETE", "/session/abc", None),
        }.items():
            kwargs = {} if sent is None else {"json": sent}
            go, py = await client.both(method, path, **kwargs)
            if "json" not in go.headers.get("content-type", "") or "json" not in py.headers.get("content-type", ""):
                assert (go.status_code, go.text) == (py.status_code, py.text), (what, go.text, py.text)
                continue
            same(go, py, what)
        go = await table.gm.http.post(f"/session/{gs}/finish")
        py = await twin.py.post(f"/session/{gs}/finish")
        same(go, py, "без тела")

        async def state(session: str) -> dict:
            s = uuid.UUID(session)
            launched = await launched_of(session)
            base = await game_state(conn, session, {sides[session]: "CAMPAIGN"})
            players = [dict(r) for r in await conn.fetch("""SELECT user_id::text, color,
                    finished_with_character_data::text AS result FROM player WHERE game_session_id = $1 ORDER BY user_id""", s)]
            for p in players:
                p["result"] = json.loads(p["result"]) if p["result"] else None
            apps = [dict(r) for r in await conn.fetch("""SELECT a.user_id::text, a.rule_id_str, a.name, a.status::text,
                    a.source_kind, a.source_session_id::text, a.source_player_id::text, a.is_result_snapshot,
                    a.data::text, a.tags::text, a.short_desc, a.story, a.icon_url, a.img_url, a.player_character_id::text,
                    a.updated_at > a.created_at AS touched
                FROM character_application a JOIN character_scenario cs ON cs.character_id = a.player_character_id
                WHERE cs.scenario_id = $1 ORDER BY a.user_id""", uuid.UUID(launched))]
            for x in apps:
                x["data"], x["tags"] = json.loads(x["data"] or "null"), json.loads(x["tags"] or "null")
            remembered = [dict(r) for r in await conn.fetch("""SELECT user_id::text, character_id::text, color
                FROM launched_scenario_player WHERE launched_scenario_id = $1 ORDER BY user_id""", uuid.UUID(launched))]
            bound = [dict(r) for r in await conn.fetch("""SELECT pc.source_entity_id::text, pc.bound_user_id::text
                FROM player_character pc JOIN character_scenario cs ON cs.character_id = pc.id
                WHERE cs.scenario_id = $1 ORDER BY pc.source_entity_id""", uuid.UUID(launched))]
            camp = dict(await conn.fetchrow("""SELECT current_step_index, carryover_state::text AS carry FROM campaign
                WHERE id = $1""", uuid.UUID(sides[session])))
            camp["carry"] = json.loads(camp["carry"] or "null")
            text = json.dumps({"players": players, "apps": apps, "remembered": remembered, "bound": bound,
                               "campaign": camp}, ensure_ascii=False, sort_keys=True)
            for old, new in {session: "SESSION", launched: "LAUNCHED", sides[session]: "CAMPAIGN"}.items():
                text = text.replace(old, new)
            for r in await conn.fetch("SELECT id::text FROM player WHERE game_session_id = $1", s):
                text = text.replace(r["id"], "PLAYER")
            people = {table.gm.id, table.p1.id, table.p2.id, table.prep.id, *table.prep.heroes.values()}
            seen: dict[str, str] = {}
            text = re.sub(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}",
                          lambda m: m.group(0) if m.group(0) in people else seen.setdefault(m.group(0), f"id{len(seen)}"), text)
            return {**base, **json.loads(text)}

        go = await table.gm.http.post(f"/session/{gs}/finish", json={"forced": False})
        py = await twin.py.post(f"/session/{ps}/finish", json={"forced": False})
        assert go.status_code == py.status_code == 200, (go.text, py.text)
        go_body = json.loads(go.text.replace(ours, "CAMPAIGN"))
        py_body = json.loads(py.text.replace(theirs, "CAMPAIGN"))
        assert go_body == py_body, differ(go_body, py_body)
        assert go_body["campaign"]["has_next"] and go_body["campaign"]["next_step_index"] == 1, go_body

        # Игрок узнаёт о конце сразу.
        for session, seat in seats.items():
            await eventually(lambda s=seat: s.refused, what="конец игры у игрока")
        go_msg, py_msg = [{**seats[x].refused, "session_id": "SESSION"} for x in (gs, ps)]
        assert seats[gs].refused["session_id"] == gs and go_msg == py_msg, (go_msg, py_msg)
        await asyncio.sleep(0.5)
        assert [masters[x].refused for x in (gs, ps)] == [None, None], "мастер идёт по ответу, его сокет не закрывают"

        mine, ref = await state(gs), await state(ps)
        assert mine == ref, f"после финиша:\n{differ(mine, ref)}"
        assert mine["game"]["is_active"] is False and mine["game"]["status"] == "finished_ok", mine["game"]
        assert mine["runtime"]["players"] == [] and mine["runtime"]["approach_session_id"] is None, mine["runtime"]
        assert all(p["result"] for p in mine["players"]), mine["players"]
        iskra = next(x for x in mine["apps"] if x["user_id"] == table.p2.id)
        assert [h["kind"] for h in iskra["data"]["_history"]] == ["manual", "session_result"], iskra
        assert len(mine["apps"]) == 2 and all(x["source_kind"] == "session_result" for x in mine["apps"]), mine["apps"]
        assert mine["campaign"]["current_step_index"] == 1 and mine["campaign"]["carry"]["characters_by_user"], mine["campaign"]
        assert "Волк" not in {n["name"] for n in mine["campaign"]["carry"]["npcs"]}, mine["campaign"]["carry"]["npcs"]
        assert {p["color"] for p in mine["remembered"]} == {"#123456"}, mine["remembered"]
        assert {p["result"]["short_desc"] for p in mine["players"] if p["user_id"] == table.p1.id} == {"ранен"}
        # Финиш провёл сам Go: заявка Брана и конец игры — одна транзакция, одно now(). У Python это два момента.
        stamps = """SELECT a.created_at = g.finished_at FROM character_application a JOIN game_session g
            ON g.id = a.source_session_id WHERE g.id = $1 AND a.user_id = $2"""
        assert await conn.fetchval(stamps, uuid.UUID(gs), uuid.UUID(table.p1.id)) is True
        assert await conn.fetchval(stamps, uuid.UUID(ps), uuid.UUID(table.p1.id)) is False

        # Повторный финиш закрытой игры — тот же ответ.
        go = await table.gm.http.post(f"/session/{gs}/finish", json={"forced": True})
        py = await twin.py.post(f"/session/{ps}/finish", json={"forced": True})
        same(go, py, "второй финиш")
        assert await state(gs) == await state(ps)

        # Прерванная игра на свежей копии: без итогов и переноса, копия закрыта, мир стёрт.
        c, sc = await ready_lobby(table, name="Прервём")
        d, sd = await ready_lobby(table, name="Прервём")
        sockets += sc + sd
        await sc[0].send("start_session")
        await eventually(lambda: sc[0].session_id or sc[0].errors, timeout=20, what="старт через Go")
        assert sc[0].session_id, sc[0].errors
        gi, pi = sc[0].session_id, (await python_start(twin, d))["message"]["session_id"]
        go = await table.gm.http.post(f"/session/{gi}/finish", json={"forced": True, "close_launched_scenario": True})
        py = await twin.py.post(f"/session/{pi}/finish", json={"forced": True, "close_launched_scenario": True})
        same(go, py, "прервать и закрыть копию")
        for session in (gi, pi):
            sides[session] = ours
        mine, ref = await state(gi), await state(pi)
        mine.pop("campaign"), ref.pop("campaign")
        assert mine == ref, f"прервано:\n{differ(mine, ref)}"
        assert mine["game"]["status"] == "finished_forced" and mine["runtime"] is None, mine
        assert all(p["result"] for p in mine["players"]), mine
        closed = [r["lifecycle_status"] for r in await conn.fetch(
            "SELECT lifecycle_status FROM scenario WHERE id = ANY($1::uuid[])",
            [uuid.UUID(await launched_of(x)) for x in (gi, pi)])]
        assert closed == ["closed", "closed"], closed

        # Удалить: рабочие строки стола и мир. Строка игры остаётся.
        e, se = await ready_lobby(table, name="Удалим")
        f, sf = await ready_lobby(table, name="Удалим")
        sockets += se + sf
        await se[0].send("start_session")
        await eventually(lambda: se[0].session_id or se[0].errors, timeout=20, what="старт через Go")
        gd, pd = se[0].session_id, (await python_start(twin, f))["message"]["session_id"]
        for session in (gd, pd):
            master = await table.gm.sit(session, "master")
            sockets.append(master)
            await master.act("add_scene", location_id=next(b["id"] for b in master.all("location")))
            await eventually(lambda s=master: s.all("scene"), what="сцена у мастера")
        # Сигнал Python о сцене должен дойти до удаления: иначе он ищет мир, которого уже нет.
        await asyncio.sleep(1)
        go = await table.gm.http.delete(f"/session/{gd}")
        py = await twin.py.delete(f"/session/{pd}")
        same(go, py, "удалить")
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            for session in (gd, pd):
                assert await conn.fetchval("SELECT count(*) FROM session_scene WHERE session_id = $1", uuid.UUID(session)) == 0
                assert await conn.fetchval("SELECT is_active FROM game_session WHERE id = $1", uuid.UUID(session)) is True
                assert not await client.exists(f"launched:{await launched_of(session)}")
        finally:
            await client.aclose()
        go, py = await twin.both("DELETE", f"/session/{gd}")
        same(go, py, "удалить снова")
    finally:
        for socket in sockets:
            await socket.close()
        await conn.close()
        await twin.close()
        await guest.close()
        await table.close()


async def test_table_state_answers_like_python(server):
    """Что с комнатами сервиса стола, отвечает Go: игра открыта или закрыта и что в ней играет, лобби стало
    игрой или показывает комнату, музыка переходит в комнату и обратно. Ответ — как у Python."""
    from stand import eventually
    from test_auth import service_token
    import redis.asyncio as aioredis
    table = await world.Table(server).gather(extras=True)
    chorus = (await table.gm.http.post("/audio/presets", json={"audio_track_id": table.prep.track, "name": "Припев",
                                                               "start_sec": 10, "end_sec": 20, "loop": True, "volume": 0.5})).json()
    await table.start()
    bridge = await service_token(server, "table-bridge", "dev-table-bridge")
    go_http = httpx.AsyncClient(base_url=server.http, headers=bridge, timeout=30)
    py_http = httpx.AsyncClient(base_url=f"http://127.0.0.1:{server.python_port}", headers=bridge, timeout=30)
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    sockets: list = []
    try:
        m, sid = table.m, table.session_id
        ack = await m.ack(await m.send("audio_command_enqueue_track", audio_track_id=table.prep.track,
                                       preset_id=chorus["id"]))
        assert ack.get("ok"), ack
        await eventually(lambda: m.init["audio_player"]["playing"], what="музыка играет")
        ack = await m.ack(await m.send("audio_command_set_volume", volume=0.8))
        assert ack.get("ok"), ack
        lobby = (await table.gm.post("/lobby", {"name": "Новый вечер", "max_players": 4}))["id"]
        gm = await table.gm.lobby(lobby, "master")
        sockets.append(gm)
        key = f"launched:{table.launched_id}"

        async def via() -> str:
            return json.loads(await client.execute_command("JSON.GET", key, "$.audio_player.via"))[0]

        async def both(rooms: dict, what: str) -> dict:
            go = await go_http.post("/internal/tables/state", json={"rooms": rooms})
            py = await py_http.post("/internal/tables/state", json={"rooms": rooms})
            a, b = shape(go), shape(py)
            assert a == b, f"{what}:\n{differ(a, b)}"
            return go.json() if go.status_code == 200 else {}

        room = {"room_url": "https://peregovorka.mos.ru/room/r1", "password": "п"}
        rooms = {
            f"session:{sid}": {},
            f"session:{uuid.uuid4()}": {"music": False},
            f"lobby:{table.lobby_id}": room,
            f"lobby:{uuid.uuid4()}": room,
            "session:криво": {},
            "без двоеточия": {},
            f"session:{{{sid.upper()}}}": {},
            f"другое:{lobby}": {**room, "лишнее": 1},
        }
        got = await both(rooms, "все комнаты")
        assert list(got) == [k for k in rooms if k not in ("session:криво", "без двоеточия")], got
        audio = got[f"session:{sid}"]["audio"]
        assert audio["playing"] and abs(audio["volume"] - 0.4) < 1e-9 and audio["path"].startswith("audio/"), audio
        assert (audio["start_sec"], audio["end_sec"], audio["loop"]) == (10.0, 20.0, True), audio
        assert audio["position_at"].endswith("+00:00"), audio
        assert got[f"lobby:{table.lobby_id}"] == {"state": "moved", "moved_to": f"session:{sid}"}
        doc = json.loads(await client.execute_command("JSON.GET", f"lobby:{lobby}"))
        assert (doc["jitsi_room_url"], doc["jitsi_password"]) == (room["room_url"], room["password"]), doc
        await eventually(lambda: gm.state.get("jitsi_room_url") == room["room_url"], what="ссылка видна в лобби")

        # Музыка в комнате: очередь переходит туда и обратно, отметка «слышно» живёт, пока слышно.
        label = f"session:{sid}"
        go = await go_http.post("/internal/tables/state", json={"rooms": {label: {"music": True}}})
        assert go.status_code == 200 and await via() == "jitsi" and await client.hexists("table:heard", sid)
        await eventually(lambda: m.init["audio_player"].get("via") == "jitsi", what="мастер видит: музыка в комнате")
        await both({label: {"music": True}}, "слышно в комнате")
        go = await go_http.post("/internal/tables/state", json={"rooms": {label: {"music": False}}})
        assert go.status_code == 200 and await via() == "web" and not await client.hexists("table:heard", sid)
        await eventually(lambda: m.init["audio_player"].get("via") == "web", what="музыка снова в браузерах")

        # Тело, которое разбирает pydantic, — Python.
        for what, body in {"не объект": [1], "без комнат": {}, "не bool": {"rooms": {label: {"music": "да"}}},
                           "много": {"rooms": {f"session:{uuid.uuid4()}": {} for _ in range(201)}}}.items():
            go = await go_http.post("/internal/tables/state", json=body)
            py = await py_http.post("/internal/tables/state", json=body)
            same(go, py, what)
        # Ключ комнаты дважды: dict у Python оставляет место первого и значение последнего.
        twice = '{"rooms": {"%s": {"music": "да"}, "без двоеточия": {}, "%s": {"music": false}}}' % (label, label)
        for what, raw in {"ключ дважды": twice, "дважды, последний с ошибкой": twice.replace("false}", '"нет"}')}.items():
            kind = {"Content-Type": "application/json"}
            same(await go_http.post("/internal/tables/state", content=raw.encode(), headers=kind),
                 await py_http.post("/internal/tables/state", content=raw.encode(), headers=kind), what)
        async with httpx.AsyncClient(base_url=server.http) as a, \
                httpx.AsyncClient(base_url=f"http://127.0.0.1:{server.python_port}") as b:
            same(await a.post("/internal/tables/state", json={"rooms": {}}),
                 await b.post("/internal/tables/state", json={"rooms": {}}), "без токена")

        await table.finish()
        await both({label: {}}, "игра кончилась")
        await both({f"lobby:{table.lobby_id}": room}, "лобби после игры")
    finally:
        for socket in sockets:
            await socket.close()
        await client.aclose()
        await go_http.aclose()
        await py_http.aclose()
        await table.close()


@pytest.mark.skipif(stand.NO_PYTHON, reason="сверка Go с Python внутри одного сокета: без Python её нет")
async def test_session_init_matches_python(server):
    """Оболочку session_init Go собирает рядом с Python и сверяет по смыслу: и у голого стола, и у стола
    с показом, рассылками, ответами, наблюдателями, временем, музыкой и рисунками на карте."""
    import redis.asyncio as aioredis

    t = await world.Table(server).gather(extras=True)
    stray = str(uuid.uuid4())

    def verdicts(since: int) -> list[str]:
        text = server.log_path.read_bytes()[since:].decode(errors="replace")
        return [line for line in text.splitlines() if "session_init:" in line and t.session_id in line]

    def matched(line: str) -> bool:
        # Go читает стол после Python: совпасть он может и со следующим пакетом Python.
        return "Go совпал с Python" in line or "совпал со следующим пакетом" in line

    def update_verdicts(since: int) -> list[str]:
        text = server.log_path.read_bytes()[since:].decode(errors="replace")
        return [line for line in text.splitlines() if "session_update:" in line and t.session_id in line]

    async def wait_verdicts(since: int, count: int) -> list[str]:
        for _ in range(100):
            got = verdicts(since)
            if len(got) >= count:
                return got
            await asyncio.sleep(0.05)
        return verdicts(since)

    mark = server.log_path.stat().st_size
    await t.start()
    got = await wait_verdicts(mark, 3)
    assert len(got) >= 3 and all(matched(line) for line in got), got

    async def resolve(raw: Any) -> Any:
        if isinstance(raw, dict):
            return {k: await resolve(v) for k, v in raw.items()}
        if isinstance(raw, list):
            return [await resolve(v) for v in raw]
        if not isinstance(raw, str) or ":" not in raw:
            return raw
        kind, name = raw.split(":", 1)
        if kind in ("place", "npc", "item", "hero"):
            return {"place": t.place, "npc": t.npc, "item": t.item, "hero": t.hero}[kind](name) or stray
        if kind in ("scene", "canvas", "overlay"):
            want = f"{kind}:{name}"
            return next((k for k, v in (await canvas_names(t)).items() if v == want), None) or stray
        if kind == "dispatch":
            client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
            try:
                listed = json.loads(await client.execute_command("JSON.GET", f"launched:{t.launched_id}",
                                                                 ".dispatches"))
            finally:
                await client.aclose()
            return listed[int(name)]["id"] if int(name) < len(listed) else stray
        if kind == "note":
            conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
            try:
                return await conn.fetchval("SELECT id::text FROM note WHERE scenario_id = $1 AND name = $2",
                                           uuid.UUID(t.launched_id), name) or stray
            finally:
                await conn.close()
        return raw

    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        track = await conn.fetchval("SELECT id::text FROM audio_track WHERE created_by = $1 ORDER BY ctid LIMIT 1",
                                    uuid.UUID(str(t.gm.id)))
    finally:
        await conn.close()
    s1, s2, c0 = "scene:Сцена 1", "scene:Сцена 2", "canvas:Сцена 1:0"
    seats = {"m": t.m, "a": t.a, "b": t.b}
    # Пометки мастера на персонаже: игрок получает своего персонажа без них.
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute("UPDATE player_character SET tags = $2 WHERE id = $1", uuid.UUID(t.hero("Бран")),
                           json.dumps(["секрет"]))
        # Волк — чужой партии: игрок не видит его, даже открытым в своей сцене.
        await conn.execute("UPDATE npc SET tags = $2 WHERE id = $1", uuid.UUID(t.npc("Волк")),
                           json.dumps(["party:other", "enemy"]))
        await conn.execute("INSERT INTO counter (id, scenario_id, name, value) VALUES ($1, $2, 'Тревога', 2)",
                           uuid.uuid4(), uuid.UUID(t.launched_id))
    finally:
        await conn.close()
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    try:
        await client.publish("core:scenario_changed", json.dumps(
            {"scenario_id": t.launched_id, "fields": ["characters", "counters", "npcs"], "deleted_id": None}))
    finally:
        await client.aclose()
    steps = [
        ("m", "add_scene", {"location_id": "place:Деревня"}),
        ("m", "add_scene", {"location_id": "place:Лес"}),
        ("m", "move_to_scene", {"scene_id": s1, "npc_id": "npc:Гоблин"}),
        ("m", "make_element_public", {"scene_id": s1, "npc_id": "npc:Гоблин", "public": True}),
        ("m", "move_to_scene", {"scene_id": s1, "npc_id": "npc:Волк"}),
        ("m", "make_element_public", {"scene_id": s1, "npc_id": "npc:Волк", "public": True}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": "hero:Бран"}),
        ("m", "move_character_to_scene", {"scene_id": s2, "character_id": "hero:Искра"}),
        ("m", "present_entity", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин", "data_access": "full"}),
        ("m", "note_shown", {"note_id": "note:Слух", "characters_ids": ["hero:Бран"]}),
        ("a", "note_create", {"note": {"name": "Догадка", "text": "Это мельник", "tags": ["улика"]}}),
        ("a", "dispatch_note", {"note": {"name": "Весть", "text": "Иду к мельнице", "tags": ["срочно"],
                                         "allowed_character_shown_json": ["hero:Искра"]}, "include_master": False}),
        ("a", "dispatch_note", {"note": {"name": "Мастеру", "tags": ["вопрос"]}}),
        ("m", "note_create", {"note": {"name": "Тайна", "text": "Ключ под камнем"}}),
        ("m", "note_shown", {"note_id": "note:Тайна", "characters_ids": ["hero:Бран"]}),
        ("a", "mark_dispatch_opened", {"dispatch_id": "dispatch:0"}),
        ("m", "revoke_dispatch", {"dispatch_id": "dispatch:0"}),
        ("m", "grant_entity_data_access", {"scene_id": s1, "entity_type": "npc", "entity_id": "npc:Гоблин"}),
        ("a", "add_message_reply", {"note_id": "note:Весть", "text": "Жду"}),
        ("m", "add_message_reply", {"note_id": "note:Слух", "text": "Волки рядом"}),
        ("m", "create_observer", {}),
        ("m", "set_settings", {"settings": {"session_tags": ["evening"], "show_action_to_everyone": True}}),
        ("m", "set_session_time", {"time": "2026-05-04T08:30:15"}),
        ("m", "audio_command_enqueue_track", {"audio_track_id": track, "play": True}),
        ("m", "audio_command_set_volume", {"volume": 0.25}),
        ("m", "create_scene_canvases", {"scene_id": s1, "all_maps": True}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "canvas_id": c0, "name": "дым",
                                               "scene": {"elements": [{"id": "r1", "x": 1.5}]}}}),
        ("m", "save_map_overlay", {"overlay": {"location_id": "place:Деревня", "name": "чужой"}}),
        ("m", "update_scene_canvas", {"scene_id": s1, "canvas_id": c0, "mask_ids": ["overlay:дым"]}),
    ]
    refused = []
    steps_mark = server.log_path.stat().st_size
    for i, (who, kind, raw) in enumerate(steps):
        seat = seats[who]
        ack = await seat.ack(await seat.send(kind, **await resolve(raw)))
        if ack.get("ok") is False:
            refused.append((i, kind))
        # Пакеты session_update Go сверяет, получив их от Python, и читает стол уже после этого.
        # Следующее действие ждёт, пока сверки затихнут: иначе Go прочёл бы стол на шаг вперёд.
        last, still = -1, 0
        for _ in range(60):
            await asyncio.sleep(0.1)
            now = len(update_verdicts(steps_mark))
            still = still + 1 if now == last else 0
            last = now
            if still >= 4:
                break
    updates = update_verdicts(steps_mark)
    assert updates and all(matched(line) for line in updates), [line for line in updates if not matched(line)]
    for field in ("map_overlays", "dispatches", "message_replies", "presented_entity", "audio_player", "settings",
                  "observers", "timeline", "player_seen", "npcs"):
        assert any(field in line for line in updates), (field, updates)

    # То, что сокет не пишет, но pydantic принимает: лишние ключи, целое вместо float, событие времени.
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    key = f"launched:{t.launched_id}"
    try:
        await client.execute_command("JSON.SET", key, ".players[0].extra_key", json.dumps(1))
        await client.execute_command("JSON.SET", key, ".audio_player.volume", json.dumps(1))
        await client.execute_command("JSON.DEL", key, ".settings.hide_audio_name")
        # Рассылка всем — без получателей.
        first = json.loads(await client.execute_command("JSON.GET", key, ".dispatches[0]"))
        await client.execute_command("JSON.ARRAPPEND", key, ".dispatches", json.dumps(
            {**first, "id": str(uuid.uuid4()), "recipient_user_ids": [], "recipient_character_ids": [],
             "revoked_at": None}))
        await client.execute_command("JSON.ARRAPPEND", key, ".timeline.events", json.dumps({
            "id": str(uuid.uuid4()), "kind": "scene_started", "title": "Сцена 1", "occurred_at": "2026-05-04T08:30:15Z",
            "payload": {"a": [1, 2.5]}}))
    finally:
        await client.aclose()
    await asyncio.sleep(0.3)

    mark = server.log_path.stat().st_size
    fresh = [await stand.Seat(person, t.session_id, role).open()
             for person, role in ((t.gm, "master"), (t.p1, "player"), (t.p2, "player"))]
    got = await wait_verdicts(mark, 3)
    assert len(got) >= 3 and all(matched(line) for line in got), got
    init = next(m for m in fresh[1].messages if m["msg_type"] == "session_init")
    for key in ("presented_entity", "map_overlays", "message_replies", "dispatches", "notifications"):
        assert init[key], (key, refused, init[key])
    assert init["self_player"]["character"]["tags"] == [], init["self_player"]
    master = next(m for m in fresh[0].messages if m["msg_type"] == "session_init")
    for key in ("audio", "factories", "observers", "counters", "data_revealed_entities"):
        assert master[key], (key, refused, master[key])
    assert master["timeline"]["events"], master["timeline"]
    assert any(d.get("revoked_at") for d in master["dispatches"]), (refused, master["dispatches"])
    assert any(not d["recipient_user_ids"] for d in master["dispatches"]), master["dispatches"]
    # Расхождение Go пишет, только переждав следующие пакеты Python: смотрим ещё раз в конце.
    await asyncio.sleep(2)
    late = [line for line in update_verdicts(steps_mark) + verdicts(steps_mark) if not matched(line)]
    assert not late, late
    for seat in fresh:
        await seat.close()
    await t.close()


ISO_UTC = re.compile(r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{6})?\+00:00$")


async def test_object_changes_like_python(server):
    """Журнал стола своим сокетам шлёт Go: столу через Go приходят те же строки, что столу на Python."""
    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a}), "py": (py_t, {"m": py_m, "a": py_a})}

    def dropped(t) -> int:
        # За столом на Python те же люди сидят и через Go: их копию журнала Go отбрасывает.
        return sum(1 for line in server.log_tail(10**9).splitlines()
                   if "Python прислал журнал" in line and f"session={t.session_id}" in line)

    async def names_of(t) -> dict[str, str]:
        names = await table_names(t)
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            for row in await conn.fetch(
                    "SELECT i.id, i.name, coalesce(pc.name, n.name, '-') AS owner FROM inventory i"
                    " LEFT JOIN player_character pc ON pc.id = i.character_id LEFT JOIN npc n ON n.id = i.npc_id"
                    " WHERE i.scenario_id = $1 OR i.character_id IN (SELECT character_id FROM character_scenario"
                    " WHERE scenario_id = $1)", uuid.UUID(t.launched_id)):
                names[str(row["id"])] = f"box:{row['owner']}/{row['name']}"
        finally:
            await conn.close()
        return names

    async def resolve(t, raw: dict) -> dict:
        names = await names_of(t)
        back = {v: k for k, v in names.items()}
        return {k: back.get(v, v) if isinstance(v, str) else v for k, v in raw.items()}

    async def quiet(seats, marks=None) -> None:
        """Журнал затих. Под нагрузкой одна сторона может прислать строки позже другой: тогда ждём её."""
        last, still = None, 0
        for _ in range(100):
            now = [len(seat.change_log) for seat in seats]
            still = still + 1 if now == last else 0
            lagging = marks is not None and any(
                (len(sides["go"][1][w].change_log) > marks["go"][w]) != (len(sides["py"][1][w].change_log) > marks["py"][w])
                for w in ("m", "a"))
            if still >= 6 and not lagging:
                return
            last = now
            await asyncio.sleep(0.1)

    def view(seat, start: int, names: dict[str, str]) -> list:
        rows = seat.change_log[start:]
        for row in rows:
            assert ISO_UTC.match(row["changed_at"]), row
            assert row["_keys"] == ["msg_type", "session_id", "changes"], row
            assert list(row)[:5] == ["object_type", "object_id", "version", "op", "changed_at"], row
        return sorted(json.dumps([r["object_type"], names.get(r["object_id"], "<id>"), r["op"], r["version"]],
                                 ensure_ascii=False) for r in rows)

    s1, s2 = "scene:Сцена 1", "scene:Сцена 2"
    steps = [
        ("m", "add_scene", {"location_id": "location:Деревня"}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": "hero:Бран"}),
        ("m", "move_to_scene", {"scene_id": s1, "npc_id": "npc:Гоблин"}),
        ("m", "make_element_public", {"scene_id": s1, "npc_id": "npc:Гоблин", "public": True}),
        ("m", "move_to_scene", {"scene_id": s1, "item_id": "game_item:Факел"}),
        ("m", "make_element_public", {"scene_id": s1, "item_id": "game_item:Факел", "public": True}),
        ("m", "make_element_public", {"scene_id": s1, "item_id": "game_item:Факел", "public": False}),
        ("m", "create_container", {"name": "Ларь", "open_to_players": True}),
        ("m", "create_container", {"name": "Рюкзак", "character_id": "hero:Искра"}),
        ("m", "update_container", {"container_id": "box:Искра/Рюкзак", "open_to_players": True}),
        ("m", "add_scene", {"location_id": "location:Лес"}),
        ("m", "move_character_to_scene", {"scene_id": s2, "character_id": "hero:Бран"}),
        ("m", "del_scene", {"scene_id": s1}),
    ]
    seen = {"m": set(), "a": set()}
    for i, (who, kind, raw) in enumerate(steps):
        marks = {side: {w: len(seat.change_log) for w, seat in seats.items()} for side, (_, seats) in sides.items()}
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            seat = seats[who]
            ack = await seat.ack(await seat.send(kind, **await resolve(t, raw)))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
        assert answers[0] == answers[1] and answers[0]["ok"], f"{i} {kind}: Go {answers[0]}, Python {answers[1]}"
        await quiet([seat for _, seats in sides.values() for seat in seats.values()], marks)
        for w in ("m", "a"):
            got = {side: view(sides[side][1][w], marks[side][w], await names_of(sides[side][0])) for side in sides}
            assert got["go"] == got["py"], f"{i} {kind} → {w}:\n" + differ(got["go"], got["py"])
            seen[w] |= {json.loads(x)[2] for x in got["go"]}
    assert {"appeared", "gone", "updated"} <= seen["a"], seen
    assert "appeared" in seen["m"] and "updated" in seen["m"], seen
    assert dropped(go_t) == 0, "Python шлёт журнал сокетам Go"
    if not stand.NO_PYTHON:
        # Без Python сокет Go к нему не ходит, и отбрасывать нечего.
        assert dropped(py_t) > 0, "сокету Go мимо Python журнал не пришёл бы дважды"
    await py_m.close()
    await py_a.close()


async def test_silent_table_gives_music_back(server):
    """Сервис стола замолчал дольше 15 секунд — Go возвращает музыку в браузеры, как watch_music у Python."""
    from stand import eventually
    from test_auth import service_token
    import time
    import redis.asyncio as aioredis
    table = await world.Table(server).gather(extras=True)
    await table.start()
    bridge = await service_token(server, "table-bridge", "dev-table-bridge")
    go_http = httpx.AsyncClient(base_url=server.http, headers=bridge, timeout=30)
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    other, fresh = str(uuid.uuid4()), str(uuid.uuid4())
    try:
        m, sid = table.m, table.session_id
        key = f"launched:{table.launched_id}"

        async def via() -> str:
            return json.loads(await client.execute_command("JSON.GET", key, "$.audio_player.via"))[0]

        done = await go_http.post("/internal/tables/state", json={"rooms": {f"session:{sid}": {"music": True}}})
        assert done.status_code == 200 and await via() == "jitsi", done.text
        await eventually(lambda: m.init["audio_player"].get("via") == "jitsi", what="музыка в комнате")
        # Сервис молчит: последняя отметка — 20 секунд назад. Рядом — игра, которой нет, кривой id
        # и свежая отметка: её трогать нельзя.
        await client.hset("table:heard", mapping={sid: time.time() - 20, other: time.time() - 20,
                                                   "криво": time.time() - 20, fresh: time.time()})
        await eventually(lambda: m.init["audio_player"].get("via") == "web", timeout=15,
                         what="музыка снова в браузерах")
        assert await via() == "web"
        heard = await client.hgetall("table:heard")
        assert sid not in heard and other not in heard and "криво" not in heard, heard
        assert fresh in heard, heard
    finally:
        await client.hdel("table:heard", sid, other, "криво", fresh)
        await client.aclose()
        await go_http.aclose()
        await table.close()


async def test_outbox_is_sent_by_go(server):
    """События outbox_event в RabbitMQ отправляет Go: по сигналу Python после commit — сразу, а не через 5 секунд."""
    import time
    import redis.asyncio as aioredis
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    ids: list[int] = []
    try:
        # Чужая игра, которой нет: transcript сотрёт пустое, это ему не вредит.
        await asyncio.sleep(6)  # дождаться проверки по таймеру: дальше пробуждает только сигнал
        ids += [await conn.fetchval("INSERT INTO outbox_event (event, session_id) VALUES ('session.deleted', $1)"
                                   " RETURNING id", uuid.uuid4()) for _ in range(3)]
        started = time.monotonic()
        await client.publish("core:outbox", "1")
        while await conn.fetchval("SELECT count(*) FROM outbox_event WHERE id = ANY($1)", ids):
            assert time.monotonic() - started < 2, "события не ушли по сигналу"
            await asyncio.sleep(0.05)
    finally:
        await conn.execute("DELETE FROM outbox_event WHERE id = ANY($1)", ids)
        await client.aclose()
        await conn.close()


@pytest.mark.skipif(stand.NO_PYTHON, reason="сверка Go с Python внутри одного сокета: без Python её нет")
async def test_observer_matches_python(server):
    """Сокет наблюдателя держит Go и пропускает к Python, а observer_init и observer_update отдаёт свои
    (без почты и Telegram) и сверяет с Python: без сцены, со сценой, показом, скрытым НПС, объединёнными сценами,
    своей локацией и после того, как код удалили."""
    import websockets
    import redis.asyncio as aioredis

    t = await world.Table(server).gather(extras=True)
    sockets: list[Any] = []
    readers: list[asyncio.Task] = []
    try:
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            await conn.execute('UPDATE "user" SET telegram_id = 777000111 WHERE id = $1', uuid.UUID(str(t.gm.id)))
        finally:
            await conn.close()
        await t.start()
        m = t.m
        await m.act("create_observer")
        await stand.eventually(lambda: m.init.get("observers"), what="наблюдатель")
        code = m.init["observers"][0]["code"]

        def verdicts(since: int) -> list[str]:
            text = server.log_path.read_bytes()[since:].decode(errors="replace")
            return [line for line in text.splitlines() if "role=observer" in line
                    and (t.session_id in line or 'session=""' in line)]

        async def settle(since: int, at_least: int) -> list[str]:
            last, calm = -1, 0
            # Расхождение Go откладывает на 1.5 с: вдруг совпадёт со следующим пакетом.
            for _ in range(150):
                got = verdicts(since)
                calm = calm + 1 if len(got) == last else 0
                last = len(got)
                if last >= at_least and calm >= 20:
                    break
                await asyncio.sleep(0.1)
            return verdicts(since)

        def good(line: str) -> bool:
            return "Go совпал с Python" in line or "совпал со следующим пакетом" in line

        got: dict[str, list[dict]] = {"go": [], "py": []}

        async def read(side: str, ws: Any) -> None:
            try:
                async for raw in ws:
                    got[side].append(json.loads(raw))
            except websockets.ConnectionClosed:
                pass

        mark = server.log_path.stat().st_size
        go = await websockets.connect(f"{server.ws}/session-obs/ws/{code}", max_size=None)
        sockets.append(go)
        readers.append(asyncio.create_task(read("go", go)))
        def inits(side: str) -> list[dict]:
            return [msg for msg in got[side] if msg["msg_type"] == "observer_init"]

        await stand.eventually(lambda: len(inits("go")) == 1, what="оболочка через Go")
        py = await websockets.connect(f"ws://127.0.0.1:{server.python_port}/session-obs/ws/{code}", max_size=None)
        sockets.append(py)
        readers.append(asyncio.create_task(read("py", py)))
        # Python рассылает оболочку всем сокетам кода: второй вход приходит и первому.
        await stand.eventually(lambda: len(inits("py")) == 1 and len(inits("go")) == 2, what="оболочка второго входа")
        assert inits("go")[0]["scenes"] == []
        lines = await settle(mark, 2)
        assert all(good(line) for line in lines), lines
        assert sum("observer_init: Go совпал с Python" in line for line in lines) == 2, lines

        async def step(what: str, *acts: tuple[str, dict]) -> list[str]:
            # После каждого шага сверки затихают: Go не может прочесть стол уже после следующего, и сверка строгая.
            since = server.log_path.stat().st_size
            for kind, body in acts:
                await m.act(kind, **body)
            await go.send(json.dumps({"msg_type": "request_sync"}))
            lines = await settle(since, 1)
            bad = [line for line in lines if "Go совпал с Python" not in line]
            assert not bad, f"{what}: {bad}"
            return lines

        forest = await t.open_scene("Лес")
        await step("наблюдатель в сцене", ("update_observer", {"observer": {"code": code, "scene_id": forest}}))
        lines = []
        for act in (
            ("move_character_to_scene", {"scene_id": forest, "character_id": t.hero("Бран")}),
            ("move_to_scene", {"scene_id": forest, "npc_id": t.npc("Гоблин")}),
            ("make_element_public", {"scene_id": forest, "npc_id": t.npc("Гоблин"), "public": True}),
            ("move_to_scene", {"scene_id": forest, "npc_id": t.npc("Волк")}),
            ("move_to_scene", {"scene_id": forest, "item_id": t.item("Факел")}),
            ("make_element_public", {"scene_id": forest, "item_id": t.item("Факел"), "public": True}),
            ("present_entity", {"scene_id": forest, "entity_type": "npc", "entity_id": t.npc("Гоблин"),
                                "data_access": "full"}),
        ):
            lines += await step(f"сцена наполняется: {act[0]}", act)
        assert any("observer_update: Go совпал" in line for line in lines), lines
        view = inits("go")[-1]
        assert view["presented_entity"], view.keys()
        public = view["scenes"][0]["public"]
        assert [n["name"] for n in public["npcs"]] == ["Гоблин"] and [i["name"] for i in public["items"]] == ["Факел"]

        # Скрытый НПС открытой стороны наблюдателю не виден.
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            await conn.execute("UPDATE npc SET tags = $2 WHERE id = $1", uuid.UUID(t.npc("Гоблин")),
                               json.dumps(["hidden"]))
        finally:
            await conn.close()
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            await client.publish("core:scenario_changed", json.dumps(
                {"scenario_id": t.launched_id, "fields": ["npcs"], "deleted_id": None}))
        finally:
            await client.aclose()
        await asyncio.sleep(0.5)
        await step("скрытый НПС")
        assert inits("go")[-1]["scenes"][0]["public"]["npcs"] == []

        village = await t.open_scene("Деревня")
        await step("объединённые сцены", ("set_settings", {"settings": {"merge_scenes_for_players": True}}))
        assert len(inits("go")[-1]["scenes"]) == 2
        await step("своя локация", ("update_observer", {"observer": {"code": code, "scene_id": village,
                                                                    "location_id": t.place("Лес")}}))
        assert inits("go")[-1]["presented_entity"] is None and inits("go")[-1]["location"][0]["name"] == "Лес"
        await step("музыка у наблюдателя", ("set_settings", {"settings": {"audio_mode": "observer"}}),
                   ("audio_command_enqueue_track", {"audio_track_id": t.prep.track, "play": True}))
        await stand.eventually(lambda: any(msg["msg_type"] == "observer_update" and msg["audio_queue"]
                                           for msg in got["py"]), what="наблюдатель слышит трек")
        await step("трек играет", ("set_settings", {"settings": {"show_action_to_everyone": False}}))

        since = server.log_path.stat().st_size
        await m.act("delete_observer", code=code)
        await m.act("set_settings", settings={"show_action_to_everyone": True})
        await go.send(json.dumps({"msg_type": "request_sync"}))
        await asyncio.sleep(2)
        lines = verdicts(since)
        assert all(good(line) or "не взялся" in line for line in lines), lines
        lines = verdicts(mark)
        assert not [line for line in lines if "level=WARN" in line], lines
        assert sum("observer_update: Go совпал с Python" in line for line in lines) >= 5, lines

        # Клиенту Go отдаёт свою сборку: рассылка коду та же, что у прямого сокета Python, а между ними —
        # ответы на request_sync сокету Go. Персонажей Python читает без ORDER BY: сверяются по id.
        # Нарочно иначе: почту и Telegram мастера и игроков экран по коду у Go не получает.
        assert all("sent=go" in line for line in lines if "совпал" in line), lines

        def contacts(value: Any) -> list:
            if isinstance(value, dict):
                return [v for k, v in value.items() if k in ("email", "telegram_id") and v is not None] + [
                    c for v in value.values() for c in contacts(v)]
            if isinstance(value, list):
                return [c for v in value for c in contacts(v)]
            return []

        def shown(msg: dict) -> dict:
            msg = json.loads(json.dumps(msg))
            for part in ("session", "players"):
                def blank(value: Any) -> None:
                    if isinstance(value, dict):
                        for k in value:
                            if k in ("email", "telegram_id"):
                                value[k] = None
                            else:
                                blank(value[k])
                    elif isinstance(value, list):
                        for v in value:
                            blank(v)
                blank(msg.get(part))
            if isinstance(msg.get("characters"), list):
                msg["characters"].sort(key=lambda c: c["id"])
            return msg

        await asyncio.sleep(0.5)
        assert 777000111 in contacts(got["py"][0].get("session")), "у Python мастер с почтой и Telegram"
        assert not any(contacts(msg.get("session")) or contacts(msg.get("players")) for msg in got["go"]), got["go"][0]
        rest = iter([shown(msg) for msg in got["go"][1:]])
        missed = [msg for msg in got["py"] if not any(shown(msg) == mine for mine in rest)]
        assert not missed and len(got["py"]) > 5, (len(got["py"]), missed[:1])
    finally:
        for ws in sockets:
            await ws.close()
        for task in readers:
            task.cancel()
        await t.close()


async def test_player_replace_character_like_python(server):
    """Замену персонажа игроком ведёт Go: персонаж сценария или своей заявки, прежний — в заявки
    игрока и из сценария (если стол не разрешает обмен), строки player, список игроков, сцены."""
    import redis.asyncio as aioredis

    go_t = await world.Table(server).gather()
    await go_t.start()
    py_t = await world.Table(server).gather()
    await py_t.start()
    py_m = await stand.Seat(py_t.gm, py_t.session_id, "master", python=True).open()
    py_a = await stand.Seat(py_t.p1, py_t.session_id, "player", python=True).open()
    py_b = await stand.Seat(py_t.p2, py_t.session_id, "player", python=True).open()
    sides = {"go": (go_t, {"m": go_t.m, "a": go_t.a, "b": go_t.b}), "py": (py_t, {"m": py_m, "a": py_a, "b": py_b})}
    stray = str(uuid.uuid4())
    own: dict[str, dict[str, str]] = {}

    # Свободный персонаж сценария и заявка второй игрочьей с персонажем вне сценария и вещью у него.
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        for t in (go_t, py_t):
            ids = {k: uuid.uuid4() for k in ("Странник", "Лазутчик", "Кинжал", "заявка")}
            await conn.execute("""INSERT INTO player_character (id, name, short_desc, data, tags) VALUES
                ($1, 'Странник', 'бродит', '{"hp": 4}', '["путник"]'), ($2, 'Лазутчик', NULL, '{"hp": 6}', NULL)""",
                               ids["Странник"], ids["Лазутчик"])
            await conn.execute("INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $2, 'native')",
                               ids["Странник"], uuid.UUID(t.launched_id))
            await conn.execute("INSERT INTO game_item (id, name, data, tags) VALUES ($1, 'Кинжал', '{}', '[]')", ids["Кинжал"])
            await conn.execute("""INSERT INTO item_ownership (id, item_id, character_id, qty, equipped)
                VALUES ($1, $2, $3, 1, false)""", uuid.uuid4(), ids["Кинжал"], ids["Лазутчик"])
            await conn.execute("""INSERT INTO character_application (id, user_id, rule_id_str, name, status, created_at,
                updated_at, is_result_snapshot, player_character_id) VALUES ($1, $2, 'dungeon_world', 'Лазутчик',
                'approved', now(), now(), false, $3)""", ids["заявка"], uuid.UUID(str(t.p2.id)), ids["Лазутчик"])
            own[t.session_id] = {k: str(v) for k, v in ids.items()}
            # Персонаж, ушедший из сценария, теряет и место на карте.
            await conn.execute("UPDATE player_character SET location_id = $2 WHERE id = $1",
                               uuid.UUID(t.hero("Бран")), uuid.UUID(t.place("Деревня")))
    finally:
        await conn.close()
    client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
    try:
        for t in (go_t, py_t):
            await client.publish("core:scenario_changed", json.dumps(
                {"scenario_id": t.launched_id, "fields": ["characters"], "deleted_id": None}))
    finally:
        await client.aclose()
    await asyncio.sleep(0.5)

    async def doc_players(t) -> list:
        client = aioredis.Redis(host="redis", db=stand.REDIS_DB, decode_responses=True)
        try:
            raw = await client.execute_command("JSON.GET", f"launched:{t.launched_id}", ".players")
        finally:
            await client.aclose()
        return json.loads(raw)

    async def swap_app(t, user: str, hero: str) -> str:
        """Заявка, которой стал прежний персонаж игрока."""
        person = {"a": t.p1, "b": t.p2}[user]
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            return await conn.fetchval("""SELECT a.id::text FROM character_application a JOIN player_character pc
                ON pc.id = a.player_character_id WHERE a.user_id = $1 AND pc.name = $2 ORDER BY a.created_at DESC LIMIT 1""",
                                       uuid.UUID(str(person.id)), hero)
        finally:
            await conn.close()

    async def resolve(t, raw: dict) -> dict:
        out = {}
        for k, v in raw.items():
            if isinstance(v, str) and ":" in v and v.split(":", 1)[0] in ("hero", "own", "scene", "app"):
                kind, name = v.split(":", 1)
                if kind == "hero":
                    # Персонажа, ушедшего из сценария, мастер уже не видит: id запомнены заранее.
                    v = next(k for k, n in heroes[t.session_id].items() if n == name)
                elif kind == "own":
                    v = own[t.session_id][name]
                elif kind == "app":
                    user, hero = name.split("/")
                    v = await swap_app(t, user, hero)
                else:
                    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
                    try:
                        v = await conn.fetchval("SELECT id::text FROM session_scene WHERE session_id = $1"
                                                " AND body->>'name' = $2", uuid.UUID(t.session_id), name)
                    finally:
                        await conn.close()
                v = v or stray
            out[k] = v
        return out

    def masked(value: Any) -> Any:
        if isinstance(value, dict):
            return {k: (bool(v) if k in ("captured_at", "joined_at", "submitted_at") else masked(v))
                    for k, v in value.items()}
        if isinstance(value, list):
            return [masked(v) for v in value]
        return value

    heroes: dict[str, dict[str, str]] = {}
    for t in (go_t, py_t):
        heroes[t.session_id] = {t.hero("Бран"): "Бран", t.hero("Искра"): "Искра",
                                **{v: k for k, v in own[t.session_id].items()}}

    async def state(t) -> Any:
        names = await table_names(t)
        names.update({k: f"hero:{v}" for k, v in heroes[t.session_id].items()})
        names[own[t.session_id]["заявка"]] = "заявка Лазутчика"
        launched = uuid.UUID(t.launched_id)
        people = [uuid.UUID(str(t.p1.id)), uuid.UUID(str(t.p2.id))]
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            rows = []
            for r in await conn.fetch("SELECT user_id::text, character_id::text, character_source_type,"
                                      " character_snapshot::text FROM player WHERE game_session_id = $1",
                                      uuid.UUID(t.session_id)):
                r = dict(r)
                snap = json.loads(r["character_snapshot"]) if r["character_snapshot"] else None
                r["character_snapshot"] = [[k, v] for k, v in snap.items()] if isinstance(snap, dict) else snap
                rows.append(r)
            links = sorted(list(r) for r in await conn.fetch(
                "SELECT character_id::text, origin FROM character_scenario WHERE scenario_id = $1", launched))
            apps = [dict(r) for r in await conn.fetch(
                """SELECT user_id::text, rule_id_str, name, short_desc, story, tags::text, data::text, icon_url, img_url,
                   status::text, submitted_at IS NOT NULL AS submitted, source_kind, source_session_id = $2 AS this_session,
                   is_result_snapshot, player_character_id::text FROM character_application
                   WHERE user_id = ANY($1) AND rule_id_str = 'dungeon_world'""", people, uuid.UUID(t.session_id))]
            for app in apps:
                # JSON в базе сравнивается по смыслу: Python пишет его json.dumps, Go — как прочитал.
                app["tags"], app["data"] = [json.loads(app[k]) if app[k] is not None else None for k in ("tags", "data")]
            chars = [dict(r) for r in await conn.fetch(
                "SELECT id::text, location_id::text, bound_user_id::text FROM player_character WHERE id = ANY($1::uuid[])",
                [uuid.UUID(k) for k in heroes[t.session_id]])]
            dagger = dict(await conn.fetchrow("SELECT scenario_id = $2 AS here, tags::text FROM game_item WHERE id = $1",
                                              uuid.UUID(own[t.session_id]["Кинжал"]), launched))
            scenes = [json.loads(r["body"]) for r in await conn.fetch(
                "SELECT body::text AS body FROM session_scene WHERE session_id = $1", uuid.UUID(t.session_id))]
            journal = sorted(list(r) for r in await conn.fetch(
                "SELECT object_type, object_id::text, op, count(*) FROM object_change"
                " WHERE session_id = $1 AND version = 0 AND op = 'updated' GROUP BY 1, 2, 3", uuid.UUID(t.session_id)))
        finally:
            await conn.close()
        for body in scenes:
            body.pop("datetime", None)
        players = []
        for p in await doc_players(t):
            p = masked(p)
            p["name"] = p["name"].rsplit(" ", 1)[0] if isinstance(p.get("name"), str) else p.get("name")
            if isinstance(p.get("user"), dict):
                p["user"] = {k: (v.rsplit(" ", 1)[0] if k == "full_name" and isinstance(v, str) else
                                 None if k == "email" else v) for k, v in p["user"].items()}
            players.append([list(p.keys()), p])
        out = by_names(masked({"players": players, "rows": rows, "links": links, "apps": apps, "chars": chars,
                               "dagger": dagger, "scenes": scenes, "journal": journal}), names)
        for r in out["rows"]:
            if isinstance(r["character_snapshot"], list):
                r["character_snapshot"] = [[k, bool(v) if k == "captured_at" else v] for k, v in r["character_snapshot"]]
        for k in ("rows", "apps", "chars"):
            out[k].sort(key=lambda r: json.dumps(r, ensure_ascii=False, sort_keys=True))
        out["links"].sort()
        out["journal"].sort()
        return out

    s1 = "scene:Сцена 1"
    swap = lambda who, hero, app=None: (who, "player_replace_character",  # noqa: E731
                                        {"character_id": hero, **({"application_id": app} if app else {})})
    steps = [
        ("m", "add_scene", {"location_id": None}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": "hero:Бран"}),
        ("m", "move_character_to_scene", {"scene_id": s1, "character_id": "hero:Искра"}),
        swap("a", "hero:Искра"),
        swap("a", "hero:Бран"),
        swap("a", stray),
        swap("a", "own:Странник"),
        swap("a", "hero:Бран", "app:a/Бран"),
        swap("b", "own:Лазутчик", "own:заявка"),
        swap("a", "hero:Искра", "app:b/Искра"),
        swap("a", "own:Лазутчик", "own:заявка"),
        swap("a", "own:Странник", "own:заявка"),
        swap("a", "own:Странник", stray),
        swap("m", "own:Странник"),
        ("m", "set_settings", {"settings": {"allow_character_swap": True}}),
        swap("a", "own:Странник", "app:a/Странник"),
        swap("a", "hero:Бран", "app:a/Бран"),
        ("a", "player_replace_character", {"character_id": "xyz"}),
    ]
    def updates(seat) -> list:
        return [m for m in seat.messages if m.get("msg_type") == "session_update" and "players" in (m.get("fields") or [])]

    marks: list[int] = []
    for i, (who, kind, raw) in enumerate(steps):
        answers = []
        for side in ("go", "py"):
            t, seats = sides[side]
            body = await resolve(t, raw)
            if kind == "add_scene":
                body["location_id"] = t.place("Деревня")
            seat = seats[who]
            seen = len(updates(sides[side][1]["b"]))
            ack = await seat.ack(await seat.send(kind, **body))
            answers.append({k: ack[k] for k in ("duplicate", "ok", "failed")})
            marks.append(seen)
        assert answers[0] == answers[1], f"{i} {kind} {raw}: Go {answers[0]}, Python {answers[1]}"
        if kind == "player_replace_character" and answers[0]["ok"] and raw != swap("a", "hero:Бран")[2]:
            go, py = await state(go_t), await state(py_t)
            assert go == py, f"{i} {raw}: " + differ(go, py)
            # Соседи по столу узнают о замене пакетом со списком игроков — и через Go, и у Python.
            for seat, seen in zip((go_t.b, py_b), marks):
                await stand.eventually(lambda: len(updates(seat)) > seen, what=f"{i}: пакет игроков соседу")
        marks.clear()

    go = await state(go_t)
    assert sorted(r["character_id"] for r in go["rows"]) == ["hero:Бран", "hero:Лазутчик"], go["rows"]
    assert go["dagger"]["here"] and "application_bound" in go["dagger"]["tags"], go["dagger"]
    assert {(a["user_id"], a["player_character_id"], a["source_kind"]) for a in go["apps"]} >= {
        ("первый", "hero:Бран", "session_swap"), ("первый", "hero:Странник", "session_swap"),
        ("вторая", "hero:Искра", "session_swap")}, go["apps"]

    # Персонажа вне сценария без своей заявки Python привязывает к сценарию по одному id, даже чужого.
    # Go так не делает — нарочно иначе.
    answers = {}
    for side in ("go", "py"):
        t, seats = sides[side]
        hero = next(k for k, n in heroes[t.session_id].items() if n == "Искра")
        ack = await seats["a"].ack(await seats["a"].send("player_replace_character", character_id=hero))
        answers[side] = ack["ok"]
    assert answers == {"go": False, "py": True}, answers
    for seat in (py_m, py_a, py_b):
        await seat.close()


async def test_observer_rooms_answer_like_python(server):
    """Список комнат наблюдателя: свои игры мастера и игрока, чужому пусто, админу всё; поиск, сортировки и ошибки."""
    t = await world.Table(server).gather()
    t2 = await world.Table(server).gather()  # вторая игра: админу есть что сортировать
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    twins = {"мастер": Twin(t.gm), "игрок": Twin(t.p1), "чужой": Twin(other), "админ": Twin(boss)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        await t.start()
        for _ in range(2):
            await t.m.act("create_observer")
        await stand.eventually(lambda: len(t.m.init.get("observers") or []) == 2, what="два наблюдателя")
        code = t.m.init["observers"][1]["code"]
        await t2.start()
        await t2.m.act("create_observer")
        await stand.eventually(lambda: t2.m.init.get("observers"), what="наблюдатель второй игры")
        await conn.execute("UPDATE game_session SET name = 'Я последний', created_at = created_at - interval '1 day' WHERE id = $1",
                           uuid.UUID(t2.session_id))
        listed = [r["session_id"] for r in await boss.get("/session-obs/rooms", params={"sort": "name", "order": "desc"})]
        assert listed.index(t2.session_id) < listed.index(t.session_id), listed
        mine = (await t.gm.get("/session-obs/rooms"))
        assert sorted(r["code"] for r in mine if r["session_id"] == t.session_id) == sorted(
            o["code"] for o in t.m.init["observers"]), mine
        queries = [{}, {"search": code.lower()}, {"search": "  ТРАКТ  "}, {"search": f"  {code.lower()}  "}, {"search": "dungeon"}, {"search": "нет такого"},
                   {"search": "x" * 200}, {"search": "x" * 201}, {"sort": "имя"}, {"order": "up"},
                   {"sort": "имя", "order": "up", "search": "y" * 201}]
        queries += [{"sort": s, "order": o} for s in ("name", "scenario", "master", "players", "created") for o in ("asc", "desc")]
        for who, twin in twins.items():
            for q in queries:
                go, py = await twin.both("GET", "/session-obs/rooms", params=q)
                same(go, py, f"{who}: {q}")
            assert go.status_code == 200
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.get("/session-obs/rooms")).status_code == 401
    finally:
        await conn.close()
        for tw in twins.values():
            await tw.close()
        for p in (other, boss):
            await p.close()
        await t.close()
        await t2.close()


async def test_table_recap_answers_like_python(server):
    """Черновик стола по последнему заходу: реплики с именами и игровым временем, хроника и ходы, без ключа Яндекса."""
    from datetime import datetime, timedelta, timezone
    from test_auth import service_token

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    twins = {"мастер": Twin(gm), "игрок": Twin(player), "чужой": Twin(other), "админ": Twin(boss)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    bridge = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, timeout=30,
                               headers=await service_token(server, "table-bridge", "dev-table-bridge"))
    helper = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, timeout=30,
                               headers=await service_token(server, "ai-helper", "dev-ai-worker"))

    def iso(moment: datetime) -> str:
        return moment.isoformat().replace("+00:00", "Z")

    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        scenario = (await gm.post("/scenarios", {"name": "С пересказом", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        bare = (await gm.post("/scenarios", {"name": "Пустой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        sid = uuid.UUID(scenario)
        game, silent, empty, nameless = uuid.uuid4(), uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        for row, sc in ((game, sid), (silent, sid), (empty, uuid.UUID(bare)), (nameless, None)):
            await conn.execute("""INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status, created_at)
                                  VALUES ($1, 'Подход', $2, $3, true, 'active', now())""", row, uuid.UUID(gm.id), sc)
        await conn.execute("INSERT INTO player (id, user_id, game_session_id) VALUES ($1, $2, $3)", uuid.uuid4(), uuid.UUID(player.id), game)
        start = datetime.now(timezone.utc) - timedelta(hours=1)
        for at, game_time in ((start - timedelta(minutes=5), "утро"), (start + timedelta(seconds=30), "полдень")):
            await conn.execute("INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, $3, $4)",
                               uuid.uuid4(), game, at, game_time)
        # Хроники и ходов больше сорока: в черновик идут последние сорок.
        for i in range(45):
            for kind, text in (("note", f"запись {i}"), ("move:hack", f"удар {i}"), ("roll", f"бросок {i}"),
                               ("plugin:dw", f"ход {i}")):
                if kind != "note" and i % 2:
                    continue
                await conn.execute("""INSERT INTO chronicle_line (id, scenario_id, kind, text, real_at, game_time)
                                      VALUES ($1, $2, $3, $4, $5, $6)""", uuid.uuid4(), sid, kind, text,
                                   start + timedelta(seconds=i), "вечер" if i % 3 == 0 else None)

        made: list[str] = []

        async def record(session: uuid.UUID, phrases: list[list[tuple[int, str]]]) -> None:
            run, people = str(uuid.uuid4()), [str(uuid.uuid4()) for _ in range(3)]
            made.append(run)  # заходы идут по времени начала: последний — позже прочих
            body = {"label": f"session:{session}", "room_url": "https://peregovorka.mos.ru/room/x", "status": "live",
                    "created_at": iso(start + timedelta(seconds=len(made))), "segments_waiting": len(phrases), "music": [],
                    "participants": [{"id": people[0], "jitsi_id": "j0", "display_name": "Мастер", "bind": "master"},
                                     {"id": people[1], "jitsi_id": "j1", "display_name": "", "bind": f"character:{uuid.uuid4()}"},
                                     {"id": people[2], "jitsi_id": "j2", "display_name": "Гость", "bind": "observer:1"}]}
            done = await bridge.put(f"/runs/{run}", json=body)
            assert done.status_code == 200, done.text
            for i, said in enumerate(phrases):
                segment = str(uuid.uuid4())
                done = await bridge.put(f"/runs/{run}/segments/{segment}", content=b"OggS", params={
                    "participant_id": people[i % 3], "started_at": iso(start + timedelta(seconds=20 * i)),
                    "ended_at": iso(start + timedelta(seconds=20 * i + 15))})
                assert done.status_code == 200, done.text
                while (job := (await helper.post("/helper/segments/claim")).json())["id"] != segment:
                    await helper.post(f"/helper/segments/{job['id']}/result", json={"phrases": []})
                done = await helper.post(f"/helper/segments/{segment}/result", json={
                    "phrases": [{"start_ms": ms, "end_ms": ms + 500, "text": text} for ms, text in said]})
                assert done.status_code == 200, done.text

        await record(game, [[(0, "Первый заход")]])
        await record(game, [[(0, "Входим в таверну"), (40_000, "   ")], [(500, "Я Бран & <b>смел</b>")],
                            [(0, "Тихо!")], [(70_000, "Уже полдень")]])
        await record(empty, [])
        await record(nameless, [[(0, "Без сценария")]])

        paths = {"игра": game, "без записи": silent, "пустая запись": empty, "без сценария": nameless,
                 "нет игры": uuid.uuid4(), "не id": "abc"}
        for who, twin in twins.items():
            for what, session in paths.items():
                go, py = await twin.both("POST", f"/sessions/{session}/table/recap")
                same(go, py, f"{who}: {what}", fresh=True)
        go, py = await twins["мастер"].both("POST", f"/sessions/{game}/table/recap")
        assert go.status_code == 200, go.text
        text = go.json()["text"]
        assert "- Мастер [утро]: Входим в таверну\n- участник [утро]: Я Бран & <b>смел</b>\n" in text, text
        assert "- Гость [полдень]: Тихо!\n- Мастер [полдень]: Уже полдень\n" in text, text
        assert "Первый заход" not in text and "запись 44" in text and "запись 4\n" not in text and "вечер запись 42" in text, text
        images = go.json()["images"]
        assert images and images[0]["error"] == "YANDEX_API_KEY не задан, картинка не запрошена", images
        rows = await conn.fetch("SELECT text, images::text FROM table_recap WHERE id = ANY($1)",
                                [uuid.UUID(go.json()["id"]), uuid.UUID(py.json()["id"])])
        assert len(rows) == 2 and rows[0]["text"] == rows[1]["text"] and json.loads(rows[0]["images"]) == json.loads(rows[1]["images"])
        (run,) = [r for r in await gm.get(f"/sessions/{game}/table/runs") if r["recap"]]
        assert run["recap"]["text"] == text
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.post(f"/sessions/{game}/table/recap")).status_code == 401
    finally:
        await bridge.aclose()
        await helper.aclose()
        await conn.close()
        for tw in twins.values():
            await tw.close()
        for p in (gm, player, other, boss):
            await p.close()


def pdf_text(pdf: bytes) -> str:
    """Текст PDF от fpdf на Go: строки (…) Tj в UTF-16BE внутри сжатых потоков."""
    import zlib

    out = []
    for found in re.finditer(rb"/Length (\d+)[^>]*>>\s*stream\r?\n", pdf):
        stream = pdf[found.end():found.end() + int(found.group(1))]
        try:
            raw = zlib.decompress(stream)
        except zlib.error:
            continue
        for found in re.findall(rb"\(((?:\\.|[^\\)])*)\) Tj", raw, re.S):
            data = re.sub(rb"\\(.)", lambda m: {b"n": b"\n", b"r": b"\r", b"t": b"\t"}.get(m.group(1), m.group(1)), found, flags=re.S)
            text = data.decode("utf-16-be")
            if not re.fullmatch(r"Страница \d+ из \d+", text):
                out.append(text)
    return "\n".join(out)


def html_text(page: str) -> str:
    """Видимый текст страницы, которую Python отдал WeasyPrint."""
    from html.parser import HTMLParser

    class Text(HTMLParser):
        def __init__(self) -> None:
            super().__init__(convert_charrefs=True)
            self.skip, self.parts = 0, []

        def handle_starttag(self, tag, attrs):
            if tag in ("style", "title", "script"):
                self.skip += 1

        def handle_endtag(self, tag):
            if tag in ("style", "title", "script"):
                self.skip -= 1

        def handle_data(self, data):
            if not self.skip:
                self.parts.append(data)

    parser = Text()
    parser.feed(page)
    return " ".join(parser.parts)


def printed_words(text: str) -> str:
    """Текст без пробелов, без символов вне основной плоскости (их нет в шрифте) и без даты сборки."""
    text = "".join(ch for ch in "".join(text.split()) if ord(ch) <= 0xFFFF)
    text = re.sub(r"Сгенерировано:[0-9T:.\-]+", "Сгенерировано:", text)
    # Порядок персонажей у Python не задан (связь без order_by, зависит от плана запроса): сравниваем без него.
    head, sep, rest = text.rpartition("5.Персонажи")  # последнее: первое — в оглавлении
    if sep:
        section, tail_sep, tail = rest.partition("6.Заметки")
        chunks = re.split(r"(?=Бран|Искра)", section)
        text = head + sep + chunks[0] + "".join(sorted(chunks[1:])) + tail_sep + tail
    return text


async def test_scenario_pdf_matches_python(server, monkeypatch):
    """PDF сценария на Go: те же разделы и тексты, что в странице, которую Python отдаёт WeasyPrint, с тайнами
    мастера и без них; доступ и ошибки — как у Python."""
    from sqlalchemy.ext.asyncio import AsyncSession, create_async_engine
    from app.infrastructure import pdf_export

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    twins = {"мастер": Twin(gm), "чужой": Twin(other), "игрок": Twin(player)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    engine = create_async_engine(stand.pg_dsn(stand.TEST_DB).replace("postgresql://", "postgresql+asyncpg://"))
    pages: list[str] = []

    class Page:
        def __init__(self, string: str, base_url: str) -> None:
            pages.append(string)

        def write_pdf(self) -> bytes:
            return b"%PDF"

    monkeypatch.setattr(pdf_export, "HTML", Page)
    try:
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        await enrich_for_clone(conn, prep)
        s = uuid.UUID(prep.id)
        await conn.execute("""UPDATE location SET description_for_master = 'Под <b>полом</b> клад &amp; кости
вторая строка', tags = '["тёмное", "сырое"]' WHERE id = $1""", uuid.UUID(prep.places["пещера"]))
        await conn.execute("""UPDATE note SET allowed_character_shown_json = $2 WHERE id = $1""",
                           uuid.UUID(prep.notes["Слух"]), json.dumps([prep.heroes["Бран"]]))
        await conn.execute("UPDATE player_character SET short_desc = 'Воин', story = 'Из <i>деревни</i>' WHERE id = $1",
                           uuid.UUID(prep.heroes["Бран"]))
        # Лишняя локация, родитель которой в другом сценарии: Python ставит её в корень.
        far = (await gm.post("/scenarios", {"name": "Чужой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        await conn.execute("INSERT INTO location (id, name, scenario_id, parent_location_id) VALUES ($1, 'Сирота', $2, $3)",
                           uuid.uuid4(), s, uuid.UUID(await world.add_place(gm, far, "Далёкое")))
        base = f"/scenarios/{prep.id}/export/pdf"
        for include in (None, "false", "1"):
            params = {} if include is None else {"include_master": include}
            go = await gm.http.get(base, params=params)
            assert go.status_code == 200 and go.headers["content-type"] == "application/pdf", go.text[:300]
            assert go.headers["content-disposition"] == f'attachment; filename="scenario_{prep.id}.pdf"'
            assert go.content.startswith(b"%PDF")
            pages.clear()
            async with AsyncSession(engine) as db:
                await pdf_export.ScenarioPDFExporter(str(stand.APP_ROOT / "templates" / "pdf")).export_scenario(
                    db, s, include != "false")
            want, got = printed_words(html_text(pages[0])), printed_words(pdf_text(go.content))
            assert got == want, f"include_master={include}:\n{differ(got, want)}"
            assert ("тайна:Лес" in got) == (include != "false")
        # У DW блоков для PDF нет, у Gumshoe есть: таблицы, метки и подписи от правил.
        await conn.execute("UPDATE scenario SET rule_id_str = 'gumshoe' WHERE id = $1", s)
        await conn.execute("""UPDATE game_item SET data = '{"tags": ["острый", "старый"]}' WHERE id = $1""", uuid.UUID(prep.items["Меч"]))
        await conn.execute("""UPDATE npc SET data = '{"armor": 1, "threshold": 4, "attacks": [{"name": "Укус", "damage": "+1"}]}'
                              WHERE id = $1""", uuid.UUID(prep.npcs["Волк"]))
        go = await gm.http.get(base)
        pages.clear()
        async with AsyncSession(engine) as db:
            await pdf_export.ScenarioPDFExporter(str(stand.APP_ROOT / "templates" / "pdf")).export_scenario(db, s, True)
        want, got = printed_words(html_text(pages[0])), printed_words(pdf_text(go.content))
        assert got == want, f"gumshoe:\n{differ(got, want)}"
        assert "Броня:1|Порогпопадания:4АтакаНавыкУронУкус" in got and "острыйстарый" in got, got
        for who, twin in twins.items():
            for what, path in {"нет сценария": f"/scenarios/{uuid.uuid4()}/export/pdf", "не id": "/scenarios/abc/export/pdf",
                               "кривой флаг": f"{base}?include_master=может", "всё криво": "/scenarios/abc/export/pdf?include_master=x",
                               "свой": base}.items():
                go, py = await twin.both("GET", path)
                if go.status_code == 200 and py.status_code == 200:
                    assert go.headers["content-disposition"] == py.headers["content-disposition"]
                    continue
                same(go, py, f"{who}: {what}")
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.get(base)).status_code == 401
    finally:
        await engine.dispose()
        await conn.close()
        for tw in twins.values():
            await tw.close()
        for p in (gm, other, player):
            await p.close()


async def test_python_edges_answer_like_python(server):
    """Редкие края, которые с Python отдаются ему. Без Python (CORE_PYTHON=off) Go отвечает сам — так же."""
    table = await world.Table(server).gather()
    twin = Twin(table.gm)
    try:
        prep = table.prep.id
        for what, body in {"null": {"prep_scenario_id": None},
                           "null и не строка": {"prep_scenario_id": None, "name": 5, "launch_mode": None}}.items():
            same(*await twin.both("POST", "/launched-scenarios/launch", json=body), f"запуск: {what}")

        # Вложенную группу при выдаче доступа ручка не читает, pydantic проверяет только её вид.
        gid = str(uuid.uuid4())
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        try:
            await conn.execute("INSERT INTO master_group (id, name) VALUES ($1, $2)", uuid.UUID(gid), name("группа"))
        finally:
            await conn.close()
        base = {"master_group_id": gid, "scenario_id": prep, "permission": "read"}
        groups = {"не объект": 5, "пустая": {}, "без id": {"name": "x"}, "id null": {"name": 1, "id": None},
                  "users не список": {"name": "x", "id": gid, "users": 3}, "users: число": {"name": "x", "id": gid, "users": [1]},
                  "users: null": {"name": "x", "id": gid, "users": None},
                  "с ошибкой рядом": {"name": "x"}, "годная": {"name": "x", "id": gid, "users": []}}
        for what, group in groups.items():
            body = base | {"master_group": group}
            if what == "с ошибкой рядом":
                body = body | {"permission": None, "scenario_name": 5}
            same(*await twin.both("POST", f"/access_groups/scenarios/{prep}/groups", json=body), f"группа: {what}")

        # Путей, которых нет ни у Go, ни у Python: 404.
        for method, path in (("GET", f"/lobby/{uuid.uuid4()}/nope"), ("GET", f"/session/{uuid.uuid4()}/nope"),
                             ("GET", "/session-obs/ws/abc"), ("GET", "/totally/unknown"),
                             ("PUT", f"/applications/{uuid.uuid4()}/nope/{uuid.uuid4()}")):
            same(*await twin.both(method, path), f"{method} {path}")

        # Поиск по комнатам наблюдателя с сигмой: в конце слова Python пишет «ς».
        for search in ("ΟΔΟΣ", "ΣΑΣ", "ας"):
            same(*await twin.both("GET", "/session-obs/rooms", params={"search": search}), f"комнаты: {search}")
    finally:
        await twin.close()
