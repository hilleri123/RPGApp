"""Брошенное лобби: два дня без входов и действий — и Redis его удаляет.

Ждать два дня тест не может, поэтому смотрит на срок ключа: каждое действие
человека ставит его заново, а чужой стук в закрытое лобби — нет.
"""

from __future__ import annotations

import pytest
import pytest_asyncio
import redis.asyncio as aioredis
import world
from stand import REDIS_DB, eventually

pytestmark = pytest.mark.asyncio

TWO_DAYS = 2 * 24 * 60 * 60


@pytest_asyncio.fixture
async def redis():
    client = aioredis.from_url(f"redis://redis:6379/{REDIS_DB}")
    yield client
    await client.aclose()


@pytest_asyncio.fixture
async def people(server):
    before = server.tracebacks()
    table = world.Table(server)
    try:
        await table.gather()
        yield table
    finally:
        await table.close()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()


def fresh(ttl: int) -> bool:
    return TWO_DAYS - 60 <= ttl <= TWO_DAYS


async def test_activity_keeps_lobby_and_silence_removes_it(people, redis):
    gm, p1 = people.gm, people.p1
    lobby = await gm.post("/lobby", {"name": "Брошенное", "max_players": 4})
    key = f"lobby:{lobby['id']}"
    assert fresh(await redis.ttl(key)), "новое лобби живёт два дня"

    # Вход продлевает.
    await redis.expire(key, 100)
    master = await gm.lobby(lobby["id"], "master")
    assert fresh(await redis.ttl(key)), "мастер зашёл — срок заново"

    # Посторонний стучится в закрытое лобби: это не активность.
    await redis.expire(key, 100)
    knock = await p1.lobby(lobby["id"], "user")
    assert knock.errors, "закрытое лобби постороннего не пускает"
    assert await redis.ttl(key) <= 100, "стук снаружи срок не продлевает"

    # Действие внутри продлевает.
    await master.send("invite_user", invite_user_id=p1.id)
    await eventually(lambda: any(u["id"] == p1.id for u in master.state.get("invited_users") or []), what="приглашён")
    assert fresh(await redis.ttl(key)), "действие мастера — срок заново"

    # Приглашение видно игроку в каталоге: оттуда его берёт колокольчик.
    row = next(x for x in await p1.get("/lobby") if x["id"] == lobby["id"])
    assert row["is_invited"] and p1.id not in row["member_ids"]

    # Тишина: срок вышел — лобби нет ни в Redis, ни в каталоге.
    await redis.expire(key, 1)
    await eventually(lambda: _gone(redis, key), timeout=5, what="ключ истёк")
    assert all(x["id"] != lobby["id"] for x in await gm.get("/lobby"))

    # Вкладка осталась открытой: следующее действие получает «лобби закрыто», а не ошибку.
    await master.send("set_lobby_open", is_open=True)
    await eventually(lambda: master.reader.done(), what="сокет закрыт")


async def _gone(redis, key: str) -> bool:
    return await redis.exists(key) == 0
