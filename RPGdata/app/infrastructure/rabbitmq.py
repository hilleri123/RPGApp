"""RabbitMQ: уведомления боту и события для сервиса transcript."""

from __future__ import annotations

import asyncio
import json
import logging
import os
from typing import Any

import aio_pika
from aio_pika import ExchangeType, Message
from aio_pika.abc import AbstractChannel, AbstractConnection, AbstractRobustConnection

logger = logging.getLogger(__name__)

RABBIT_URL = os.getenv("RABBIT_URL", "amqp://rpg:rpg@rabbitmq:5672/")
# Fire-and-forget события backend -> bot (уведомления пользователям в Telegram).
EVENTS_EXCHANGE = "rpg.events"
EVENTS_QUEUE = "bot.notify"
EVENTS_ROUTING_KEY = "bot.notify"

_connection: AbstractRobustConnection | AbstractConnection | None = None
_channel: AbstractChannel | None = None
_connecting = asyncio.Lock()


async def connect(retries: int = 10, delay_sec: float = 1.5) -> AbstractChannel:
    # По одному: два первых сообщения сразу открыли бы два соединения, и одно потерялось бы.
    async with _connecting:
        return await _connect(retries, delay_sec)


async def _connect(retries: int, delay_sec: float) -> AbstractChannel:
    global _connection, _channel
    if _channel and not _channel.is_closed:
        return _channel

    last_err: Exception | None = None
    for attempt in range(1, retries + 1):
        try:
            _connection = await aio_pika.connect_robust(RABBIT_URL)
            _channel = await _connection.channel()
            await _channel.set_qos(prefetch_count=16)
            if attempt > 1:
                logger.info("RabbitMQ connected on attempt %s", attempt)
            return _channel
        except Exception as exc:
            last_err = exc
            logger.warning(
                "RabbitMQ connect failed (attempt %s/%s): %s",
                attempt,
                retries,
                exc,
            )
            await asyncio.sleep(delay_sec)

    raise RuntimeError(f"RabbitMQ unavailable after {retries} attempts") from last_err


async def close() -> None:
    global _connection, _channel
    if _channel and not _channel.is_closed:
        await _channel.close()
    _channel = None
    if _connection and not _connection.is_closed:
        await _connection.close()
    _connection = None


TRANSCRIPT_QUEUE = "transcript.events"


async def publish_transcript_event(event: dict[str, Any]) -> None:
    """Отдать событие сервису transcript. Вернулись — значит, брокер его сохранил."""
    channel = await connect()
    queue = await channel.declare_queue(TRANSCRIPT_QUEUE, durable=True)
    await channel.default_exchange.publish(
        Message(
            body=json.dumps(event).encode(),
            content_type="application/json",
            delivery_mode=aio_pika.DeliveryMode.PERSISTENT,
        ),
        routing_key=queue.name,
        timeout=15,
    )


async def publish_bot_event(event: dict[str, Any]) -> None:
    """Publish a notification event for the Telegram bot (no reply expected).

    The queue is declared here too, so events published before the bot first starts
    are kept instead of being dropped by the exchange.
    """
    channel = await connect()
    exchange = await channel.declare_exchange(
        EVENTS_EXCHANGE, ExchangeType.DIRECT, durable=True
    )
    queue = await channel.declare_queue(EVENTS_QUEUE, durable=True)
    await queue.bind(exchange, routing_key=EVENTS_ROUTING_KEY)
    await exchange.publish(
        Message(
            body=json.dumps(event, default=str).encode(),
            content_type="application/json",
            delivery_mode=aio_pika.DeliveryMode.PERSISTENT,
            expiration=60 * 60,  # уведомление «сессия началась» через час бессмысленно
        ),
        routing_key=EVENTS_ROUTING_KEY,
    )
