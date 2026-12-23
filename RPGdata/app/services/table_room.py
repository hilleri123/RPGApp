"""Связь живой игры с сервисом стола (`go/cmd/table`).

Ядро сервису не звонит. Он сам раз в секунду спрашивает, что с его комнатами: открыта ли
игра, что играет, не стало ли лобби игрой. Так перезапуск любой стороны ничего не ломает.
"""

from __future__ import annotations

import asyncio
import time
from pathlib import Path
from typing import Any
from uuid import UUID

from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.infrastructure.database import AsyncSessionLocal
from app.infrastructure.redis_service import redis_client
from app.logger import logger

_MOVED = "table:moved:{}"
_MOVED_FOR = 60 * 60 * 24
# Игры, чью музыку слышно в комнате: id → когда сервис сказал об этом в последний раз.
_HEARD = "table:heard"
_SILENCE = 15.0


async def remember_telegram_chat(db: AsyncSession, lobby: Any, session_id: UUID) -> None:
    """Группа, где создали лобби: туда придут итоги. Само лобби к концу игры может исчезнуть."""
    chat_id = getattr(lobby, "telegram_chat_id", None)
    session = await db.get(models.GameSession, session_id) if chat_id else None
    if session is not None:
        session.telegram_chat_id = int(chat_id)
        thread_id = getattr(lobby, "telegram_thread_id", None)
        session.telegram_thread_id = int(thread_id) if thread_id else None


async def lobby_became_game(lobby_id: UUID, session_id: UUID) -> None:
    """Звать после commit. Комнату из лобби сервис перенесёт в игру сам."""
    await redis_client.set(_MOVED.format(lobby_id), str(session_id), ex=_MOVED_FOR)
    # Мир мог остаться с прошлого вечера, когда музыка шла в комнату.
    await route_music(session_id, to_room=False)


async def route_music(session_id: UUID | str, *, to_room: bool) -> None:
    """Где слышна очередь: в браузерах или только в комнате Переговорки."""
    from app.managers.connection_manager import session_sockets
    from app.managers.session_manager import session_manager

    manager = await session_manager.ensure_manager(str(session_id))
    if not await manager.session_exists():
        return
    target = "jitsi" if to_room else "web"
    async with manager.writing():
        inner = await manager.get_inner()
        if inner.audio_player.via == target:
            return
        inner.audio_player.via = target
        await manager.set_inner(inner)
    await manager.push_entity_updates(session_sockets(session_id), ["audio_player"])


async def _note_music(session_id: str, heard: bool) -> None:
    known = await redis_client.hexists(_HEARD, session_id)
    if heard != known:
        await route_music(session_id, to_room=heard)
    if heard:
        await redis_client.hset(_HEARD, session_id, time.time())
    elif known:
        await redis_client.hdel(_HEARD, session_id)


async def reclaim_music() -> None:
    """Сервис стола замолчал — музыка возвращается в браузеры, игра идёт дальше."""
    for session_id, seen in (await redis_client.hgetall(_HEARD)).items():
        if time.time() - float(seen) > _SILENCE:
            logger.warning("сервис стола молчит, музыка сессии %s снова в браузерах", session_id)
            await _note_music(session_id, False)


async def watch_music() -> None:
    while True:
        await asyncio.sleep(5)
        try:
            await reclaim_music()
        except Exception:
            logger.exception("не проверить, где слышна музыка")


async def _session_open(session_id: UUID) -> bool:
    async with AsyncSessionLocal() as db:
        session = await db.get(models.GameSession, session_id)
        return session is not None and bool(session.is_active)


async def room_state(label: str, *, music: bool, room_url: str, password: str) -> dict[str, Any]:
    """Что с комнатой: open, closed или moved (лобби стало игрой)."""
    kind, _, raw = label.partition(":")
    room_id = UUID(raw)
    if kind == "session":
        if not await _session_open(room_id):
            return {"state": "closed"}
        await _note_music(str(room_id), music)
        return {"state": "open", "audio": await audio_snapshot(room_id)}

    from app.managers import lobby_manager
    from app.managers.connection_manager import lobby_sockets
    from app.routes.websocket.lobby import broadcast_lobby

    moved_to = await redis_client.get(_MOVED.format(room_id))
    # Игра кончилась, а лобби живёт: оно снова само по себе.
    if moved_to and await _session_open(UUID(moved_to)):
        return {"state": "moved", "moved_to": f"session:{moved_to}"}
    manager = lobby_manager[str(room_id)]
    if not await manager.lobby_exists():
        return {"state": "closed"}
    if await manager.show_room(room_url, password):
        await broadcast_lobby(manager, lobby_sockets(str(room_id)))
    return {"state": "open"}


def track_path(url: str) -> str | None:
    """Путь трека внутри общего каталога media, без адреса браузера."""
    marker = "/media/"
    index = (url or "").find(marker)
    if index < 0:
        return None
    relative = url[index + len(marker):].split("?", 1)[0].split("#", 1)[0]
    parts = [part for part in Path(relative).parts if part not in ("", ".")]
    if not parts or any(part == ".." for part in parts):
        return None
    return "/".join(parts)


async def audio_snapshot(session_id: UUID) -> dict | None:
    from app.managers.session_manager import session_manager

    manager = await session_manager.ensure_manager(str(session_id))
    if not await manager.session_exists():
        return None
    runtime = await manager.get_runtime()
    player = runtime.audio_player
    entry = next((item for item in runtime.audio_queue or [] if item.id == player.current_entry_id), None)
    relative = track_path(entry.track_url) if entry is not None else None
    if not relative:
        return None
    return {
        "path": relative,
        # Громкость плеера мастера на громкость заготовки трека.
        "volume": (player.volume if player.volume is not None else 1.0) * (entry.volume if entry.volume is not None else 1.0),
        "loop": bool(entry.loop),
        "start_sec": float(entry.start_sec or 0),
        "end_sec": float(entry.end_sec) if entry.end_sec is not None else None,
        "playing": bool(player.playing),
        "position_sec": float(player.position_sec or 0),
        "position_at": player.position_at.isoformat() if player.position_at is not None else "",
    }
