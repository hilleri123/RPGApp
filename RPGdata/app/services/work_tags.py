"""Рабочие теги мастера и теги фронтов.

Рабочие теги. Мастер выбирает вверху редактора сценария теги, над которыми сейчас
работает (например, «Швейцария»). Клиент присылает их заголовком `X-Work-Tags`, и всё
новое в этом сценарии получает их само: диалоги, фабрики, заготовки сцен — в одном
месте, при сохранении в базу. Тот же приём, что у тегов игры (session_tags.py).

Теги фронтов. У фронта есть свой тег. Объект с этим тегом — участник фронта, и наоборот:
поставили тег (в том числе рабочим тегом при создании) — объект вошёл во фронт, сняли —
вышел.
"""

from __future__ import annotations

import uuid
from contextvars import ContextVar
from dataclasses import dataclass
from urllib.parse import unquote
from uuid import UUID

from sqlalchemy import event, select
from sqlalchemy.orm import Session, attributes

from app import models

HEADER = b"x-work-tags"


@dataclass(frozen=True)
class WorkTags:
    scenario_id: UUID
    keys: tuple[str, ...]


_current: ContextVar[WorkTags | None] = ContextVar("work_tags", default=None)


def parse_header(raw: str) -> WorkTags | None:
    """`<id сценария> <ключ>,<ключ>`; ключи закодированы как в URL."""
    head, _, rest = raw.strip().partition(" ")
    try:
        scenario_id = UUID(head)
    except ValueError:
        return None
    keys = tuple(dict.fromkeys(unquote(k).strip() for k in rest.split(",") if k.strip()))
    return WorkTags(scenario_id, keys) if keys else None


class WorkTagsMiddleware:
    """Кладёт рабочие теги запроса туда, где их увидит сохранение в базу."""

    def __init__(self, app) -> None:
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope["type"] != "http":
            return await self.app(scope, receive, send)
        raw = next((v for k, v in scope.get("headers") or [] if k == HEADER), None)
        work = parse_header(raw.decode("latin-1")) if raw else None
        token = _current.set(work)
        try:
            return await self.app(scope, receive, send)
        finally:
            _current.reset(token)


_OWN_SCENARIO = (
    models.NPC, models.GameItem, models.Location, models.Note,
    models.Counter, models.Obstacle, models.StoryBeat,
)

FRONT_ENTITY = {
    models.NPC: "npc",
    models.StoryBeat: "story_beat",
    models.GameItem: "item",
    models.Counter: "counter",
    models.Location: "location",
}


def _with(tags, extra) -> list[str]:
    return list(dict.fromkeys([*(tags or []), *extra]))


def _new_characters(session: Session, scenario_id: UUID) -> list:
    """Персонаж попадает в сценарий отдельной строкой связи."""
    out = []
    for link in session.new:
        if isinstance(link, models.CharacterScenario) and link.scenario_id == scenario_id:
            hero = link.__dict__.get("character")
            if hero is None and link.character_id:
                hero = next((o for o in session.new
                             if isinstance(o, models.PlayerCharacter) and o.id == link.character_id), None)
            if hero is not None and hero in session.new:
                out.append(hero)
    return out


def _apply_work_tags(session: Session) -> None:
    work = _current.get()
    if work is None:
        return
    fresh = [
        obj for obj in session.new
        if isinstance(obj, _OWN_SCENARIO)
        and obj.scenario_id == work.scenario_id
        and not getattr(obj, "_skip_session_tags", False)
    ] + _new_characters(session, work.scenario_id)
    if not fresh:
        return
    with session.no_autoflush:
        pool = set(session.execute(
            select(models.ScenarioTag.key).where(
                models.ScenarioTag.scenario_id == work.scenario_id,
                models.ScenarioTag.key.in_(work.keys),
            )
        ).scalars())
    keys = [k for k in work.keys if k in pool]
    if not keys:
        return
    for obj in fresh:
        obj.tags = _with(obj.tags, keys)


def _tag_changes(session: Session):
    """(объект, добавленные теги, снятые теги) для участников фронтов в этой записи."""
    for obj in session.new:
        if type(obj) in FRONT_ENTITY and obj.scenario_id and obj.tags:
            yield obj, set(obj.tags), set()
    for obj in session.dirty:
        if type(obj) not in FRONT_ENTITY or not obj.scenario_id:
            continue
        hist = attributes.get_history(obj, "tags")
        if not hist.has_changes():
            continue
        before = set(next(iter(hist.deleted), None) or [])
        after = set(obj.tags or [])
        if before != after:
            yield obj, after - before, before - after


def _sync_front_members(session: Session) -> None:
    changes = list(_tag_changes(session))
    if not changes:
        return
    scenario_ids = {obj.scenario_id for obj, _, _ in changes}
    with session.no_autoflush:
        fronts = {
            (scenario_id, key): front_id
            for scenario_id, key, front_id in session.execute(
                select(models.ScenarioTag.scenario_id, models.ScenarioTag.key, models.ScenarioTag.front_id).where(
                    models.ScenarioTag.scenario_id.in_(scenario_ids),
                    models.ScenarioTag.kind == "front",
                    models.ScenarioTag.front_id.is_not(None),
                )
            )
        }
    if not fronts:
        return
    pending = {
        (m.front_id, m.entity_type, m.entity_id)
        for m in session.new if isinstance(m, models.FrontMember)
    }
    for obj, added, removed in changes:
        kind = FRONT_ENTITY[type(obj)]
        for key in added:
            front_id = fronts.get((obj.scenario_id, key))
            if front_id is None:
                continue
            if obj.id is None:
                obj.id = uuid.uuid4()
            if (front_id, kind, obj.id) in pending:
                continue
            with session.no_autoflush:
                stored = session.execute(
                    select(models.FrontMember).where(
                        models.FrontMember.front_id == front_id,
                        models.FrontMember.entity_type == kind,
                        models.FrontMember.entity_id == obj.id,
                    )
                ).scalars().first()
            if stored is not None and stored not in session.deleted:
                continue
            session.add(models.FrontMember(front_id=front_id, entity_type=kind, entity_id=obj.id))
            pending.add((front_id, kind, obj.id))
        for key in removed:
            front_id = fronts.get((obj.scenario_id, key))
            if front_id is None or obj.id is None:
                continue
            with session.no_autoflush:
                stored = session.execute(
                    select(models.FrontMember).where(
                        models.FrontMember.front_id == front_id,
                        models.FrontMember.entity_type == kind,
                        models.FrontMember.entity_id == obj.id,
                    )
                ).scalars().all()
            for member in stored:
                if member not in session.deleted:
                    session.delete(member)


@event.listens_for(Session, "before_flush")
def _work_tags_and_fronts(session: Session, _flush_context, _instances) -> None:
    _apply_work_tags(session)
    _sync_front_members(session)
