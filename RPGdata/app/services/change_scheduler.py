"""Шедулер процесса: раз в тик читает журнал и шлёт пачку id в свои сокеты."""

from __future__ import annotations

import asyncio
import time
from dataclasses import dataclass, field
from uuid import UUID

from sqlalchemy import or_, select

from app.infrastructure.database import AsyncSessionLocal
from app.logger import logger
from app.models.object_change import ObjectChange

TICK_SEC = 0.1

# Номер строки журнала выдаётся до фиксации транзакции: строка 5 может появиться
# позже строки 6. Пропущенные номера ждём столько, потом считаем их откатом.
GAP_WAIT_SEC = 10.0
_GAP_LIMIT = 1000

# Сокеты стола держит ядро на Go: журнал им шлёт оно, а о правке стола узнаёт по этому каналу.
ZONES_DIRTY = "core:zones_dirty"
_publishing: set[asyncio.Task] = set()


async def _publish_dirty(session_id: UUID) -> None:
    from app.infrastructure.redis_service import redis_client

    try:
        await redis_client.publish(ZONES_DIRTY, str(session_id))
    except Exception:
        logger.exception("правка стола не передана ядру на Go")


# Таблицы сущностей сценария: только их правка делает кэш get_inner() устаревшим.
# Сцены, действия, журнал и строки зоны живут в своих таблицах сессии.
ENTITY_TYPES = frozenset(
    {"player_character", "npc", "game_item", "location", "obstacle", "note", "story_beat", "inventory"}
)


def entities_changed(rows) -> bool:
    return any(row.object_type in ENTITY_TYPES and row.op not in ("gone", "appeared") for row in rows)


def inventory_changed(rows) -> bool:
    """Изменился ли сам инвентарь, а не чья-то зона видимости.

    gone/appeared пишет пересборка зоны. Если реагировать на них, пересборка
    будит себя же: так шла петля по инвентарю несколько раз в секунду.
    """
    return any(row.object_type == "inventory" and row.op not in ("gone", "appeared") for row in rows)


def entities_created(rows) -> bool:
    """Появился ли новый объект сценария: его ещё нет ни в одной зоне."""
    return any(
        row.object_type in ENTITY_TYPES and row.version == 1 and row.op not in ("gone", "appeared")
        for row in rows
    )


@dataclass
class _Watch:
    session_id: UUID
    user_id: UUID
    role: str
    cursor: int = 0
    # Сокет открыло ядро на Go за своим клиентом: зону и журнал ему ведёт Go.
    relayed: bool = False


