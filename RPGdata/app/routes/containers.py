"""Контейнеры предметов в редакторе сценария (вне сессии; в сессии — действия сокета)."""

from __future__ import annotations

from typing import Any, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel
from sqlalchemy import or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models, scheme
from app.auth import require_master
from app.infrastructure.database import get_async_session as get_db
from app.plugins.contracts import EntityPayload
from app.services import inventory_service
from app.services.inventory_service import ContainerError

from ._helpers import get_scenario_edit, get_scenario_or_404, notify_active_sessions_for_scenario, validate_entity_data

router = APIRouter(prefix="/scenarios/{scenario_id}/containers", tags=["containers"])


class ContainerCreate(BaseModel):
    name: str = ""
    character_id: Optional[UUID] = None
    npc_id: Optional[UUID] = None
    open_to_players: bool = False


class ContainerPatch(BaseModel):
    name: Optional[str] = None
    open_to_players: Optional[bool] = None
    data: Optional[dict[str, Any]] = None


class ContainerPut(BaseModel):
    item_id: UUID
    qty: Optional[int] = None


async def _fresh(db: AsyncSession, container_id: UUID) -> scheme.ItemContainerOut:
    """Контейнер после commit: перечитываем целиком, без ленивой подгрузки в async."""
    container = await db.get(models.Inventory, container_id, populate_existing=True)
    return scheme.ItemContainerOut.model_validate(container)


def _in_scenario(scenario_id: UUID):
    members = select(models.CharacterScenario.character_id).where(models.CharacterScenario.scenario_id == scenario_id)
    npcs = select(models.NPC.id).where(models.NPC.scenario_id == scenario_id)
    return or_(
        models.Inventory.scenario_id == scenario_id,
        models.Inventory.character_id.in_(members),
        models.Inventory.npc_id.in_(npcs),
    )


async def _container_or_404(db: AsyncSession, scenario_id: UUID, container_id: UUID) -> models.Inventory:
    container = (
        await db.execute(
            select(models.Inventory).where(models.Inventory.id == container_id, _in_scenario(scenario_id))
        )
    ).scalars().first()
    if container is None:
        raise HTTPException(status_code=404, detail="Контейнер не найден")
    return container


async def _owner_in_scenario(db: AsyncSession, scenario_id: UUID, character_id: UUID | None, npc_id: UUID | None) -> None:
    if character_id is not None:
        link = (
            await db.execute(
                select(models.CharacterScenario).where(
                    models.CharacterScenario.character_id == character_id,
                    models.CharacterScenario.scenario_id == scenario_id,
                )
            )
        ).scalars().first()
        if link is None:
            raise HTTPException(status_code=404, detail="Персонаж не в этом сценарии")
    if npc_id is not None:
        npc = await db.get(models.NPC, npc_id)
        if npc is None or npc.scenario_id != scenario_id:
            raise HTTPException(status_code=404, detail="НПС не в этом сценарии")


@router.get("", response_model=List[scheme.ItemContainerOut])
async def list_containers(
    character_id: Optional[UUID] = None,
    npc_id: Optional[UUID] = None,
    shared: bool = False,
    scenario: models.Scenario = Depends(get_scenario_or_404),
    db: AsyncSession = Depends(get_db),
):
    """Контейнеры владельца (character_id / npc_id) или общие (shared=true) этого сценария."""
    q = select(models.Inventory).where(_in_scenario(scenario.id))
    if character_id is not None:
        q = q.where(models.Inventory.character_id == character_id)
    elif npc_id is not None:
        q = q.where(models.Inventory.npc_id == npc_id)
    elif shared:
        q = q.where(models.Inventory.character_id.is_(None), models.Inventory.npc_id.is_(None))
    rows = (await db.execute(q)).scalars().all()
    rows = sorted(rows, key=lambda c: (not c.is_default, c.sort_order, c.name or ""))
    return [scheme.ItemContainerOut.model_validate(c) for c in rows]


@router.post("", response_model=scheme.ItemContainerOut)
async def create_container(
    payload: ContainerCreate,
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
):
    await _owner_in_scenario(db, scenario.id, payload.character_id, payload.npc_id)
    try:
        container = await inventory_service.create_container(
            db,
            scenario_id=scenario.id,
            name=payload.name,
            character_id=payload.character_id,
            npc_id=payload.npc_id,
            open_to_players=payload.open_to_players,
        )
    except ContainerError as exc:
        raise HTTPException(status_code=400, detail=str(exc))
    await db.commit()
    await notify_active_sessions_for_scenario(db, scenario, ["characters", "npcs"])
    return await _fresh(db, container.id)


@router.patch("/{container_id}", response_model=scheme.ItemContainerOut)
async def update_container(
    container_id: UUID,
    payload: ContainerPatch,
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(require_master),
):
    container = await _container_or_404(db, scenario.id, container_id)
    if payload.name is not None:
        container.name = payload.name.strip() or container.name
    if payload.open_to_players is not None and container.character_id is None and container.npc_id is None:
        container.open_to_players = payload.open_to_players
    if payload.data is not None:
        res = await validate_entity_data(
            db=db,
            scenario_id=scenario.id,
            entity="container",
            payload=EntityPayload(data=payload.data, tags=[]),
        )
        if not res.ok and any("Unknown route" in (i.message or "") for i in (res.issues or [])):
            container.data = dict(payload.data)  # плагин без поддержки контейнеров
        elif not res.ok:
            raise HTTPException(status_code=422, detail=[i.model_dump() for i in res.issues or []])
        else:
            container.data = dict(res.result.data or {})
    await db.commit()
    await notify_active_sessions_for_scenario(db, scenario, ["characters", "npcs"])
    return await _fresh(db, container.id)


@router.delete("/{container_id}")
async def delete_container(
    container_id: UUID,
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
):
    await _container_or_404(db, scenario.id, container_id)
    try:
        await inventory_service.delete_container(db, container_id)
    except ContainerError as exc:
        raise HTTPException(status_code=400, detail=str(exc))
    await db.commit()
    await notify_active_sessions_for_scenario(db, scenario, ["characters", "npcs", "items"])
    return {"ok": True}


@router.post("/{container_id}/items", response_model=scheme.ItemContainerOut)
async def put_item(
    container_id: UUID,
    payload: ContainerPut,
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
):
    """Положить предмет (или часть стопки) в контейнер. Одинаковые из шаблона складываются."""
    await _container_or_404(db, scenario.id, container_id)
    item = await db.get(models.GameItem, payload.item_id)
    if item is None or item.scenario_id not in (scenario.id, None):
        raise HTTPException(status_code=404, detail="Предмет не найден")
    try:
        await inventory_service.move_item(db, item_id=payload.item_id, to_container_id=container_id, qty=payload.qty)
    except ContainerError as exc:
        raise HTTPException(status_code=400, detail=str(exc))
    await db.commit()
    await notify_active_sessions_for_scenario(db, scenario, ["characters", "npcs", "items"])
    return await _fresh(db, container_id)
