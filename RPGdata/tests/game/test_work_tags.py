"""Рабочие теги редактора и теги фронтов."""

from __future__ import annotations

import json
from urllib.parse import quote

import pytest
import world

pytestmark = pytest.mark.asyncio


def _members(front: dict) -> set[tuple[str, str]]:
    return {(m["entity_type"], m["entity_id"]) for m in front["members"]}


async def test_work_tags_and_front_tags(server):
    before = server.tracebacks()
    table = world.Table(server)
    try:
        await table.gather()
        gm, sid = table.gm, table.prep.id
        swiss = (await gm.post(f"/scenarios/{sid}/tags", {"key": "Швейцария", "label": "Швейцария"}))["key"]
        front = await gm.post(f"/scenarios/{sid}/fronts", {"name": "Культ"})
        tags = await gm.get(f"/scenarios/{sid}/tags")
        front_tag = next(t["key"] for t in tags if t["kind"] == "front")

        # Мастер работает над «Швейцарией» и фронтом: новый NPC получает оба тега и входит во фронт.
        work = f"{sid} {quote(swiss)},{quote(front_tag)},{quote('нет-такого')}"
        made = await gm.http.post(f"/scenarios/{sid}/npcs", headers={"X-Work-Tags": work}, data={"data": json.dumps({
            "name": "Жрец", "description_for_master": "", "description_for_players": "", "force": True,
            "data": {"hp": 6, "max_hp": 6}})})
        assert made.status_code < 300, made.text
        priest = made.json()["npc"]
        assert set(priest["tags"]) == {swiss, front_tag}, "чужие ключи не ставятся"
        front = await gm.get(f"/scenarios/{sid}/fronts/{front['id']}")
        assert _members(front) == {("npc", priest["id"])}

        # Без заголовка теги не ставятся.
        plain = await world.add_npc(gm, sid, "Прохожий")
        npcs = {n["id"]: n for n in await gm.get(f"/scenarios/{sid}/npcs")}
        assert not npcs[plain].get("tags")

        # Несколько объектов разом.
        sword, bow = table.prep.items["Меч"], table.prep.items["Лук"]
        front = await gm.post(f"/scenarios/{sid}/fronts/{front['id']}/members/bulk", {"members": [
            {"entity_type": "item", "entity_id": sword}, {"entity_type": "item", "entity_id": bow}]})
        assert _members(front) == {("npc", priest["id"]), ("item", sword), ("item", bow)}

        # Тег сняли — объект вышел из фронта.
        done = await gm.http.put(f"/scenarios/{sid}/npcs/{priest['id']}", data={"data": json.dumps({
            "name": "Жрец", "description_for_master": "", "description_for_players": "", "force": True,
            "data": {"hp": 6, "max_hp": 6}, "tags": [swiss]})})
        assert done.status_code < 300, done.text
        front = await gm.get(f"/scenarios/{sid}/fronts/{front['id']}")
        assert _members(front) == {("item", sword), ("item", bow)}

        # Убрали из фронта обычной кнопкой — тег тоже ушёл, повторного участника нет.
        member = next(m for m in front["members"] if m["entity_id"] == sword)
        done = await gm.http.delete(f"/scenarios/{sid}/fronts/{front['id']}/members/{member['id']}")
        assert done.status_code < 300, done.text
        assert _members(done.json()) == {("item", bow)}
        again = await gm.post(f"/scenarios/{sid}/fronts/{front['id']}/members", {"entity_type": "item", "entity_id": sword})
        assert _members(again) == {("item", sword), ("item", bow)}

        # Фронт удалили: его тег уходит и с объектов, и из пула сценария.
        done = await gm.http.delete(f"/scenarios/{sid}/fronts/{front['id']}")
        assert done.status_code == 204, done.text
        items = {i["id"]: i for i in await gm.get(f"/scenarios/{sid}/items")}
        assert front_tag not in (items[sword].get("tags") or []) and front_tag not in (items[bow].get("tags") or [])
        assert front_tag not in {t["key"] for t in await gm.get(f"/scenarios/{sid}/tags")}
    finally:
        await table.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()
