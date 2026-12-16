"""Правки запущенного сценария по HTTP встают в ту же очередь, что и действия за столом.

Иначе карточка, сохранённая посреди хода, записывает поверх урона то, что прочитала до него.
"""

from __future__ import annotations

from contextlib import AsyncExitStack, asynccontextmanager
from typing import Iterable
from uuid import UUID

from sqlalchemy import or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models


async def _queue_keys(db: AsyncSession, scenario_ids: set[UUID]) -> list[str]:
    from app.managers.session_manager import session_manager

    session_ids = (await db.execute(
        select(models.GameSession.id).where(
            models.GameSession.is_active.is_(True),
            or_(models.GameSession.scenario_id.in_(scenario_ids),
                models.GameSession.launched_scenario_id.in_(scenario_ids)),
        )
    )).scalars().all()
    keys = set()
    for session_id in session_ids:
        keys.add((await session_manager.ensure_manager(str(session_id)))._session_key())
    return sorted(keys)  # общий порядок: двое не возьмут две очереди навстречу друг другу


@asynccontextmanager
async def live_queue(db: AsyncSession, scenario_ids: Iterable[UUID]):
    """Держать очередь всех живых игр этих сценариев. Заготовка и мир без игры проходят сразу.

    Звать до первой записи: на время ожидания соединение с базой возвращается в пул,
    иначе ждущие разобрали бы его и тот, кто держит очередь, не смог бы закончить.
    """
    ids = set(scenario_ids)
    keys = await _queue_keys(db, ids) if ids else []
    if not keys:
        yield
        return
    from app.managers.session.locks import session_writer  # пакет менеджеров сам тянет маршруты

    await db.commit()
    async with AsyncExitStack() as stack:
        for key in keys:
            await stack.enter_async_context(session_writer(key))
        yield


async def scenarios_of_character(db: AsyncSession, character_id: UUID | None) -> set[UUID]:
    """Где этот персонаж есть: сам и его копии."""
    if character_id is None:
        return set()
    return set((await db.execute(
        select(models.CharacterScenario.scenario_id)
        .join(models.PlayerCharacter, models.PlayerCharacter.id == models.CharacterScenario.character_id)
        .where(or_(
            models.PlayerCharacter.id == character_id,
            models.PlayerCharacter.source_entity_id == character_id,
            models.PlayerCharacter.copied_from == character_id,
        ))
    )).scalars().all())
