"""Воркер: PDF с итогами игры. Очередь game.report и обход отчётов, ждущих речь."""

from __future__ import annotations

import asyncio
import json
import logging
from logging.config import dictConfig
from uuid import UUID

from sqlalchemy import select

from app import models
from app.infrastructure.database import AsyncSessionLocal
from app.infrastructure.rabbitmq import GAME_REPORT_QUEUE, connect
from app.logger import LOG_CONFIG
from app.services.game_report import advance

logger = logging.getLogger(__name__)

# Один отчёт за раз: XeLaTeX и GigaChat не должны идти параллельно на слабом сервере.
_lock = asyncio.Lock()


async def advance_session(game_session_id: UUID) -> None:
    async with _lock:
        async with AsyncSessionLocal() as db:
            report = (await db.execute(
                select(models.GameReport).where(models.GameReport.game_session_id == game_session_id)
            )).scalars().first()
            if report is None:
                return
            status = await advance(db, report)
            await db.commit()
            if status not in ("waiting",):
                logger.info("game report %s: %s", game_session_id, status)


async def _sweep() -> None:
    while True:
        try:
            async with AsyncSessionLocal() as db:
                waiting = (await db.execute(
                    select(models.GameReport.game_session_id).where(models.GameReport.status == "waiting")
                )).scalars().all()
            for game_session_id in waiting:
                await advance_session(game_session_id)
        except Exception:
            logger.exception("game report sweep failed")
        await asyncio.sleep(30)


async def _consume() -> None:
    while True:
        try:
            channel = await connect()
            queue = await channel.declare_queue(GAME_REPORT_QUEUE, durable=True)

            async def handle(message) -> None:
                async with message.process():
                    body = json.loads(message.body.decode())
                    await advance_session(UUID(str(body["game_session_id"])))

            await queue.consume(handle)
            await asyncio.Future()
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("game report consumer reconnects")
            await asyncio.sleep(5)


async def main() -> None:
    dictConfig(LOG_CONFIG)
    sweep = asyncio.create_task(_sweep())
    try:
        await _consume()
    finally:
        sweep.cancel()


if __name__ == "__main__":
    asyncio.run(main())
