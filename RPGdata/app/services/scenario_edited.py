"""Когда мастер последний раз правил заготовку: по этому список сценариев ставит свежие наверх.

Правок много и они разные (локации, NPC, фабрики, импорт, API по токену), поэтому отметка
ставится в одном месте, при записи в базу. Запущенные копии не отмечаются: их меняет игра,
а не подготовка. Чаще раза в минуту строку сценария не трогаем, чтобы правки не ждали друг друга.
"""

from __future__ import annotations

from uuid import UUID

from sqlalchemy import event, select, text
from sqlalchemy.orm import Session

from app import models

_OWNED = (
    models.NPC, models.GameItem, models.Location, models.Note, models.Counter, models.Obstacle,
    models.StoryBeat, models.Front, models.ScenarioTodo, models.ScenarioTag, models.CharacterScenario,
)

_TOUCH = text("""
    UPDATE scenario SET edited_at = now()
    WHERE id = ANY(:ids) AND NOT coalesce(is_session_snapshot, false) AND source_scenario_id IS NULL
      AND (edited_at IS NULL OR edited_at < now() - interval '1 minute')
""")


def _edited(session: Session) -> set[UUID]:
    ids: set[UUID] = set()
    heroes: set[UUID] = set()
    for obj in (*session.new, *session.dirty, *session.deleted):
        if isinstance(obj, models.Scenario) and obj.id:
            ids.add(obj.id)
        elif isinstance(obj, _OWNED) and getattr(obj, "scenario_id", None):
            ids.add(obj.scenario_id)
        elif isinstance(obj, models.PlayerCharacter) and obj.id and session.is_modified(obj):
            heroes.add(obj.id)
    if heroes:
        with session.no_autoflush:
            ids |= set(session.execute(
                select(models.CharacterScenario.scenario_id).where(models.CharacterScenario.character_id.in_(heroes))
            ).scalars())
    return ids


@event.listens_for(Session, "before_flush")
def _mark_edited(session: Session, _flush_context, _instances) -> None:
    ids = _edited(session)
    if ids:
        with session.no_autoflush:
            session.execute(_TOUCH, {"ids": list(ids)})
