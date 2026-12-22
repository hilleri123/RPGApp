"""Фикстуры живой игры. Сервер один на прогон, стол — новый на каждый тест."""

from __future__ import annotations

import sys
from pathlib import Path

import pytest
import pytest_asyncio

sys.path.insert(0, str(Path(__file__).parent))

import stand  # noqa: E402
import world  # noqa: E402


@pytest.fixture(scope="session")
def server():
    if not stand.services_available():
        pytest.skip("нужны Postgres, Redis и RabbitMQ из compose.dev.yml")
    server = stand.Server()
    server.prepare()
    server.start()
    yield server
    server.stop(front=True)


@pytest_asyncio.fixture
async def table(server):
    """Стол за игрой. После теста в логе сервера не должно прибавиться исключений."""
    before = server.tracebacks()
    table = world.Table(server)
    try:
        await table.gather()
        await table.start()
        yield table
    finally:
        await table.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()
