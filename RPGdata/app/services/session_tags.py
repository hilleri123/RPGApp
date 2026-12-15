"""Тег игры: всё, что создаётся за столом, само получает теги, выбранные в лобби.

Тег ставится в одном месте, при сохранении нового объекта в базу. Способов создать
объект много (диалоги, фабрики, заготовки сцен, библиотека локаций, правки через HTTP),
и в каждом по отдельности про тег легко забыть. Уже существующий объект тег не получает:
ни при показе, ни при переносе, ни если мастер снял тег руками.
"""

from __future__ import annotations

from collections import defaultdict
from uuid import UUID

from sqlalchemy import event, or_, select
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy.orm import Session, aliased

from app import models

_OWN_SCENARIO = (
    models.NPC, models.GameItem, models.Location, models.Note,
    models.Counter, models.Obstacle, models.StoryBeat,
)
_NEW_CHARACTERS = "session_tags_new_characters"


def skip_session_tags(obj) -> None:
    """Объект сохраняется заново, но это не новая вещь: например, стопку разделили надвое."""
    obj._skip_session_tags = True


def with_tags(tags: list | None, extra: list[str]) -> list[str]:
    return list(dict.fromkeys([*(tags or []), *extra]))


def _active_tags(session: Session, scenario_ids: set[UUID]) -> dict[UUID, list[str]]:
    rows = session.execute(
        select(models.GameSession.scenario_id, models.GameSession.default_tags).where(
            models.GameSession.scenario_id.in_(scenario_ids),
            models.GameSession.is_active.is_(True),
        )
    ).all()
    return {scenario_id: tags for scenario_id, tags in rows if tags}


@event.listens_for(Session, "before_flush")
def _tag_new_objects(session: Session, _flush_context, _instances) -> None:
    created = defaultdict(list)
    for obj in session.new:
        if isinstance(obj, models.PlayerCharacter):
            session.info.setdefault(_NEW_CHARACTERS, []).append(obj)
        elif isinstance(obj, _OWN_SCENARIO) and obj.scenario_id and not getattr(obj, "_skip_session_tags", False):
            created[obj.scenario_id].append(obj)
    fresh = session.info.get(_NEW_CHARACTERS) or []
    if fresh:
        # Персонаж связан со сценарием отдельной строкой, часто уже следующей записью.
        for link in session.new:
            if isinstance(link, models.CharacterScenario):
                linked = link.__dict__.get("character")
                created[link.scenario_id] += [
                    hero for hero in fresh if hero is linked or (hero.id and hero.id == link.character_id)
                ]
    if not created:
        return
    with session.no_autoflush:
        tags_by_scenario = _active_tags(session, set(created))
    for scenario_id, tags in tags_by_scenario.items():
        for obj in created[scenario_id]:
            obj.tags = with_tags(obj.tags, tags)


async def pool_tag_keys(db: AsyncSession, scenario_id: UUID) -> set[str]:
    """Теги, которые можно выбрать на игру: из пула сценария, кроме тегов фронтов."""
    return set(
        (
            await db.execute(
                select(models.ScenarioTag.key).where(
                    models.ScenarioTag.scenario_id == scenario_id,
                    models.ScenarioTag.kind != "front",
                )
            )
        ).scalars().all()
    )


async def suggested_tags(db: AsyncSession, scenario_id: UUID) -> list[str]:
    """Теги прошлой игры по этому сценарию или по его запущенной копии."""
    copy = aliased(models.Scenario)
    last = (
        await db.execute(
            select(models.GameSession.default_tags)
            .join(copy, copy.id == models.GameSession.scenario_id)
            .where(
                or_(copy.id == scenario_id, copy.source_scenario_id == scenario_id),
                # NULL — игра была до появления тегов: мастер ничего не выбирал.
                models.GameSession.default_tags.is_not(None),
            )
            .order_by(models.GameSession.created_at.desc())
            .limit(1)
        )
    ).scalar_one_or_none()
    if not last:
        return []
    pool = await pool_tag_keys(db, scenario_id)
    return [key for key in last if key in pool]


async def replace_tag_key(db: AsyncSession, scenario_id: UUID, old: str, new: str | None) -> None:
    """Тег переименовали или удалили: игры этого сценария не должны ставить прежний."""
    games = (
        await db.execute(
            select(models.GameSession).where(
                models.GameSession.scenario_id == scenario_id,
                models.GameSession.default_tags.is_not(None),
            )
        )
    ).scalars().all()
    for game in games:
        if old in (game.default_tags or []):
            game.default_tags = [new if key == old else key for key in game.default_tags if key != old or new]
