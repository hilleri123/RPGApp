"""Комментарии мастера: какие объекты по ним сделаны."""

from __future__ import annotations

from collections import defaultdict
from typing import Any, Iterable
from uuid import UUID

from fastapi import HTTPException
from sqlalchemy import delete, select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.services.scenario_objects import KINDS, kind_of, scope_clause

_KIND_BY_TODO_TYPE = {spec.todo_type: kind for kind, spec in KINDS.items()}


async def replace(db: AsyncSession, todo: models.ScenarioTodo, links: Iterable[tuple[str, UUID]]) -> None:
    """Ссылаться можно только на объекты того же сценария. Без коммита."""
    wanted = list(dict.fromkeys(links))
    for kind, object_id in wanted:
        model = kind_of(kind).model
        found = (await db.execute(
            select(model.id).where(model.id == object_id, scope_clause(model, todo.scenario_id)))).scalar_one_or_none()
        if found is None:
            raise HTTPException(422, f"Нет такого объекта в сценарии: {kind} {object_id}")
    await db.execute(delete(models.ScenarioTodoLink).where(models.ScenarioTodoLink.todo_id == todo.id))
    for kind, object_id in wanted:
        db.add(models.ScenarioTodoLink(todo_id=todo.id, entity_kind=kind, entity_id=object_id))
    await db.flush()


async def links_of(db: AsyncSession, todo_ids: list[UUID]) -> dict[UUID, list[dict[str, Any]]]:
    """Ссылки с нынешними именами. Удалённые объекты пропадают из ответа."""
    out: dict[UUID, list[dict[str, Any]]] = defaultdict(list)
    if not todo_ids:
        return out
    rows = (await db.execute(
        select(models.ScenarioTodoLink).where(models.ScenarioTodoLink.todo_id.in_(todo_ids))
        .order_by(models.ScenarioTodoLink.created_at, models.ScenarioTodoLink.id)
    )).scalars().all()
    names: dict[tuple[str, UUID], str] = {}
    places = dict((await db.execute(  # заготовка сцены открывается внутри своей локации
        select(models.SceneExposure.id, models.SceneExposure.location_id)
        .where(models.SceneExposure.id.in_([row.entity_id for row in rows if row.entity_kind == "expositions"]))
    )).all())
    for kind in {row.entity_kind for row in rows if row.entity_kind in KINDS}:
        model = KINDS[kind].model
        ids = [row.entity_id for row in rows if row.entity_kind == kind]
        for object_id, name in (await db.execute(select(model.id, model.name).where(model.id.in_(ids)))).all():
            names[(kind, object_id)] = name
    for row in rows:
        name = names.get((row.entity_kind, row.entity_id))
        if name is not None:
            out[row.todo_id].append({"kind": row.entity_kind, "id": str(row.entity_id), "name": name,
                                     "location_id": places.get(row.entity_id)})
    return out


async def external(db: AsyncSession, rows: list[models.ScenarioTodo]) -> list[dict[str, Any]]:
    links = await links_of(db, [row.id for row in rows])
    return [
        {
            "id": str(row.id), "text": row.text, "note": row.note, "priority": row.priority.value,
            "about": {
                "kind": _KIND_BY_TODO_TYPE.get(row.element_type.value, row.element_type.value),
                "id": str(row.element_id) if row.element_id else None, "name": row.element_name,
            },
            "page_url": row.page_url, "screenshot_url": row.screenshot_url,
            "answer": row.answer, "is_done": row.is_done, "done_by": row.done_by, "done_at": row.done_at,
            "created_at": row.created_at, "links": links.get(row.id, []),
        }
        for row in rows
    ]
