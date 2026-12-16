"""События для transcript: не теряются, пока брокер лежит, и не мешают, когда лежит сам сервис."""

import uuid
from types import SimpleNamespace

import httpx
import pytest
from fastapi import HTTPException

import app.routes  # noqa: F401  # первым: дальше круговой импорт
from app.infrastructure import rabbitmq
from app.services import outbox
from app.services import transcript as service


class _Db:
    """Таблица событий: удалённое пропадает только после commit."""

    def __init__(self, rows):
        self.rows, self.doomed = rows, []

    async def __aenter__(self):
        self.doomed = []
        return self

    async def __aexit__(self, *_):
        return None

    async def execute(self, _):
        rows = list(self.rows)
        return SimpleNamespace(scalars=lambda: SimpleNamespace(all=lambda: rows))

    async def delete(self, row):
        self.doomed.append(row)

    async def commit(self):
        self.rows[:] = [row for row in self.rows if row not in self.doomed]


@pytest.mark.asyncio
async def test_events_wait_for_the_broker_in_order(monkeypatch):
    rows = [SimpleNamespace(id=i, event=outbox.SESSION_FINISHED, session_id=uuid.uuid4()) for i in range(3)]
    wanted, sent, alive = [str(row.session_id) for row in rows], [], [False]

    async def publish(event):
        if not alive[0] and sent:
            raise ConnectionError("брокер лёг")
        sent.append(event["session_id"])

    monkeypatch.setattr(rabbitmq, "publish_transcript_event", publish)
    monkeypatch.setattr(outbox, "AsyncSessionLocal", lambda: _Db(rows))
    with pytest.raises(ConnectionError):
        await outbox.flush()
    assert sent == wanted[:1] and len(rows) == 2, "ушедшее второй раз не шлём, остальное ждёт"
    alive[0] = True
    assert await outbox.flush() == 2
    assert sent == wanted and not rows


@pytest.mark.asyncio
async def test_silent_service_is_a_clear_answer_and_a_new_key_is_not_an_error(monkeypatch):
    stale = [True]

    async def own_token():
        return "stale" if stale[0] else "fresh"

    monkeypatch.setattr(service.auth_client, "own_token", own_token)
    monkeypatch.setattr(service.auth_client, "forget_token", lambda: stale.__setitem__(0, False))

    def silent(_):
        raise httpx.ConnectError("нет связи")

    with pytest.raises(HTTPException) as refused:
        await service.TranscriptClient(httpx.MockTransport(silent)).runs([uuid.uuid4()])
    assert refused.value.status_code == 503 and "не отвечает" in refused.value.detail

    def picky(request):
        return httpx.Response(200 if request.headers["authorization"] == "Bearer fresh" else 401, json={})

    assert await service.TranscriptClient(httpx.MockTransport(picky)).runs([uuid.uuid4()]) == {}
