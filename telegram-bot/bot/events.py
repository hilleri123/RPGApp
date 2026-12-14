"""Consumer of backend -> bot notification events (rpg.events / bot.notify)."""

from __future__ import annotations

import asyncio
import json
import logging
from pathlib import Path
from typing import Any

import aio_pika
from aio_pika import ExchangeType, IncomingMessage
from aiogram import Bot
from aiogram.types import FSInputFile, InlineKeyboardButton, InlineKeyboardMarkup, WebAppInfo

from bot.config import bot_settings
from bot.forum_rights import lacks_forum_admin_rights
from bot.rpc import rpc_client

logger = logging.getLogger(__name__)

EVENTS_EXCHANGE = "rpg.events"
EVENTS_QUEUE = "bot.notify"
EVENTS_ROUTING_KEY = "bot.notify"

# callback_data: "join:<session_id>" — свежая одноразовая ссылка входа по нажатию.
JOIN_CALLBACK_PREFIX = "join:"
# callback_data: "joinlobby:<lobby_id>" — то же для приглашения в лобби.
JOIN_LOBBY_CALLBACK_PREFIX = "joinlobby:"


def session_url(session_id: str) -> str:
    return f"{bot_settings.web_client_url}/session/{session_id}"


def _is_local(url: str) -> bool:
    return "://localhost" in url or "://127.0.0.1" in url


def lobby_url(lobby_id: str) -> str:
    return f"{bot_settings.web_client_url}/lobby/{lobby_id}"


def application_url(application_id: str) -> str:
    return f"{bot_settings.web_client_url}/applications/{application_id}"


def _topic_title(name: str) -> str:
    cleaned = " ".join((name or "").split())
    return (cleaned or "Игра")[:128]


def _entry_keyboard(url: str, callback_data: str) -> InlineKeyboardMarkup:
    rows: list[list[InlineKeyboardButton]] = []
    # Web App внутри Telegram входит по initData; Telegram принимает только https.
    if not _is_local(bot_settings.web_client_url):
        rows.append(
            [InlineKeyboardButton(text="📱 Открыть в Telegram", web_app=WebAppInfo(url=url))]
        )
    # Браузер: одноразовая ссылка с токеном выдаётся по нажатию (токен живёт 5 минут).
    rows.append(
        [
            InlineKeyboardButton(
                text="🌐 Ссылка для браузера (со входом)", callback_data=callback_data
            )
        ]
    )
    return InlineKeyboardMarkup(inline_keyboard=rows)


def render_lobby_invited(event: dict[str, Any]) -> tuple[str, InlineKeyboardMarkup]:
    lobby = (event.get("lobby_name") or "").strip()
    master = (event.get("master_name") or "").strip()
    title = f"«{lobby}»" if lobby else "лобби"
    who = f"Мастер {master}" if master else "Мастер"
    text = f"🎲 {who} приглашает вас в {title}.\nЗаходите — игра соберётся в лобби."
    lobby_id = str(event["lobby_id"])
    return text, _entry_keyboard(
        lobby_url(lobby_id), f"{JOIN_LOBBY_CALLBACK_PREFIX}{lobby_id}"
    )


def render_session_started(event: dict[str, Any]) -> tuple[str, InlineKeyboardMarkup]:
    lobby = (event.get("lobby_name") or "").strip()
    scenario = (event.get("scenario_name") or "").strip()
    title = f"«{lobby}»" if lobby else "игровая сессия"
    lines = [f"🎲 Сессия {title} началась!"]
    if scenario:
        lines.append(f"Сценарий: {scenario}")
    lines.append("Заходите — мастер уже ждёт.")

    session_id = str(event["session_id"])
    rows: list[list[InlineKeyboardButton]] = []
    # 1) Web App внутри Telegram: клиент сам входит по initData, токен не нужен.
    #    Telegram принимает для Web App только https — на localhost кнопку не показываем.
    if not _is_local(bot_settings.web_client_url):
        rows.append(
            [
                InlineKeyboardButton(
                    text="📱 Открыть в Telegram",
                    web_app=WebAppInfo(url=session_url(session_id)),
                )
            ]
        )
    # 2) Обычный браузер: одноразовая ссылка с токеном входа выдаётся по нажатию, чтобы
    #    она не протухла (токен живёт 5 минут) пока сообщение лежит в чате.
    rows.append(
        [
            InlineKeyboardButton(
                text="🌐 Ссылка для браузера (со входом)",
                callback_data=f"{JOIN_CALLBACK_PREFIX}{session_id}",
            )
        ]
    )
    return "\n".join(lines), InlineKeyboardMarkup(inline_keyboard=rows)


def render_application_requested(event: dict[str, Any]) -> tuple[str, InlineKeyboardMarkup | None]:
    master = (event.get("master_name") or "").strip()
    lobby = (event.get("lobby_name") or "").strip()
    who = master or "Мастер"
    title = f"«{lobby}»" if lobby else "игру"
    url = application_url(str(event["application_id"]))
    text = f"📝 {who} просит заполнить заявку на персонажа для {title}.\n{url}"
    if _is_local(bot_settings.web_client_url):
        return text, None
    keyboard = InlineKeyboardMarkup(
        inline_keyboard=[[InlineKeyboardButton(text="Открыть заявку", url=url)]]
    )
    return text, keyboard