@dataclass
class ChangeScheduler:
    watches: dict[tuple[UUID, UUID], _Watch] = field(default_factory=dict)
    dirty_sessions: set[UUID] = field(default_factory=set)
    _task: asyncio.Task | None = None
    _cursor_ready: bool = False
    _top: int = 0
    _gaps: dict[int, float] = field(default_factory=dict)

    def mark_dirty(self, session_id: UUID | str) -> None:
        sid = UUID(str(session_id))
        self.dirty_sessions.add(sid)
        try:
            task = asyncio.get_running_loop().create_task(_publish_dirty(sid))
        except RuntimeError:
            return
        _publishing.add(task)
        task.add_done_callback(_publishing.discard)

    def watch(
        self, session_id: UUID | str, user_id: UUID | str, role: str, cursor: int, relayed: bool = False
    ) -> None:
        key = (UUID(str(session_id)), UUID(str(user_id)))
        existing = self.watches.get(key)
        if existing is not None:
            # Вторая вкладка того же человека: не перескакиваем курсор вперёд,
            # иначе первая потеряет ещё не доставленные изменения.
            existing.cursor = min(existing.cursor, cursor)
            existing.role = role
            # Хоть один сокет мимо Go — журнал шлём сами; Go свой пакет отбросит.
            existing.relayed = existing.relayed and relayed
            return
        self.watches[key] = _Watch(session_id=key[0], user_id=key[1], role=role, cursor=cursor, relayed=relayed)

    def unwatch(self, session_id: UUID | str, user_id: UUID | str) -> None:
        self.watches.pop((UUID(str(session_id)), UUID(str(user_id))), None)

    def _note_gaps(self, ids: list[int]) -> set[int]:
        """Запомнить пропущенные номера и вернуть те, что нашлись с опозданием."""
        now = time.monotonic()
        late = {row_id for row_id in ids if row_id in self._gaps}
        for row_id in late:
            del self._gaps[row_id]
        for row_id in [key for key, deadline in self._gaps.items() if deadline < now]:
            del self._gaps[row_id]
        top = max(ids, default=0)
        if self._top and 0 < top - self._top <= _GAP_LIMIT:
            got = set(ids)
            for row_id in range(self._top + 1, top):
                if row_id not in got:
                    self._gaps[row_id] = now + GAP_WAIT_SEC
        self._top = max(self._top, top)
        return late

    def start(self) -> None:
        if self._task is None:
            self._task = asyncio.create_task(self._loop())

    async def stop(self) -> None:
        if self._task is not None:
            self._task.cancel()
            try:
                await self._task
            except asyncio.CancelledError:
                pass
            self._task = None

    async def _loop(self) -> None:
        while True:
            try:
                await asyncio.sleep(TICK_SEC)
                # Пересборка зоны сама пишет в журнал, что появилось и ушло.
                # Отправляем это сразу, а не через такт: сцена открывается быстрее.
                if await self.tick():
                    await self.tick()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("change scheduler tick failed")

    async def tick(self) -> bool:
        """Один проход. True — пересобраны зоны, в журнале могли появиться новые строки."""
        if not self.watches:
            return False
        floor = min(watch.cursor for watch in self.watches.values())
        async with AsyncSessionLocal() as db:
            rows = (
                await db.execute(
                    select(ObjectChange)
                    .where(
                        or_(ObjectChange.id > floor, ObjectChange.id.in_(list(self._gaps)))
                        if self._gaps
                        else ObjectChange.id > floor
                    )
                    .order_by(ObjectChange.id)
                    .limit(500)
                )
            ).scalars().all()
        late = self._note_gaps([int(row.id) for row in rows])
        if not rows and not self.dirty_sessions:
            return False
        from app.managers import session_manager
        from app.managers.connection_manager import session_sockets
        from app.services.visibility_service import load_visible_keys, rebuild_for_user

        if entities_changed(rows):
            for sid in {watch.session_id for watch in self.watches.values()}:
                manager = session_manager.managers.get(str(sid))
                if manager is not None:
                    await manager.drop_entity_cache()

        pending = set(self.dirty_sessions)
        self.dirty_sessions.clear()
        zones_moved = inventory_changed(rows) or entities_created(rows)
        rebuilt = False
        for watch in list(self.watches.values()):
            if watch.relayed:
                continue
            if watch.session_id in pending or zones_moved:
                await rebuild_for_user(watch.session_id, watch.user_id, watch.role)
                rebuilt = True
        if not rows:
            return rebuilt
        newest = int(rows[-1].id)

        visible_cache: dict[tuple[UUID, UUID], set[tuple[str, UUID]]] = {}
        for watch in list(self.watches.values()):
            mine = [row for row in rows if int(row.id) > watch.cursor or int(row.id) in late]
            watch.cursor = max(watch.cursor, newest)
            if not mine or watch.relayed:
                continue
            key = (watch.session_id, watch.user_id)
            if key not in visible_cache:
                visible_cache[key] = await load_visible_keys(watch.session_id, watch.user_id)
            zone = visible_cache[key]
            batch = []
            for row in mine:
                in_zone = (row.object_type, row.object_id) in zone
                if row.op == "gone":
                    # gone пишется при пересборке зоны одного человека, а в строке
                    # журнала нет, чьей. Если объект в моей зоне, он ушёл не от меня:
                    # иначе мастер терял НПС и сцены, которые ушли из зоны игрока.
                    if row.session_id != watch.session_id or in_zone:
                        continue
                elif not in_zone:
                    continue
                batch.append(
                    {
                        "object_type": row.object_type,
                        "object_id": str(row.object_id),
                        "version": row.version,
                        "op": row.op,
                        "changed_at": row.changed_at.isoformat() if row.changed_at else None,
                    }
                )
            if not batch:
                continue
            await session_sockets(watch.session_id).send_json(
                watch.user_id,
                {
                    "msg_type": "object_changes",
                    "session_id": str(watch.session_id),
                    "changes": batch,
                },
            )
        return rebuilt


scheduler = ChangeScheduler()


async def current_change_cursor() -> int:
    async with AsyncSessionLocal() as db:
        from sqlalchemy import func

        value = (await db.execute(select(func.max(ObjectChange.id)))).scalar()
    return int(value or 0)
