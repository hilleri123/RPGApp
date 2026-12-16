"""Очередь записи: порядок прихода, вложенность, освобождение."""

import asyncio
from contextvars import Context

import app.main  # noqa: F401  — порядок импорта пакета
import pytest
from app.managers.session import locks

pytestmark = pytest.mark.asyncio


class _Redis:
    def __init__(self):
        self.store = {}

    async def set(self, key, value, nx=False, px=None):
        if nx and key in self.store:
            return None
        self.store[key] = value
        return True

    async def eval(self, _script, _n, key, token):
        if self.store.get(key) == token:
            del self.store[key]
        return 1


@pytest.fixture(autouse=True)
def redis(monkeypatch):
    fake = _Redis()
    monkeypatch.setattr(locks, "redis_client", fake)
    return fake


async def test_first_come_first_served():
    order = []

    async def one(n):
        async with locks.session_writer("launched:1"):
            order.append(n)
            await asyncio.sleep(0.001)

    await asyncio.gather(*(one(n) for n in range(50)))
    assert order == list(range(50))


async def test_tables_do_not_wait_for_each_other():
    async with locks.session_writer("launched:1"):
        async def neighbour():
            async with locks.session_writer("launched:2"):
                return True
        assert await asyncio.wait_for(asyncio.create_task(neighbour()), 0.5)


async def test_nested_entry_passes_even_under_another_table():
    async with locks.session_writer("launched:1"):
        async with locks.session_writer("launched:2"):
            async with locks.session_writer("launched:1"):
                pass


async def test_stuck_queue_gives_up_and_recovers(monkeypatch):
    monkeypatch.setattr(locks, "QUEUE_WAIT_SECONDS", 0.05)

    async def late():
        async with locks.session_writer("launched:1"):
            pass

    async with locks.session_writer("launched:1"):
        with pytest.raises(locks.SessionLockTimeout):
            await asyncio.create_task(late(), context=Context())
    await asyncio.wait_for(late(), 0.5)


async def test_failed_action_frees_the_queue(redis):
    with pytest.raises(ValueError):
        async with locks.session_writer("launched:1"):
            raise ValueError
    assert not redis.store

    async def next_one():
        async with locks.session_writer("launched:1"):
            return True
    assert await asyncio.wait_for(next_one(), 0.5)
