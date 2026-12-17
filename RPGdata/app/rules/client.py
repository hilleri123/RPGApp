"""Клиент сервиса правил.

Ядро отдаёт сцену и шаг хода, сервис возвращает новое состояние хода и операции. Кости бросает
ядро: если правилам нужен бросок, сервис просит его, и тот же шаг повторяется с результатом.
"""

from __future__ import annotations

import asyncio
import hashlib
from typing import Any

import httpx

from app.infrastructure.settings import settings
from app.logger import logger
from app.services.gesture_materialize import is_image_data_url
from app.services.roll_persist import store_seed_image
from app.services.roll_service import RollSpec, roll_from_seed

# Ходы, которые уже считает сервис. Остальные пока живут в `plugins/`.
MOVED_COMMON = frozenset({"common.free_dice_roll"})
MOVED_ACTIONS = {
    "dungeon_world": frozenset({"grant_xp", "roll_initiative", "initiative_turn", "prepare_spells", "level_up"}),
}


def is_moved(system: str, action_key: str) -> bool:
    return action_key in MOVED_COMMON or action_key in MOVED_ACTIONS.get(system, ())


TURN_SECONDS = 2.0
# Ход просит броски за один-два захода. Больше — правила зациклились.
MAX_ROUNDS = 5


class RulesUnavailable(RuntimeError):
    """Сервис правил не ответил или ответил ошибкой. Ход не менялся."""


class RulesClient:
    def __init__(self, transport: httpx.AsyncBaseTransport | None = None) -> None:
        self._http = httpx.AsyncClient(base_url=settings.rules_url, timeout=TURN_SECONDS, transport=transport)

    async def turn(self, system: str, kind: str, payload: dict[str, Any]) -> dict[str, Any]:
        """Один шаг хода: kind — start, submit или patch."""
        images = _Images()
        request = {**payload, "system": system, "kind": kind, "input": images.hide(payload.get("input"))}
        rolls: dict[str, Any] = {}
        try:
            async with asyncio.timeout(TURN_SECONDS):
                for _ in range(MAX_ROUNDS):
                    done = await self._http.post("/turn", json={**request, "rolls": rolls})
                    if done.status_code != 200:
                        raise RulesUnavailable(f"{done.status_code}: {done.text[:300]}")
                    answer = done.json()
                    if not answer.get("need"):
                        return images.show(answer)
                    for ask in answer["need"]:
                        rolls[ask["id"]] = _roll(images.show(ask["seed"]), ask)
        except (httpx.HTTPError, TimeoutError, ValueError) as exc:
            logger.warning("rules: %s %s не ответил: %r", payload.get("actionKey"), kind, exc)
            raise RulesUnavailable(str(exc) or type(exc).__name__) from exc
        raise RulesUnavailable("правила без конца просят броски")


def _roll(seed: str, ask: dict[str, Any]) -> dict[str, Any]:
    """Бросок по рисунку. salt даёт от одного рисунка разные кубы — каждому участнику свои."""
    salt = ask.get("salt")
    done = roll_from_seed(f"{seed}:{salt}" if salt else seed, RollSpec(expression=ask["expression"]))
    gesture, image = store_seed_image(seed)
    return {
        **done.model_dump(include={"expression", "dice", "dice_sides", "total", "seed_hash"}),
        "gesture": gesture or "", "seed_image": image,
    }


class _Images:
    """Рисунок броска весит сотни килобайт, а правилам не нужен: вместо него уходит короткая метка."""

    def __init__(self) -> None:
        self._by_mark: dict[str, str] = {}

    def hide(self, node: Any) -> Any:
        if is_image_data_url(node):
            mark = f"image:{hashlib.sha256(node.encode()).hexdigest()}"
            self._by_mark[mark] = node
            return mark
        return _walk(node, self.hide)

    def show(self, node: Any) -> Any:
        if isinstance(node, str):
            return self._by_mark.get(node, node)
        return _walk(node, self.show)


def _walk(node: Any, fn) -> Any:
    if isinstance(node, dict):
        return {key: fn(value) for key, value in node.items()}
    if isinstance(node, list):
        return [fn(value) for value in node]
    return node


rules = RulesClient()
