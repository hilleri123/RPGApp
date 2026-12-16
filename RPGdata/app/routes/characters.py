from __future__ import annotations

from typing import List, Optional
from uuid import UUID

from fastapi import APIRouter, Body, Depends, File, Form, HTTPException, Query, UploadFile, status
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy.orm import selectinload

from app.auth import require_master
from app import models, scheme
from app.infrastructure.database import get_async_session as get_db
from app.infrastructure import s3_service
from app.plugins.contracts import EntityPayload
from app.scheme.common import dump_entity_fields
from app.scheme.character import CharacterUpsertPayload, CharacterUpsertResult
from app.services.card_version import check_version, stamped, version_now
from app.services.character_membership import (
    ORIGIN_NATIVE,
    has_any_link,
    in_scenario,
    link_character,
    unlink_character,
)
from ._helpers import get_scenario_or_404, get_scenario_edit, validate_entity_data, apply_item_ownership, notify_active_sessions_for_scenario


router = APIRouter(prefix="/scenarios/{scenario_id}/characters", tags=["characters"])


# ---------------------------------------------------------------------------
# Внутренние утилиты
# ---------------------------------------------------------------------------

def _stmt_character_list(scenario_id: UUID, skip: int, limit: int):
    return (
        select(models.PlayerCharacter)
        .where(in_scenario(scenario_id))
        .order_by(models.PlayerCharacter.name.asc())
        .offset(skip)
        .limit(limit)
    )


def _stmt_character_full(character_id: UUID, scenario_id: UUID):
    return (
        select(models.PlayerCharacter)
        .where(
            models.PlayerCharacter.id == character_id,
            in_scenario(scenario_id),
        )
        .options(
            selectinload(models.PlayerCharacter.owned_item_links)
            .selectinload(models.ItemOwnership.item),
        )
    )



async def _get_character_or_404(db: AsyncSession, character_id: UUID, scenario_id: UUID) -> scheme.PlayerCharacterOut:
    obj = (await db.execute(_stmt_character_full(character_id, scenario_id))).scalars().first()
    if not obj:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail="Персонаж не найден")
    return scheme.PlayerCharacterOut.model_validate(obj)


def _make_entity_payload(payload: CharacterUpsertPayload) -> EntityPayload:
    """Единственное место, где CharacterUpsertPayload → EntityPayload."""
    return EntityPayload(
        data=payload.model_dump(mode="json")["data"],
        tags=payload.tags or [],
    )


# ---------------------------------------------------------------------------
# Эндпоинты
# ---------------------------------------------------------------------------

