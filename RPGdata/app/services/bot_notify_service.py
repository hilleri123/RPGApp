"""Telegram notifications published to the bot over RabbitMQ (fire-and-forget)."""

from __future__ import annotations

import asyncio
import logging
from typing import Coroutine, Iterable
from uuid import UUID

from sqlalchemy import select

from app import models
from app.infrastructure.database import get_async_session as get_db

logger = logging.getLogger(__name__)

_sending: set[asyncio.Task] = set()


def _in_background(notice: Coroutine) -> None:
    """Отправить, никого не задерживая. На задачу нужна ссылка, иначе её убьёт сборщик мусора."""
    task = asyncio.create_task(notice)
    _sending.add(task)
    task.add_done_callback(_done)


def _done(task: asyncio.Task) -> None:
    _sending.discard(task)
    if not task.cancelled() and task.exception():
        logger.error("уведомление бота не ушло", exc_info=task.exception())


async def _telegram_ids(user_ids: Iterable[UUID]) -> list[int]:
    ids = list({u for u in user_ids if u})
    if not ids:
        return []
    async for db in get_db():
        rows = await db.execute(
            select(models.User.telegram_id).where(
                models.User.id.in_(ids), models.User.telegram_id.is_not(None)
            )
        )
        return [int(t) for t in rows.scalars().all()]
    return []


def build_session_started_event(
    *, telegram_id: int, session_id: UUID | str, lobby_name: str, scenario_name: str | None
) -> dict:
    return {
        "event": "session_started",
        "telegram_id": telegram_id,
        "session_id": str(session_id),
        "lobby_name": lobby_name,
        "scenario_name": scenario_name,
        "next_path": f"/session/{session_id}",
    }


def build_session_started_topic_event(
    *,
    topic_id: int,
    session_id: UUID | str,
    lobby_name: str,
    scenario_name: str | None,
) -> dict:
    return {
        "event": "session_started_topic",
        "topic_id": int(topic_id),
        "session_id": str(session_id),
        "lobby_name": lobby_name,
        "scenario_name": scenario_name,
    }


async def notify_session_started(
    *,
    session_id: UUID | str,
    user_ids: Iterable[UUID],
    lobby_name: str,
    scenario_name: str | None = None,
    topic_id: int | None = None,
) -> int:
    """Tell linked Telegram users the session began. Never raises; returns sent count."""
    try:
        from app.infrastructure.rabbitmq import publish_bot_event

        telegram_ids = await _telegram_ids(user_ids)
        for tg_id in telegram_ids:
            await publish_bot_event(
                build_session_started_event(
                    telegram_id=tg_id,
                    session_id=session_id,
                    lobby_name=lobby_name,
                    scenario_name=scenario_name,
                )
            )
        if topic_id:
            await publish_bot_event(
                build_session_started_topic_event(
                    topic_id=topic_id,
                    session_id=session_id,
                    lobby_name=lobby_name,
                    scenario_name=scenario_name,
                )
            )
        return len(telegram_ids)
    except Exception:
        logger.exception("failed to publish session_started notification")
        return 0


def schedule_session_started(**kwargs) -> None:
    _in_background(notify_session_started(**kwargs))


def build_lobby_invited_event(
    *, telegram_id: int, lobby_id: UUID | str, lobby_name: str, master_name: str | None
) -> dict:
    return {
        "event": "lobby_invited",
        "telegram_id": telegram_id,
        "lobby_id": str(lobby_id),
        "lobby_name": lobby_name,
        "master_name": master_name,
        "next_path": f"/lobby/{lobby_id}",
    }


async def notify_lobby_invited(
    *,
    lobby_id: UUID | str,
    user_ids: Iterable[UUID],
    lobby_name: str,
    master_name: str | None = None,
) -> int:
    """Send a lobby invite (with a fresh token-bearing link on tap) to linked Telegram users.

    Never raises; returns how many events were published.
    """
    try:
        from app.infrastructure.rabbitmq import publish_bot_event

        telegram_ids = await _telegram_ids(user_ids)
        for tg_id in telegram_ids:
            await publish_bot_event(
                build_lobby_invited_event(
                    telegram_id=tg_id,
                    lobby_id=lobby_id,
                    lobby_name=lobby_name,
                    master_name=master_name,
                )
            )
        return len(telegram_ids)
    except Exception:
        logger.exception("failed to publish lobby_invited notification")
        return 0


def schedule_lobby_invited(**kwargs) -> None:
    _in_background(notify_lobby_invited(**kwargs))


def build_lobby_created_event(
    *, lobby_id: UUID | str, lobby_name: str, telegram_id: int | None
) -> dict:
    return {
        "event": "lobby_created",
        "lobby_id": str(lobby_id),
        "lobby_name": lobby_name,
        "telegram_id": telegram_id,
    }


async def notify_lobby_created(
    *,
    lobby_id: UUID | str,
    lobby_name: str,
    telegram_id: int | None,
) -> None:
    """Ask the bot to open a forum topic. Lobby creation must not depend on this."""
    try:
        from app.infrastructure.rabbitmq import publish_bot_event

        await publish_bot_event(
            build_lobby_created_event(
                lobby_id=lobby_id,
                lobby_name=lobby_name,
                telegram_id=telegram_id,
            )
        )
    except Exception:
        logger.exception("failed to publish lobby_created notification")


def schedule_lobby_created(**kwargs) -> None:
    _in_background(notify_lobby_created(**kwargs))


def build_application_requested_event(
    *,
    telegram_id: int,
    application_id: UUID | str,
    lobby_name: str,
    master_name: str | None,
) -> dict:
    return {
        "event": "application_requested",
        "telegram_id": telegram_id,
        "application_id": str(application_id),
        "lobby_name": lobby_name,
        "master_name": master_name,
        "next_path": f"/applications/{application_id}",
    }


async def notify_application_requested(
    *,
    user_id: UUID,
    application_id: UUID | str,
    lobby_name: str,
    master_name: str | None = None,
) -> int:
    try:
        from app.infrastructure.rabbitmq import publish_bot_event

        telegram_ids = await _telegram_ids([user_id])
        for tg_id in telegram_ids:
            await publish_bot_event(
                build_application_requested_event(
                    telegram_id=tg_id,
                    application_id=application_id,
                    lobby_name=lobby_name,
                    master_name=master_name,
                )
            )
        return len(telegram_ids)
    except Exception:
        logger.exception("failed to publish application_requested notification")
        return 0


def schedule_application_requested(**kwargs) -> None:
    _in_background(notify_application_requested(**kwargs))
