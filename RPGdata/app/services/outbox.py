"""События ядра для других сервисов: пишутся в базу вместе с самим изменением.

Отправка в RabbitMQ идёт отдельно. Поэтому событие не теряется, даже если брокер лежит
или ядро упало сразу после commit. Уйти дважды оно может, и получатель к этому готов.
"""

from __future__ import annotations

import asyncio
from uuid import UUID

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.infrastructure.database import AsyncSessionLocal
from app.logger import logger

SESSION_FINISHED = "session.finished"
SESSION_INTERRUPTED = "session.interrupted"
# session.deleted пишет триггер в базе: сессии удаляются и каскадом, мимо кода.

_PAUSE = 5.0
_wake = asyncio.Event()


def emit(db: AsyncSession, event: str, session_id: UUID) -> None:
    """Записать событие. Уйдёт после commit вызывающего."""
    db.add(models.OutboxEvent(event=event, session_id=session_id))


def wake() -> None:
    """Звать после commit: иначе событие подождёт до следующей проверки."""
    _wake.set()


async def flush() -> int:
    """Отправить накопившееся по порядку. Возвращает, сколько ушло."""
    from app.infrastructure.rabbitmq import publish_transcript_event

    async with AsyncSessionLocal() as db:
        rows = (await db.execute(select(models.OutboxEvent).order_by(models.OutboxEvent.id).limit(50))).scalars().all()
        for row in rows:
            await publish_transcript_event({"event": row.event, "session_id": str(row.session_id)})
            await db.delete(row)
            await db.commit()
        return len(rows)


async def publisher() -> None:
    trouble = ""
    while True:
        _wake.clear()
        try:
            while await flush():
                pass
            trouble = ""
        except Exception as exc:
            if str(exc) != trouble:  # одна и та же беда — одна запись в логе
                logger.exception("события не ушли, повторю")
                trouble = str(exc)
        try:
            await asyncio.wait_for(_wake.wait(), _PAUSE)
        except TimeoutError:
            pass
