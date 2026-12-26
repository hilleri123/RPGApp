"""Тревоги и сводка ядра админу: простой текст, длинный режется на части."""

import asyncio

from bot import events
from bot.events import split_text


def test_split_text_keeps_lines_and_limit():
    assert split_text("") == []
    assert split_text("раз\nдва") == ["раз\nдва"]
    text = "\n".join(["строка"] * 50)
    parts = split_text(text, limit=40)
    assert all(len(p) <= 40 for p in parts)
    assert "\n".join(parts) == text
    assert split_text("x" * 95, limit=40) == ["x" * 40, "x" * 40, "x" * 15]


class Bot:
    def __init__(self):
        self.sent = []

    async def send_message(self, chat_id, text, **kwargs):
        self.sent.append((chat_id, text, kwargs))


def test_admin_message_is_plain_text():
    bot = Bot()
    long = "⚠ <b>не разметка</b>\n" + "\n".join(["• ошибка"] * 1000)
    asyncio.run(events.handle_event(bot, {"event": "admin_message", "telegram_id": "42", "text": long}))
    assert len(bot.sent) > 1
    assert all(chat == 42 and kw == {"parse_mode": None} and len(text) <= 4096 for chat, text, kw in bot.sent)
    assert bot.sent[0][1].startswith("⚠ <b>не разметка</b>")
