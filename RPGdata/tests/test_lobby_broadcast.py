"""Рассылки лобби: последним к человеку приходит последнее состояние."""

from __future__ import annotations

import asyncio
from types import SimpleNamespace

import pytest

import app.routes  # noqa: F401
from app.routes.websocket import lobby as route

pytestmark = pytest.mark.asyncio


async def test_slow_broadcast_does_not_bring_back_old_state(monkeypatch):
    state, got, pauses = {"room": ""}, [], [0.05, 0]

    async def payload(_lobby, _sockets):
        return dict(state)

    async def recipients():
        await asyncio.sleep(pauses.pop(0))
        return [SimpleNamespace(id="u")]

    async def send_json(_user_id, data):
        got.append(data["room"])

    monkeypatch.setattr(route, "lobby_payload", payload)
    lobby = SimpleNamespace(_lobby_key=lambda: "lobby:1", get_recipients=recipients)
    sockets = SimpleNamespace(send_json=send_json)

    first = asyncio.create_task(route.broadcast_lobby(lobby, sockets))
    await asyncio.sleep(0.01)
    state["room"] = "комната"
    await asyncio.gather(first, route.broadcast_lobby(lobby, sockets))
    assert got == ["", "комната"]
