import asyncio
import json
from types import SimpleNamespace

import pytest
from aiogram.exceptions import TelegramForbiddenError, TelegramNetworkError
from aiogram.methods import SendDocument

from bot import events
from bot.api import ApiError
from bot.events import report_targets

EVENT = {"event": "report.ready", "build": "b1", "file_name": "Игра.pdf", "caption": "Итоги", "telegram_ids": [11, 22]}


def test_group_first_then_private_messages():
    assert report_targets({"chat_id": -100123, "thread_id": 7, "telegram_ids": [1, 2]}) == [(-100123, 7)]
    assert report_targets({"chat_id": -100123}) == [(-100123, None)]
    assert report_targets({"telegram_ids": [11, 22]}) == [(11, None), (22, None)]
    assert report_targets({}) == []


class Transcript:
    """Сервис transcript: помнит, в какие чаты PDF уже ушёл."""

    def __init__(self):
        self.pdf, self.taken, self.sent = b"%PDF", set(), 0

    async def report_pdf(self, build):
        if isinstance(self.pdf, Exception):
            raise self.pdf
        return self.pdf

    async def take_delivery(self, build, chat_id):
        first = chat_id not in self.taken
        self.taken.add(chat_id)
        return first

    async def return_delivery(self, build, chat_id):
        self.taken.discard(chat_id)

    async def report_sent(self, build):
        self.sent += 1


class Telegram:
    def __init__(self):
        self.broken, self.got = {}, []

    async def send_document(self, chat_id, document, **_):
        if trouble := self.broken.get(chat_id):
            raise trouble(method=SendDocument(chat_id=chat_id, document="x"), message="нет")
        self.got.append((chat_id, document.filename))


class Channel:
    def __init__(self):
        self.published = []
        self.default_exchange = self

    async def publish(self, message, routing_key):
        self.published.append((routing_key, message.headers, message.expiration))


@pytest.fixture
def scene(monkeypatch):
    transcript, telegram, channel, acked = Transcript(), Telegram(), Channel(), []
    monkeypatch.setattr(events, "api", transcript)

    def deliver(body=EVENT, tries=0):
        async def ack():
            acked.append(1)

        raw = body if isinstance(body, bytes) else json.dumps(body).encode()
        asyncio.run(events.process_report(telegram, channel, SimpleNamespace(
            body=raw, headers={events.TRIES_HEADER: tries} if tries else None, ack=ack)))
        assert acked.pop() and not acked

    return SimpleNamespace(transcript=transcript, telegram=telegram, channel=channel, deliver=deliver)


def test_repeated_letter_sends_nothing_twice(scene):
    scene.deliver()
    scene.deliver()
    assert scene.telegram.got == [(11, "Игра.pdf"), (22, "Игра.pdf")]
    assert scene.transcript.sent and not scene.channel.published


def test_telegram_failure_repeats_only_the_missed_chat(scene):
    scene.telegram.broken[22] = TelegramNetworkError
    scene.deliver()
    assert scene.channel.published == [(events.REPORTS_RETRY, {events.TRIES_HEADER: 1}, events.RETRY_SECONDS)]
    assert not scene.transcript.sent
    scene.telegram.broken.clear()
    scene.deliver(tries=1)
    assert [chat for chat, _ in scene.telegram.got] == [11, 22] and scene.transcript.sent == 1


def test_player_who_blocked_the_bot_does_not_stop_the_rest(scene):
    scene.telegram.broken[11] = TelegramForbiddenError
    scene.deliver()
    assert [chat for chat, _ in scene.telegram.got] == [22]
    assert scene.transcript.sent == 1 and not scene.channel.published


def test_outdated_build_is_dropped(scene):
    scene.transcript.pdf = None
    scene.deliver()
    assert not scene.telegram.got and not scene.transcript.sent and not scene.channel.published


def test_silent_service_is_asked_again_but_not_forever(scene):
    scene.transcript.pdf = ApiError("сервер не отвечает")
    scene.deliver()
    scene.deliver(tries=events.MAX_TRIES - 1)
    scene.deliver(b"not json")
    assert [queue for queue, *_ in scene.channel.published] == [
        events.REPORTS_RETRY, events.REPORTS_DEAD, events.REPORTS_DEAD]
