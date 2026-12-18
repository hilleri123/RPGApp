"""Очередь записи в игру (BE-16).

Снаружи пользуйтесь `session_writer`: он допускает вложенные вызовы.

Порядок держит очередь в памяти процесса: кто раньше пришёл, тот раньше и пишет.
Через неё идут и сокет, и правки по HTTP (`app.services.live_queue`). Блокировка
в Redis остаётся страховкой на случай второго процесса: сама по себе она порядка
не даёт, ждущие опрашивают её, и первым проходит тот, кому повезло.

Список действий хранится в Redis одним JSON-массивом, а `submit_action_step`,
`patch_action_step` и `cancel_action` работают по схеме read-modify-write: читают
весь список, меняют элемент в памяти, пишут массив целиком. Два одновременных
submit-а от разных игроков в один ход (`perform_move` — штатный случай) дают
потерянную запись: последний записавший затирает соседа.

Блокировка захватывается через `SET NX PX` — атомарно и с TTL, чтобы упавший
воркер не оставил сессию заблокированной навсегда. Снимается только собственный
захват: сравнение токена и удаление выполняются одним скриптом, иначе можно
снять чужую блокировку, взятую после истечения TTL.
"""

from __future__ import annotations

import asyncio
import time
from contextlib import asynccontextmanager
from contextvars import ContextVar
from uuid import uuid4
from weakref import WeakValueDictionary

from app.infrastructure.redis_service import redis_client
from app.logger import logger

# TTL с запасом на обработку хода: сервису правил на него отведено 2 секунды
# (TURN_SECONDS в app/rules/client.py).
LOCK_TTL_MS = 10_000
# Дольше срока блокировки: захват упавшего процесса успеет истечь сам.
LOCK_WAIT_SECONDS = LOCK_TTL_MS / 1000 + 2
QUEUE_WAIT_SECONDS = 30.0
_POLL_INTERVAL = 0.02

_RELEASE_IF_MINE = """
if redis.call('get', KEYS[1]) == ARGV[1] then
    return redis.call('del', KEYS[1])
end
return 0
"""


class SessionLockTimeout(RuntimeError):
    """Захватить блокировку за отведённое время не удалось."""


@asynccontextmanager
async def session_write_lock(
    session_key: str,
    *,
    ttl_ms: int = LOCK_TTL_MS,
    wait_seconds: float = LOCK_WAIT_SECONDS,
):
    lock_key = f"lock:{session_key}"
    token = uuid4().hex
    deadline = time.monotonic() + wait_seconds

    while not await redis_client.set(lock_key, token, nx=True, px=ttl_ms):
        if time.monotonic() >= deadline:
            raise SessionLockTimeout(f"session write lock is busy: {session_key}")
        await asyncio.sleep(_POLL_INTERVAL)

    try:
        yield
    finally:
        try:
            await redis_client.eval(_RELEASE_IF_MINE, 1, lock_key, token)
        except Exception:
            # Блокировка всё равно истечёт по TTL — ронять из-за этого запрос,
            # который уже отработал, смысла нет.
            logger.exception("не удалось снять блокировку %s", lock_key)


# Очередь живёт, пока её кто-то держит или ждёт.
_queues: WeakValueDictionary[str, asyncio.Lock] = WeakValueDictionary()


@asynccontextmanager
async def _turn(session_key: str):
    """Дождаться своей очереди. asyncio.Lock будит ждущих строго по порядку прихода."""
    queue = _queues.get(session_key)
    if queue is None:
        queue = _queues[session_key] = asyncio.Lock()
    try:
        async with asyncio.timeout(QUEUE_WAIT_SECONDS):
            await queue.acquire()
    except TimeoutError:
        raise SessionLockTimeout(f"session queue is stuck: {session_key}") from None
    try:
        yield
    finally:
        queue.release()


class _Held:
    """Захват, который уже держит текущее действие. Гаснет вместе с блокировкой:
    фоновая задача, запущенная изнутри, наследует контекст, но не саму очередь."""

    def __init__(self, session_key: str) -> None:
        self.session_key = session_key
        self.active = True


_held: ContextVar[tuple[_Held, ...]] = ContextVar("session_writer_held", default=())


@asynccontextmanager
async def session_writer(session_key: str):
    """Одно действие над сессией за раз, в порядке прихода.

    Сцены, игроки, плеер, отправки — всё это списки, которые читаются и пишутся
    целиком. Пока очередь стояла только у ходов, громкость, сдвинутая в момент
    перехода, возвращала персонажа в прежнюю сцену.
    """
    mine = _held.get()
    if any(held.active and held.session_key == session_key for held in mine):
        yield
        return

    async with _turn(session_key), session_write_lock(session_key):
        held = _Held(session_key)
        token = _held.set((*mine, held))
        try:
            yield
        finally:
            held.active = False
            _held.reset(token)
