"""Сокеты разделены по комнатам: рассылка одного лобби/сессии не уходит в другое."""

from __future__ import annotations

import uuid

import pytest
from starlette.websockets import WebSocketState

import app.main  # noqa: F401  (resolves circular imports)
from app.managers.connection_manager import lobby_sockets, session_sockets
from app.services.change_scheduler import ChangeScheduler


class _FakeSocket:
    client_state = WebSocketState.CONNECTED

    def __init__(self) -> None:
        self.sent: list[dict] = []

    async def send_json(self, data):
        self.sent.append(data)

    async def close(self, code: int = 1000):
        self.client_state = WebSocketState.DISCONNECTED


@pytest.mark.asyncio
async def test_lobby_broadcast_stays_in_its_lobby():
    user = uuid.uuid4()
    room_a, room_b = lobby_sockets(uuid.uuid4()), lobby_sockets(uuid.uuid4())
    ws_a, ws_b = _FakeSocket(), _FakeSocket()
    await room_a.connect(user, ws_a)
    await room_b.connect(user, ws_b)
    await room_a.send_json(user, {"msg_type": "lobby_closed"})
    assert ws_a.sent == [{"msg_type": "lobby_closed"}]
    assert ws_b.sent == []


@pytest.mark.asyncio
async def test_session_room_ignores_id_spelling():
    sid, user = uuid.uuid4(), uuid.uuid4()
    room = session_sockets(str(sid).upper())
    await room.connect(user, _FakeSocket())
    assert session_sockets(sid).is_online(user)


@pytest.mark.asyncio
async def test_newcomer_hears_everyone_after_the_last_one_left():
    sid, ws = uuid.uuid4(), _FakeSocket()
    leaving, coming = session_sockets(sid), session_sockets(sid)
    gone, user = uuid.uuid4(), uuid.uuid4()
    old = _FakeSocket()
    await leaving.connect(gone, old)
    # Обработчик новичка уже взял комнату, но ещё проверяет вход, а последний как раз выходит.
    await leaving.disconnect(gone, old)
    del leaving
    await coming.connect(user, ws)
    await session_sockets(sid).send_json(user, {"msg_type": "session_update"})
    assert ws.sent == [{"msg_type": "session_update"}]


def test_second_tab_keeps_earlier_cursor():
    sched = ChangeScheduler()
    sid, uid = uuid.uuid4(), uuid.uuid4()
    sched.watch(sid, uid, "player", 10)
    sched.watch(sid, uid, "player", 25)
    assert sched.watches[(sid, uid)].cursor == 10
