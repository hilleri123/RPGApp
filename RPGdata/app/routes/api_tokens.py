"""Токены мастера: выпустить, посмотреть, отозвать, прочитать журнал."""

from __future__ import annotations

from datetime import datetime, timezone
from typing import Any, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth import require_master
from app.auth.permissions import PERM_READ
from app.infrastructure.database import get_async_session as get_db
from app.routes._helpers import require_scenario_by_id
from app.services import api_tokens

router = APIRouter(prefix="/api-tokens", tags=["api-tokens"])


class TokenIn(BaseModel):
    name: str = Field(min_length=1, max_length=80)
    scopes: list[Literal["read", "write", "comments", "launched"]] = Field(min_length=1)
    scenario_ids: Optional[list[UUID]] = None  # None — все доступные мастеру
    days: Optional[int] = Field(90, ge=1, le=3650)  # None — бессрочно


def _public(row: models.ApiToken) -> dict[str, Any]:
    return {
        "id": row.id, "name": row.name, "hint": row.hint, "scopes": row.scopes, "scenario_ids": row.scenario_ids,
        "created_at": row.created_at, "expires_at": row.expires_at, "last_used_at": row.last_used_at,
    }


async def _own(db: AsyncSession, token_id: UUID, user: models.User) -> models.ApiToken:
    row = await db.get(models.ApiToken, token_id)
    if row is None or row.user_id != user.id:
        raise HTTPException(404, "Токен не найден")
    return row


@router.get("")
async def list_tokens(user: models.User = Depends(require_master), db: AsyncSession = Depends(get_db)):
    rows = (await db.execute(
        select(models.ApiToken)
        .where(models.ApiToken.user_id == user.id, models.ApiToken.revoked_at.is_(None))
        .order_by(models.ApiToken.created_at.desc())
    )).scalars().all()
    return [_public(row) for row in rows]


@router.post("", status_code=201)
async def create_token(
    body: TokenIn, user: models.User = Depends(require_master), db: AsyncSession = Depends(get_db),
):
    if not body.name.strip():
        raise HTTPException(422, "Нужно название")
    for scenario_id in body.scenario_ids or []:
        await require_scenario_by_id(db, user, scenario_id, PERM_READ)
    row, token = await api_tokens.issue(
        db, user=user, name=body.name, scopes=body.scopes, scenario_ids=body.scenario_ids, days=body.days)
    return {**_public(row), "token": token}


@router.delete("/{token_id}", status_code=204)
async def revoke_token(
    token_id: UUID, user: models.User = Depends(require_master), db: AsyncSession = Depends(get_db),
):
    row = await _own(db, token_id, user)
    if row.revoked_at is None:
        row.revoked_at = datetime.now(timezone.utc)
        await db.commit()


@router.get("/{token_id}/changes")
async def token_changes(
    token_id: UUID, user: models.User = Depends(require_master), db: AsyncSession = Depends(get_db),
):
    """Последние 100 изменений по токену: что было и что стало."""
    await _own(db, token_id, user)
    rows = (await db.execute(
        select(models.ApiChange).where(models.ApiChange.token_id == token_id)
        .order_by(models.ApiChange.created_at.desc()).limit(100)
    )).scalars().all()
    return [
        {"id": r.id, "scenario_id": r.scenario_id, "kind": r.entity_kind, "entity_id": r.entity_id,
         "name": r.entity_name, "action": r.action, "before": r.before, "after": r.after, "created_at": r.created_at}
        for r in rows
    ]