async def _dm_forum_rights(bot: Bot, event: dict[str, Any]) -> None:
    telegram_id = event.get("telegram_id")
    if not telegram_id:
        logger.warning("lobby topic skipped: bot is not a forum admin and creator has no telegram_id")
        return
    name = (event.get("lobby_name") or "").strip()
    title = f"«{name}»" if name else "игры"
    text = (
        f"Не получилось создать топик для {title} в конференции. "
        "Выдайте боту права администратора с возможностью создавать топики."
    )
    try:
        await bot.send_message(int(telegram_id), text)
    except Exception:
        logger.exception("failed to ask lobby creator for forum admin rights")


async def _handle_lobby_created(bot: Bot, event: dict[str, Any]) -> None:
    chat_id = bot_settings.forum_chat_id
    if not chat_id:
        return
    lobby_id = str(event["lobby_id"])
    title = _topic_title(str(event.get("lobby_name") or ""))
    try:
        topic = await bot.create_forum_topic(chat_id=int(chat_id), name=title)
    except Exception as exc:
        logger.exception("createForumTopic failed for lobby %s", lobby_id)
        if lacks_forum_admin_rights(exc):
            await _dm_forum_rights(bot, event)
        return

    thread_id = int(topic.message_thread_id)
    try:
        await rpc_client.call(
            "set_lobby_topic",
            {"lobby_id": lobby_id, "topic_id": thread_id},
        )
    except Exception:
        logger.exception("failed to store forum topic for lobby %s", lobby_id)

    text = f"🎲 Игра «{title}» создана.\n{lobby_url(lobby_id)}"
    keyboard = _entry_keyboard(lobby_url(lobby_id), f"{JOIN_LOBBY_CALLBACK_PREFIX}{lobby_id}")
    await bot.send_message(
        int(chat_id),
        text,
        message_thread_id=thread_id,
        reply_markup=keyboard,
    )


async def _handle_session_topic(bot: Bot, event: dict[str, Any]) -> None:
    chat_id = bot_settings.forum_chat_id
    topic_id = event.get("topic_id")
    if not chat_id or not topic_id:
        return
    text, keyboard = render_session_started(event)
    await bot.send_message(
        int(chat_id),
        text,
        message_thread_id=int(topic_id),
        reply_markup=keyboard,
    )


def report_file(event: dict[str, Any]) -> Path | None:
    """PDF из общего тома; путь не выходит за его пределы."""
    root = Path(bot_settings.media_root).resolve()
    relative = str(event.get("pdf_path") or "")
    if not relative:
        return None
    path = (root / relative).resolve()
    if root not in path.parents or not path.is_file():
        return None
    return path


def report_targets(event: dict[str, Any]) -> list[tuple[int, int | None]]:
    """Куда слать: группа (и тема в ней), где создали лобби, иначе каждому в личку."""
    if event.get("chat_id"):
        thread = event.get("thread_id")
        return [(int(event["chat_id"]), int(thread) if thread else None)]
    return [(int(tid), None) for tid in event.get("telegram_ids") or []]


async def _handle_game_report(bot: Bot, event: dict[str, Any]) -> None:
    path = report_file(event)
    if path is None:
        logger.warning("game report: file %s is missing", event.get("pdf_path"))
        return
    caption = f"📜 {event.get('caption') or 'Итоги игры'}"
    name = str(event.get("file_name") or path.name)
    for chat_id, thread_id in report_targets(event):
        try:
            await bot.send_document(
                chat_id,
                FSInputFile(path, filename=name),
                caption=caption,
                message_thread_id=thread_id,
            )
        except Exception:
            # Игрок не писал боту /start или бота убрали из группы — остальным всё равно шлём.
            logger.exception("game report: could not send to %s", chat_id)


async def handle_event(bot: Bot, event: dict[str, Any]) -> None:
    kind = event.get("event")
    if kind == "game_report":
        await _handle_game_report(bot, event)
        return
    if kind == "session_started":
        text, keyboard = render_session_started(event)
        await bot.send_message(int(event["telegram_id"]), text, reply_markup=keyboard)
        return
    if kind == "session_started_topic":
        await _handle_session_topic(bot, event)
        return
    if kind == "lobby_invited":
        text, keyboard = render_lobby_invited(event)
        await bot.send_message(int(event["telegram_id"]), text, reply_markup=keyboard)
        return
    if kind == "lobby_created":
        await _handle_lobby_created(bot, event)
        return
    if kind == "application_requested":
        text, keyboard = render_application_requested(event)
        await bot.send_message(int(event["telegram_id"]), text, reply_markup=keyboard)
        return
    logger.warning("unknown bot event: %s", kind)


async def run_events_consumer(bot: Bot) -> None:
    """Long-running task: reconnects itself, never takes the polling loop down."""
    while True:
        try:
            connection = await aio_pika.connect_robust(bot_settings.rabbit_url)
            async with connection:
                channel = await connection.channel()
                await channel.set_qos(prefetch_count=16)
                exchange = await channel.declare_exchange(
                    EVENTS_EXCHANGE, ExchangeType.DIRECT, durable=True
                )
                queue = await channel.declare_queue(EVENTS_QUEUE, durable=True)
                await queue.bind(exchange, routing_key=EVENTS_ROUTING_KEY)
                logger.info("Bot events consumer started on %s", EVENTS_QUEUE)

                async with queue.iterator() as it:
                    async for message in it:
                        await _process(bot, message)
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("events consumer crashed, retrying in 5s")
            await asyncio.sleep(5)


async def _process(bot: Bot, message: IncomingMessage) -> None:
    # Не возвращаем в очередь: пользователь мог заблокировать бота, повтор не поможет.
    async with message.process(requeue=False):
        try:
            await handle_event(bot, json.loads(message.body.decode()))
        except Exception:
            logger.exception("failed to deliver bot event")
