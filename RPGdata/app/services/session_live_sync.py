"""Push live session WS updates after REST edits to session scenario snapshots."""

from __future__ import annotations

import asyncio
from contextvars import Context
from typing import Coroutine
from uuid import UUID

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.logger import logger


_sending: set[asyncio.Task] = set()


def _send_later(sending: Coroutine) -> None:
    """Рассылка не держит очередь: иначе медленный телефон одного игрока остановил бы весь стол."""
    async def run() -> None:
        try:
            await sending
        except Exception:
            logger.exception("рассылка после правки по HTTP не удалась")

    # Чистый контекст: задача не должна считать себя внутри чужой очереди.
    task = asyncio.create_task(run(), context=Context())
    _sending.add(task)
    task.add_done_callback(_sending.discard)


async def _active_sessions(db: AsyncSession, scenario_id: UUID) -> list[models.GameSession]:
    return list(
        (
            await db.execute(
                select(models.GameSession).where(
                    models.GameSession.scenario_id == scenario_id,
                    models.GameSession.is_active.is_(True),
                )
            )
        ).scalars().all()
    )


async def assert_not_in_play(
    db: AsyncSession,
    scenario: models.Scenario,
    *,
    location_id: UUID | None = None,
    character_id: UUID | None = None,
) -> None:
    """Не даёт удалить локацию открытой сцены или персонажа, за которого сейчас играют."""
    if not scenario.is_session_snapshot:
        return
    from app.managers.session_manager import session_manager

    for gs in await _active_sessions(db, scenario.id):
        sm = await session_manager.ensure_manager(str(gs.id))
        if not await sm.session_exists():
            continue
        inner = await sm.get_inner()
        # Пустую подсцену стол завёл сам вслед за подлокацией: она уйдёт вместе с ней.
        if location_id and any(
            s.location_id == location_id and (s.in_top_row or s.character_ids) for s in inner.scenes or []
        ):
            raise ValueError("На этой локации открыта сцена. Сначала закройте сцену.")
        if character_id and any(p.character_id == character_id for p in inner.players or []):
            raise ValueError("За этого персонажа сейчас играют. Сначала дайте игроку другого.")


async def notify_session_snapshot_entity_change(
    db: AsyncSession,
    scenario_id: UUID,
    fields: list[str],
    *,
    deleted_id: UUID | None = None,
) -> None:
    """Invalidate entity cache and broadcast session_update for active sessions on this snapshot."""
    if not fields:
        return

    scenario = await db.get(models.Scenario, scenario_id)
    if not scenario or not scenario.is_session_snapshot:
        return

    sessions = await _active_sessions(db, scenario_id)
    if not sessions:
        return

    from app.managers.connection_manager import session_sockets
    from app.managers.session import JOURNAL_FIELDS
    from app.managers.session_manager import session_manager


    for gs in sessions:
        sid = str(gs.id)
        try:
            sm = await session_manager.ensure_manager(sid)
            if not await sm.session_exists():
                continue
            await sm.invalidate_entity_cache()
            extra: list[str] = []
            async with sm.writing():
                if deleted_id is not None:
                    await sm.forget_object(deleted_id)
                if "locations" in fields and hasattr(sm, "sync_subscenes_from_locations"):
                    if await sm.sync_subscenes_from_locations():
                        extra.append("scenes")
                if "notes" in fields and hasattr(sm, "sync_dispatches_after_notes_change"):
                    extra.extend(await sm.sync_dispatches_after_notes_change())
            # Сами объекты уходят журналом. Раньше правка одного НПС слала
            # каждому за столом полные списки НПС и сцен.
            rest = [name for name in dict.fromkeys([*fields, *extra]) if name not in JOURNAL_FIELDS]
            if rest:
                _send_later(sm.push_entity_updates(session_sockets(sid), rest))
        except Exception:
            logger.exception("notify_session_snapshot_entity_change failed session=%s", sid)


# Ядро на Go правит запущенные сценарии само и сообщает сюда: столы держит пока Python.
CORE_CHANGES = "core:scenario_changed"
# Часть действий стола ядро на Go выполняет само, а сокеты держит пока Python.
CORE_SESSION_CHANGES = "core:session_changed"
# Поля сессии из строк сценария: их Python держит снимком в памяти.
SCENARIO_ENTITY_FIELDS = frozenset({"characters", "npcs", "items", "locations", "obstacles", "notes", "story_beats"})


async def notify_session_action(session_id: str, fields: list[str]) -> None:
    """Действие стола выполнило ядро на Go: то же, что сокет делает после своего действия.

    Зоны пересобирает шедулер, списки без журнала и наблюдатели получают свой пакет.
    """
    from app.managers import ChannelKey, observer_channels
    from app.managers.connection_manager import session_sockets
    from app.managers.session import JOURNAL_FIELDS
    from app.managers.session_manager import session_manager
    from app.services.change_scheduler import scheduler

    scheduler.mark_dirty(session_id)
    sm = session_manager.managers.get(session_id)
    if sm is None or not await sm.session_exists():
        return
    if set(fields) & SCENARIO_ENTITY_FIELDS:
        # Go поменял строки сценария: прежний снимок объектов в памяти устарел.
        await sm.drop_entity_cache()
    rest = [name for name in dict.fromkeys(fields) if name not in JOURNAL_FIELDS]
    if rest:
        await sm.push_entity_updates(session_sockets(session_id), rest)
    seen = sm._filter_fields_for_observer(fields)
    if not seen:
        return
    inner = await sm.get_inner()
    for observer in await sm.get_observer_recipients():
        code = getattr(observer, "code", None)
        if not code:
            continue
        # Мастер удалил код, а сокет наблюдателя ещё открыт: ему больше нечего показывать.
        if sm._find_observer_by_code(inner, str(code)) is None:
            continue
        try:
            msg = await sm.build_observer_update(str(code), seen)
        except AttributeError:
            # Код удалили уже после проверки выше, пока собирался пакет: следующее действие Go
            # успевает раньше, чем Python дочитает это.
            if sm._find_observer_by_code(await sm.get_inner(), str(code)) is None:
                continue
            raise
        await observer_channels.broadcast_json(ChannelKey(code=str(code)), msg.model_dump(mode="json"))


async def listen_core_changes() -> None:
    """Разнести по своим столам правку, сделанную ядром на Go. Уйдёт вместе с Python."""
    import json

    from app.infrastructure.database import AsyncSessionLocal
    from app.infrastructure.redis_service import redis_client

    while True:
        pubsub = redis_client.pubsub()
        try:
            await pubsub.subscribe(CORE_CHANGES, CORE_SESSION_CHANGES)
            async for message in pubsub.listen():
                if message.get("type") != "message":
                    continue
                body = json.loads(message["data"])
                channel = message.get("channel")
                if isinstance(channel, bytes):
                    channel = channel.decode()
                if channel == CORE_SESSION_CHANGES:
                    try:
                        await notify_session_action(str(body["session_id"]), list(body.get("fields") or []))
                    except Exception:
                        logger.exception("действие стола от ядра на Go не разнесено")
                    continue
                deleted = body.get("deleted_id")
                async with AsyncSessionLocal() as db:
                    await notify_session_snapshot_entity_change(
                        db, UUID(body["scenario_id"]), list(body.get("fields") or []),
                        deleted_id=UUID(deleted) if deleted else None)
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("сигнал от ядра на Go не разобран")
            await asyncio.sleep(1)
        finally:
            try:
                await pubsub.aclose()
            except Exception:
                pass
