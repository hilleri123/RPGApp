"""Пересказ игры через локальную ollama.

Длинная игра не влезает в модель целиком: режем на части, пересказываем каждую и
собираем из пересказов один рассказ. Ничего не выбрасывается.
"""

from __future__ import annotations

import logging
from typing import Callable

import httpx

logger = logging.getLogger(__name__)

# Символов в одном запросе. Вместе с ответом помещается в NUM_CTX токенов.
PART_CHARS = 15_000
NUM_CTX = 16_384

PART_NOTE = (
    " Это часть {index} из {total} одной игры. Перескажи только её, подробно, "
    "без вступления и без вывода."
)
JOIN_NOTE = (
    " На входе — пересказы частей одной игры по порядку. Собери из них один связный "
    "рассказ: сохрани все события, убери повторы."
)


def split_source(source: str, limit: int = PART_CHARS) -> list[str]:
    """Нарезать по строкам. Строка длиннее предела режется по пробелу."""
    parts: list[str] = []
    current: list[str] = []
    size = 0
    for line in source.splitlines():
        while len(line) > limit:
            cut = line.rfind(" ", 1, limit)
            cut = cut if cut > 0 else limit
            if current:
                parts.append("\n".join(current))
                current, size = [], 0
            parts.append(line[:cut])
            line = line[cut:].lstrip()
        if current and size + len(line) + 1 > limit:
            parts.append("\n".join(current))
            current, size = [], 0
        current.append(line)
        size += len(line) + 1
    if current:
        parts.append("\n".join(current))
    return [part for part in parts if part.strip()]


def write_recap(chat: Callable[[str, str], str], system: str, source: str, limit: int = PART_CHARS) -> str:
    parts = split_source(source, limit)
    if not parts:
        return ""
    if len(parts) == 1:
        return chat(system, parts[0])
    told = []
    for index, part in enumerate(parts, 1):
        logger.info("Пересказываю часть %d из %d", index, len(parts))
        told.append(chat(system + PART_NOTE.format(index=index, total=len(parts)), part))
    joined = "\n\n".join(told)
    if len(joined) > limit:
        # Слить в один запрос нельзя, а сокращать второй раз — терять события.
        return joined
    return chat(system + JOIN_NOTE, joined)


class Ollama:
    def __init__(self, url: str, model: str, transport: httpx.BaseTransport | None = None):
        self.model = model
        self.reported: str | None = None  # о какой помехе уже написано в журнал
        self._http = httpx.Client(base_url=url, timeout=900, transport=transport)

    def problem(self) -> str | None:
        """Почему пересказывать сейчас нельзя; None — можно."""
        try:
            response = self._http.get("/api/tags", timeout=5)
            response.raise_for_status()
        except httpx.HTTPError as exc:
            return f"ollama не отвечает ({exc})"
        names = {item.get("name") for item in response.json().get("models") or []}
        if self.model not in names and f"{self.model}:latest" not in names:
            return f"модель не скачана, выполните: ollama pull {self.model}"
        return None

    def chat(self, system: str, text: str) -> str:
        response = self._http.post("/api/chat", json={
            "model": self.model,
            "messages": [{"role": "system", "content": system}, {"role": "user", "content": text}],
            "stream": False,
            # Видеопамять освобождается через две минуты после последнего запроса.
            "keep_alive": "2m",
            # Чем выше температура, тем больше модель сочиняет.
            "options": {"temperature": 0.2, "num_ctx": NUM_CTX},
        })
        response.raise_for_status()
        answer = ((response.json().get("message") or {}).get("content") or "").strip()
        if not answer:
            raise RuntimeError("Модель вернула пустой ответ")
        return answer