@router.post("/validate", response_model=scheme.UpsertResult)
async def validate_character(
    payload: CharacterUpsertPayload,
    scenario: models.Scenario = Depends(get_scenario_edit),
    current_user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    result = await validate_entity_data(
        db=db,
        entity="character",
        payload=_make_entity_payload(payload),
        scenario_id=scenario.id,
    )
    return scheme.UpsertResult(**result.model_dump())


@router.get("", response_model=List[scheme.PlayerCharacterList])
async def get_all(
    skip: int = 0,
    limit: int = 100,
    scenario: models.Scenario = Depends(get_scenario_or_404),
    current_user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    rows = (await db.execute(_stmt_character_list(scenario.id, skip, limit))).scalars().all()
    return rows


@router.get("/{character_id}", response_model=scheme.PlayerCharacterOut)
async def get_by_id(
    character_id: UUID,
    scenario: models.Scenario = Depends(get_scenario_or_404),
    current_user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    return stamped(scheme.PlayerCharacterOut, await _get_character_or_404(db, character_id, scenario.id))


@router.post("", response_model=CharacterUpsertResult)
async def create_character(
    data: str = Form(...),
    icon_file: Optional[UploadFile] = File(None),
    img_file: Optional[UploadFile] = File(None),
    scenario: models.Scenario = Depends(get_scenario_edit),
    current_user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    payload = scheme.CharacterUpsertPayload.model_validate_json(data)

    result = await validate_entity_data(
        db=db,
        entity="character",
        payload=_make_entity_payload(payload),
        scenario_id=scenario.id,
    )

    if not result.ok and not payload.force:
        return CharacterUpsertResult(**result.model_dump(), character=None)

    plugin_data = result.result.model_dump(mode="json")
    entity_data = dump_entity_fields(payload, exclude={"owned_items"})
    for k in plugin_data:
        entity_data.pop(k, None)

    obj = models.PlayerCharacter(
        **entity_data,
        **plugin_data,
    )
    db.add(obj)
    await db.flush()
    await link_character(db, obj.id, scenario.id, ORIGIN_NATIVE)
    await db.commit()
    await db.refresh(obj)


    obj.icon_url = await s3_service.upload_file(icon_file, "character/icon", str(obj.id)) \
        if icon_file else (str(payload.icon_url) if payload.icon_url else None)
    obj.img_url = await s3_service.upload_file(img_file, "character/img", str(obj.id)) \
        if img_file else (str(payload.img_url) if payload.img_url else None)

    await db.commit()

    await apply_item_ownership(
        db,
        owner_id=obj.id,
        owner_type=models.OwnerTypeEnum.character,
        scenario_id=scenario.id,
        owned_items=payload.owned_items,
    )
    await db.commit()

    character = await _get_character_or_404(db, obj.id, scenario.id)
    await notify_active_sessions_for_scenario(db, scenario, ["characters"])
    return CharacterUpsertResult(**result.model_dump(), character=character)


@router.put("/{character_id}", response_model=CharacterUpsertResult)
async def update_character(
    character_id: UUID,
    data: str = Form(...),
    icon_file: Optional[UploadFile] = File(None),
    img_file: Optional[UploadFile] = File(None),
    scenario: models.Scenario = Depends(get_scenario_edit),
    current_user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    # Зависимости роутов проверяют права на сценарий из запроса, а не на
    # сущность. Без фильтра по scenario_id мастер сценария A правил бы
    # сущность сценария B, подставив свой scenario_id и чужой id.
    obj = (await db.execute(
        select(models.PlayerCharacter).where(
            models.PlayerCharacter.id == character_id,
            in_scenario(scenario.id),
        )
    )).scalars().first()
    if not obj:
        raise HTTPException(status_code=404, detail="Персонаж не найден")

    payload = scheme.CharacterUpsertPayload.model_validate_json(data)
    await check_version(
        payload.card_version, scheme.PlayerCharacterOut, lambda fresh: _get_character_or_404(fresh, character_id, scenario.id))

    result = await validate_entity_data(
        db=db,
        entity="character",
        payload=_make_entity_payload(payload),
        scenario_id=scenario.id,
    )

    if not result.ok and not payload.force:
        return CharacterUpsertResult(**result.model_dump(), character=None)

    update_fields = dump_entity_fields(
        payload,
        exclude={"owned_items"},
        exclude_unset=True,
        exclude_none=True,
    )
    update_fields["data"] = result.result.data
    update_fields["tags"] = result.result.tags

    for k, v in update_fields.items():
        setattr(obj, k, v)

    obj.icon_url = await s3_service.upload_file(icon_file, "character/icon", str(obj.id)) \
        if icon_file else (str(payload.icon_url) if payload.icon_url else None)
    obj.img_url = await s3_service.upload_file(img_file, "character/img", str(obj.id)) \
        if img_file else (str(payload.img_url) if payload.img_url else None)

    await db.commit()

    await apply_item_ownership(
        db,
        owner_id=obj.id,
        owner_type=models.OwnerTypeEnum.character,
        scenario_id=scenario.id,
        owned_items=payload.owned_items,
    )
    await db.commit()

    character = await _get_character_or_404(db, obj.id, scenario.id)
    await notify_active_sessions_for_scenario(db, scenario, ["characters"])
    version = await version_now(scheme.PlayerCharacterOut, lambda fresh: _get_character_or_404(fresh, character_id, scenario.id))
    return CharacterUpsertResult(**result.model_dump(), character=character, card_version=version)


@router.delete("/{character_id}", response_model=dict)
async def delete_character(
    character_id: UUID,
    scenario: models.Scenario = Depends(get_scenario_edit),
    current_user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    # Зависимости роутов проверяют права на сценарий из запроса, а не на
    # сущность. Без фильтра по scenario_id мастер сценария A правил бы
    # сущность сценария B, подставив свой scenario_id и чужой id.
    obj = (await db.execute(
        select(models.PlayerCharacter).where(
            models.PlayerCharacter.id == character_id,
            in_scenario(scenario.id),
        )
    )).scalars().first()
    if not obj:
        raise HTTPException(status_code=status.HTTP_404_NOT_FOUND, detail="Персонаж не найден")

    from app.services.entity_lineage_service import assert_launched_entity_deletable
    from app.services.session_live_sync import assert_not_in_play

    try:
        assert_launched_entity_deletable(scenario, obj)
        await assert_not_in_play(db, scenario, character_id=character_id)
    except ValueError as exc:
        raise HTTPException(status_code=status.HTTP_400_BAD_REQUEST, detail=str(exc)) from exc

    await unlink_character(db, obj.id, scenario.id)
    still_linked = await has_any_link(db, obj.id)
    application = (
        await db.execute(
            select(models.CharacterApplication.id).where(
                models.CharacterApplication.player_character_id == obj.id
            ).limit(1)
        )
    ).scalar_one_or_none()
    if not still_linked and application is None:
        await db.delete(obj)
    await db.commit()
    await notify_active_sessions_for_scenario(db, scenario, ["characters"], deleted_id=character_id)
    return {"ok": True}
