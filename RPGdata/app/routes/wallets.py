"""Кошельки персонажей и валюты сценария в редакторе (вне сессии; в сессии — действия сокета)."""

from __future__ import annotations

import copy
from typing import Any, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth import require_master
from app.infrastructure.database import get_async_session as get_db
from app.services import wallet_service
from app.services.wallet_service import WalletError

from ._helpers import get_scenario_edit, get_scenario_or_404, notify_active_sessions_for_scenario

router = APIRouter(prefix="/scenarios/{scenario_id}", tags=["wallets"])


class CurrencyIn(BaseModel):
    id: str
    title: str = ""
    rate: int = 1


class AdjustIn(BaseModel):
    currency: str
    amount: int
    reason: str = ""


class TransferIn(BaseModel):
    to_character_id: UUID
    currency: str
    amount: int
    reason: str = ""


class ConvertIn(BaseModel):
    from_currency: str
    to_currency: str
    amount: int


async def _member(db: AsyncSession, scenario_id: UUID, character_id: UUID) -> None:
    link = (
        await db.execute(
            select(models.CharacterScenario).where(
                models.CharacterScenario.scenario_id == scenario_id,
                models.CharacterScenario.character_id == character_id,
            )
        )
    ).scalars().first()
    if link is None:
        raise HTTPException(status_code=404, detail="Персонаж не в этом сценарии")


async def _body(db: AsyncSession, scenario_id: UUID, character_id: UUID) -> dict[str, Any]:
    wallet = await wallet_service.ensure_wallet(db, character_id)
    await db.commit()
    wallet = await db.get(models.Wallet, wallet.id, populate_existing=True)
    currencies = await wallet_service.currencies_for_scenario(db, scenario_id)
    return await wallet_service.wallet_body(db, wallet, currencies=currencies)


@router.get("/currencies")
async def list_currencies(
    scenario: models.Scenario = Depends(get_scenario_or_404),
    db: AsyncSession = Depends(get_db),
):
    """Валюты сценария: набор плагина, перекрытый правками мастера."""
    return await wallet_service.currencies_for_scenario(db, scenario.id)


@router.put("/currencies")
async def set_currencies(
    payload: List[CurrencyIn],
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
):
    """Мастер задаёт свои валюты и курсы (перекрывают валюты плагина по id)."""
    data = copy.deepcopy(scenario.data or {})
    data["currencies"] = [
        {"id": c.id.strip(), "title": c.title or c.id, "rate": max(1, int(c.rate))}
        for c in payload
        if c.id.strip()
    ]
    scenario.data = data
    await db.commit()
    return await wallet_service.currencies_for_scenario(db, scenario.id)


@router.get("/characters/{character_id}/wallet")
async def get_wallet(
    character_id: UUID,
    scenario: models.Scenario = Depends(get_scenario_or_404),
    db: AsyncSession = Depends(get_db),
):
    await _member(db, scenario.id, character_id)
    return await _body(db, scenario.id, character_id)


async def _run(db, scenario, character_id, fn):
    await _member(db, scenario.id, character_id)
    currencies = await wallet_service.currencies_for_scenario(db, scenario.id)
    try:
        await fn(currencies)
    except WalletError as exc:
        raise HTTPException(status_code=400, detail=str(exc))
    await db.commit()
    await notify_active_sessions_for_scenario(db, scenario, ["characters"])
    return await _body(db, scenario.id, character_id)


@router.post("/characters/{character_id}/wallet/adjust")
async def adjust_wallet(
    character_id: UUID,
    payload: AdjustIn,
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(require_master),
):
    async def fn(currencies):
        wallet = await wallet_service.ensure_wallet(db, character_id)
        await wallet_service.adjust(
            db, wallet, currency=payload.currency, amount=payload.amount, reason=payload.reason,
            user_id=current_user.id, currencies=currencies,
        )

    return await _run(db, scenario, character_id, fn)


@router.post("/characters/{character_id}/wallet/transfer")
async def transfer_wallet(
    character_id: UUID,
    payload: TransferIn,
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(require_master),
):
    await _member(db, scenario.id, payload.to_character_id)

    async def fn(currencies):
        source = await wallet_service.ensure_wallet(db, character_id)
        target = await wallet_service.ensure_wallet(db, payload.to_character_id)
        await wallet_service.transfer(
            db, source, target, currency=payload.currency, amount=payload.amount, reason=payload.reason,
            user_id=current_user.id, currencies=currencies,
        )

    return await _run(db, scenario, character_id, fn)


@router.post("/characters/{character_id}/wallet/convert")
async def convert_wallet(
    character_id: UUID,
    payload: ConvertIn,
    scenario: models.Scenario = Depends(get_scenario_edit),
    db: AsyncSession = Depends(get_db),
    current_user: models.User = Depends(require_master),
):
    async def fn(currencies):
        wallet = await wallet_service.ensure_wallet(db, character_id)
        await wallet_service.convert(
            db, wallet, from_currency=payload.from_currency, to_currency=payload.to_currency,
            amount=payload.amount, user_id=current_user.id, currencies=currencies,
        )

    return await _run(db, scenario, character_id, fn)
