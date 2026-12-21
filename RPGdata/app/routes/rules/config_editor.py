"""Что показать в редакторе карточки: описание полей, чистый лист, варианты выбора."""

from __future__ import annotations

from typing import Any, Dict
from uuid import UUID

from fastapi import APIRouter, Body, Depends, HTTPException, Request, Response
from fastapi.responses import JSONResponse
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth import get_current_user
from app.auth.permissions import PERM_READ
from app.infrastructure.database import get_async_session as get_db
from app.managers import lobby_manager
from app.rules.resolver import checked_rule, rule_of
from app.routes._helpers import require_scenario_by_id
from app.services.name_generators import enrich_editor_schema_with_name_packs

from .editor_context import EditorInitContext, EditorOptionsContext
from .schema_helpers import compute_schema_etag, rule_card, rule_of_pack

# Роутер отдаёт схемы редакторов, дефолты и опции. Без аутентификации аноним
# перебором UUID вытягивал структуру и справочные данные чужих сценариев.
router = APIRouter(
    prefix="",
    tags=["rules"],
    dependencies=[Depends(get_current_user)],
)


def _schema_response(schema: dict[str, Any], request: Request) -> Response:
    etag = compute_schema_etag(schema)
    if request.headers.get("if-none-match") == etag:
        return Response(status_code=304, headers={"ETag": etag})
    return JSONResponse(content=schema, headers={"ETag": etag, "Cache-Control": "private, max-age=3600"})


def _init_context(raw: dict[str, Any], **where: UUID) -> dict[str, Any]:
    context = EditorInitContext.from_raw(raw)
    for key, value in where.items():
        setattr(context, key, value)
    return context.for_rules()


def _options_context(raw: dict[str, Any], **where: UUID) -> dict[str, Any]:
    context = EditorOptionsContext.from_raw(raw)
    for key, value in where.items():
        setattr(context, key, value)
    return context.for_rules()


# ── сценарий ──────────────────────────────────────────────────────────────────

@router.get("/scenarios/{scenario_id}/{entity}/schema")
async def editor_schema_for_scenario(
    scenario_id: UUID,
    entity: str,
    request: Request,
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(get_current_user),
):
    try:
        await require_scenario_by_id(db, current_user, scenario_id, PERM_READ)
    except HTTPException as denied:
        # Схема — только поля правил, без содержимого сценария. Игроку в лобби
        # она нужна, чтобы показать карточки персонажей ещё до игры.
        if denied.status_code != 403 or not await lobby_manager.user_lobby_has_scenario(current_user.id, scenario_id):
            raise
    schema = await rule_card(await rule_of(db, scenario_id=scenario_id), "schema", entity)
    schema = await enrich_editor_schema_with_name_packs(db, schema, scenario_id=scenario_id)
    return _schema_response(schema, request)


@router.post("/scenarios/{scenario_id}/{entity}/init")
async def editor_init_for_scenario(
    scenario_id: UUID,
    entity: str,
    context: Dict[str, Any] = Body(default={}),
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(get_current_user),
):
    await require_scenario_by_id(db, current_user, scenario_id, PERM_READ)
    rule = await rule_of(db, scenario_id=scenario_id)
    return await rule_card(rule, "init", entity, _init_context(context, scenario_id=scenario_id))


@router.post("/scenarios/{scenario_id}/{entity}/options")
async def editor_options_for_scenario(
    scenario_id: UUID,
    entity: str,
    context: Dict[str, Any] = Body(default={}),
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(get_current_user),
):
    await require_scenario_by_id(db, current_user, scenario_id, PERM_READ)
    rule = await rule_of(db, scenario_id=scenario_id)
    return await rule_card(rule, "options", entity, _options_context(context, scenario_id=scenario_id))


@router.post("/scenarios/{scenario_id}/{entity}/config")
async def editor_config_for_scenario(
    scenario_id: UUID,
    entity: str,
    context: Dict[str, Any] = Body(default={}),
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(get_current_user),
):
    """Deprecated: use GET /schema + POST /init + POST /options."""
    await require_scenario_by_id(db, current_user, scenario_id, PERM_READ)
    return await rule_card(await rule_of(db, scenario_id=scenario_id), "config", entity, _init_context(context))


# ── набор шаблонов ────────────────────────────────────────────────────────────

@router.get("/template_sets/{template_set_id}/{entity}/schema")
async def editor_schema_for_template_set(
    template_set_id: UUID, entity: str, request: Request, db: AsyncSession = Depends(get_db),
):
    return _schema_response(await rule_card(await rule_of_pack(db, template_set_id), "schema", entity), request)


@router.post("/template_sets/{template_set_id}/{entity}/init")
async def editor_init_for_template_set(
    template_set_id: UUID,
    entity: str,
    context: Dict[str, Any] = Body(default={}),
    db: AsyncSession = Depends(get_db),
):
    rule = await rule_of(db, template_set_id=template_set_id)
    return await rule_card(rule, "init", entity, _init_context(context, template_set_id=template_set_id))


@router.post("/template_sets/{template_set_id}/{entity}/options")
async def editor_options_for_template_set(
    template_set_id: UUID,
    entity: str,
    context: Dict[str, Any] = Body(default={}),
    db: AsyncSession = Depends(get_db),
):
    rule = await rule_of(db, template_set_id=template_set_id)
    return await rule_card(rule, "options", entity, _options_context(context, template_set_id=template_set_id))


@router.post("/template_sets/{template_set_id}/{entity}/config")
async def editor_config_for_template_set(
    template_set_id: UUID,
    entity: str,
    context: Dict[str, Any] = Body(default={}),
    db: AsyncSession = Depends(get_db),
):
    """Deprecated: use GET /schema + POST /init + POST /options."""
    return await rule_card(await rule_of(db, template_set_id=template_set_id), "config", entity, _init_context(context))


# ── правила сами по себе ──────────────────────────────────────────────────────

@router.get("/rules/{rule_id_str}/schema/{entity}")
async def editor_schema_by_rule_id(rule_id_str: str, entity: str, request: Request):
    return _schema_response(await rule_card(checked_rule(rule_id_str), "schema", entity), request)


@router.post("/rules/{rule_id_str}/init/{entity}")
async def editor_init_by_rule_id(rule_id_str: str, entity: str, context: Dict[str, Any] = Body(default={})):
    return await rule_card(checked_rule(rule_id_str), "init", entity, _init_context(context))


@router.post("/rules/{rule_id_str}/options/{entity}")
async def editor_options_by_rule_id(rule_id_str: str, entity: str, context: Dict[str, Any] = Body(default={})):
    return await rule_card(checked_rule(rule_id_str), "options", entity, _options_context(context))


@router.get("/rules/{rule_id_str}/editor-config/{entity}")
async def editor_config_by_rule_id(rule_id_str: str, entity: str):
    """Deprecated: use GET /schema + POST /init."""
    return await rule_card(checked_rule(rule_id_str), "config", entity)
