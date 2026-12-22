"""Заготовка на Go отвечает как Python.

Один и тот же запрос уходит в дверь на Go и в Python напрямую. Где ответ создаёт
новый объект, сравнивается всё, кроме его id и версии карточки.
"""

from __future__ import annotations

import uuid
from typing import Any
from urllib.parse import quote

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
    assert shape(go, fresh=fresh) == shape(py, fresh=fresh), f"{what}:\nGo     {go.text[:600]}\nPython {py.text[:600]}"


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
