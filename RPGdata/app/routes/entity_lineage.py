from __future__ import annotations

from typing import Awaitable, Callable
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth import get_current_user
from app.auth.permissions import PERM_EDIT_PARTIAL, PERM_READ
from app.infrastructure.database import get_async_session as get_db
from app import scheme
from app.routes.scenarios.access import require_scenario_access
from app.services.entity_lineage_service import (
    ensure_prep_entity,
    get_entity_lineage,
    patch_entity_lineage_fields,
    sync_entity_lineage,
)
from app.services.live_queue import live_queue
from app.services.session_live_sync import notify_session_snapshot_entity_change

router = APIRouter(prefix="/scenarios", tags=["entity-lineage"])

_SESSION_FIELDS = {
    "npc": "npcs", "game_item": "items", "character": "characters", "location": "locations", "note": "notes",
    "story_beat": "story_beats", "counter": "counters", "obstacle": "obstacles",
}


async def _scenario(db: AsyncSession, user: models.User, scenario_id: UUID | None, permission: str) -> models.Scenario:
    """Обе стороны показывают тайны мастера, поэтому места игрока за столом мало."""
    scenario = await db.get(models.Scenario, scenario_id) if scenario_id else None
    if scenario is None:
        raise HTTPException(status_code=404, detail="Сценарий не найден")
    await require_scenario_access(db, user, scenario, permission, players=False)
    return scenario


async def _lineage(db: AsyncSession, scenario_id: UUID, entity_type: str, entity_id: UUID) -> scheme.EntityLineageOut:
    try:
        return await get_entity_lineage(db, scenario_id=scenario_id, entity_type=entity_type, entity_id=entity_id)
    except ValueError as exc:
        raise HTTPException(status_code=404, detail=str(exc)) from exc


async def _write(
    db: AsyncSession, user: models.User, targets: list[UUID | None], entity_type: str,
    change: Callable[[], Awaitable[scheme.EntityLineageOut]],
) -> scheme.EntityLineageOut:
    """Изменить объект в сценариях `targets`: право нужно на каждый, живая игра — в свой черёд."""
    touched = [await _scenario(db, user, target, PERM_EDIT_PARTIAL) for target in targets]
    async with live_queue(db, [s.id for s in touched]):
        db.expire_all()  # объекты прочитаны до ожидания и могли устареть
        try:
            out = await change()
        except ValueError as exc:
            raise HTTPException(status_code=400, detail=str(exc)) from exc
        for target in targets:
            await notify_session_snapshot_entity_change(
                db, target, [_SESSION_FIELDS[entity_type]] if entity_type in _SESSION_FIELDS else [])
        return out


@router.get("/{scenario_id}/entity-lineage/{entity_type}/{entity_id}")
async def read_entity_lineage(
    scenario_id: UUID,
    entity_type: str,
    entity_id: UUID,
    current_user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    await _scenario(db, current_user, scenario_id, PERM_READ)
    return await _lineage(db, scenario_id, entity_type, entity_id)


@router.post("/{scenario_id}/entity-lineage/sync")
async def sync_lineage(
    scenario_id: UUID,
    payload: scheme.EntityLineageSyncIn,
    current_user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    await _scenario(db, current_user, scenario_id, PERM_READ)
    known = await _lineage(db, scenario_id, payload.entity_type, payload.entity_id)
    target = known.prep_scenario_id if payload.direction == "to_prep" else known.launched_scenario_id
    return await _write(db, current_user, [target], payload.entity_type, lambda: sync_entity_lineage(
        db, scenario_id=scenario_id, entity_type=payload.entity_type, entity_id=payload.entity_id,
        direction=payload.direction))


@router.post("/{scenario_id}/entity-lineage/patch")
async def patch_lineage_fields(
    scenario_id: UUID,
    payload: scheme.EntityLineagePatchIn,
    current_user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    await _scenario(db, current_user, scenario_id, PERM_READ)
    known = await _lineage(db, scenario_id, payload.entity_type, payload.entity_id)
    target = scenario_id if payload.side == "current" else known.prep_scenario_id
    return await _write(db, current_user, [target], payload.entity_type, lambda: patch_entity_lineage_fields(
        db, scenario_id=scenario_id, entity_type=payload.entity_type, entity_id=payload.entity_id,
        side=payload.side, fields=payload.fields))


@router.post("/{scenario_id}/entity-lineage/{entity_type}/{entity_id}/ensure-prep")
async def ensure_prep(
    scenario_id: UUID,
    entity_type: str,
    entity_id: UUID,
    current_user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    scenario = await _scenario(db, current_user, scenario_id, PERM_READ)
    targets = [scenario_id, *([scenario.source_scenario_id] if scenario.source_scenario_id else [])]
    return await _write(db, current_user, targets, entity_type, lambda: ensure_prep_entity(
        db, scenario_id=scenario_id, entity_type=entity_type, entity_id=entity_id))
