"""Версия карточки: отпечаток того, что отдаётся при её открытии.

Карточка объекта открыта минутами, а игра за это время меняет здоровье, вещи и теги.
Клиент шлёт версию прочитанного. Не совпала — записывать поверх нельзя: клиент перечитает
объект, перенесёт на него только правки мастера и повторит с новой версией.
"""

from __future__ import annotations

import hashlib
import json
from typing import Any, Awaitable, Callable, Type, TypeVar

from pydantic import BaseModel
from sqlalchemy.ext.asyncio import AsyncSession

from app.infrastructure.database import AsyncSessionLocal

Out = TypeVar("Out", bound=BaseModel)


class StaleCard(Exception):
    """Объект изменился после того, как его прочитали."""


def fingerprint(body: Any) -> str:
    raw = json.dumps(body, sort_keys=True, ensure_ascii=False, default=str)
    return hashlib.sha256(raw.encode("utf-8")).hexdigest()[:16]


def stamped(schema: Type[Out], obj: Any) -> Out:
    """Карточка с версией."""
    out = schema.model_validate(obj)
    body = out.model_dump(mode="json", exclude={"card_version"})
    return out.model_copy(update={"card_version": fingerprint(body)})


async def version_now(schema: Type[Out], load: Callable[[AsyncSession], Awaitable[Any]]) -> str:
    """Версия того, что лежит в базе.

    Читаем отдельной сессией: в рабочей связи объекта загрузились бы и остались старыми.
    """
    async with AsyncSessionLocal() as db:
        return stamped(schema, await load(db)).card_version


async def check_version(
    expected: str | None, schema: Type[Out], load: Callable[[AsyncSession], Awaitable[Any]],
) -> None:
    """Сверить версию. Старые клиенты её не шлют — для них всё как раньше."""
    if expected is not None and await version_now(schema, load) != expected:
        raise StaleCard
