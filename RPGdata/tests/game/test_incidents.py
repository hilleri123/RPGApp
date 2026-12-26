"""Журнал происшествий ядра: чего Go не умеет — записано вместе с сообщением и состоянием игры."""

from __future__ import annotations

import uuid

import asyncpg
import pytest
import stand
from stand import eventually

pytestmark = pytest.mark.asyncio


async def test_refused_action_is_recorded_with_snapshot(table):
    t = table
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(t.gm.id))
    finally:
        await conn.close()

    # Журнал — только админу.
    assert (await t.p1.http.get("/admin/incidents")).status_code == 403
    assert (await t.p1.http.post("/admin/incidents/report")).status_code == 403

    mark = uuid.uuid4().hex
    for _ in range(2):
        answer = await t.m.ack(await t.m.send("dance_party", steps=3, mark=mark))
        assert not answer["ok"] and answer.get("failed"), answer

    async def recorded() -> dict | None:
        got = await t.gm.http.get("/admin/incidents", params={"session_id": t.session_id, "kind": "gap"})
        if got.status_code != 200:
            return None
        mine = [i for i in got.json() if i["message"] == "нет у Go: действие" and i["count"] == 2]
        return mine[0] if mine else None

    # Пишется в фоне, одинаковое за час — одна строка со счётчиком.
    row = await eventually(recorded, what="происшествие в журнале")
    assert row["session_id"] == t.session_id and row["user_id"] == t.gm.id and row["has_snapshot"], row
    assert "snapshot" not in row and "request" not in row, "в списке слепка нет, только в карточке"

    full = (await t.gm.http.get(f"/admin/incidents/{row['id']}")).json()
    assert full["request"]["msg_type"] == "dance_party" and full["request"]["mark"] == mark, full["request"]
    assert full["detail"]["msg_type"] == "dance_party" and full["detail"]["role"] == "master", full["detail"]
    snap = full["snapshot"]
    assert snap["game_session"]["id"] == t.session_id and snap["game_session"]["status"] == "active", snap.keys()
    assert snap["world_key"] == f"launched:{t.launched_id}" and snap["world"], "мир игры из Redis"
    assert (await t.gm.http.get(f"/admin/incidents/{uuid.uuid4()}")).status_code == 404

    # Сводка: на стенде INCIDENT_ALERTS=off, в Telegram ничего не уходит, но собрать её можно.
    report = await t.gm.http.post("/admin/incidents/report")
    assert report.status_code == 200, report.text
    text = report.json()["text"]
    assert report.json()["sent"] is False and text.startswith("Сводка ядра"), text
    assert "нет у Go" in text and "Игр идёт:" in text and "правила ок" in text, text
