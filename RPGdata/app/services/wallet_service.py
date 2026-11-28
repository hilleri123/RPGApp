"""Кошелёк персонажа: остатки по валютам, переводы, обмен по курсам и журнал движений.

Суммы целые. Курс валюты — сколько базовых единиц в одной её единице; обмен допускается,
только если результат получается целым. В минус кошелёк не уходит.
"""

from __future__ import annotations

import copy
import uuid
from datetime import datetime, timezone
from typing import Any, Optional
from uuid import UUID

from sqlalchemy import or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.models.object_change import ObjectChange


class WalletError(ValueError):
    """Операция невозможна: нет валюты, мало денег, нецелый обмен, нет прав."""


# ── валюты ─────────────────────────────────────────────────────────────────────

def merge_currencies(plugin_rows: list[dict], scenario_rows: list[dict] | None) -> list[dict]:
    """Валюты плагина, перекрытые и дополненные валютами сценария (по id)."""
    out: dict[str, dict] = {}
    for row in plugin_rows or []:
        if row.get("id"):
            out[str(row["id"])] = {"id": str(row["id"]), "title": row.get("title") or str(row["id"]), "rate": int(row.get("rate") or 1)}
    for row in scenario_rows or []:
        if not isinstance(row, dict) or not row.get("id"):
            continue
        cid = str(row["id"])
        base = out.get(cid, {"id": cid, "title": cid, "rate": 1})
        out[cid] = {
            "id": cid,
            "title": row.get("title") or base["title"],
            "rate": max(1, int(row.get("rate") or base["rate"])),
        }
    return list(out.values())


async def currencies_for_scenario(db: AsyncSession, scenario_id: UUID | None) -> list[dict]:
    from app.plugins.resolver import get_factory_from_db

    plugin_rows: list[dict] = []
    scenario_rows: list[dict] = []
    if scenario_id is not None:
        scenario = await db.get(models.Scenario, scenario_id)
        scenario_rows = list(((scenario.data or {}) if scenario else {}).get("currencies") or [])
        try:
            factory = await get_factory_from_db(db, scenario_id, None)
            cfg = factory.handle(kind="config", entity="wallet", payload={}, context={}) if factory else {}
            plugin_rows = list((cfg or {}).get("currencies") or [])
        except Exception:
            plugin_rows = []
    if not plugin_rows:
        from plugins.common.protocols.default_managers import DEFAULT_CURRENCIES

        plugin_rows = DEFAULT_CURRENCIES
    return merge_currencies(plugin_rows, scenario_rows)


def convert_amount(amount: int, from_rate: int, to_rate: int) -> int:
    base = int(amount) * int(from_rate)
    if base % int(to_rate):
        raise WalletError(f"{amount} не обменивается нацело: курс {from_rate}:{to_rate}")
    return base // int(to_rate)


# ── кошелёк ────────────────────────────────────────────────────────────────────

async def ensure_wallet(db: AsyncSession, character_id: UUID) -> models.Wallet:
    wallet = (
        await db.execute(select(models.Wallet).where(models.Wallet.character_id == character_id))
    ).scalars().first()
    if wallet is None:
        wallet = models.Wallet(id=uuid.uuid4(), character_id=character_id, data={"balances": {}})
        db.add(wallet)
        await db.flush()
    return wallet


def balances(wallet: models.Wallet) -> dict[str, int]:
    return {str(k): int(v or 0) for k, v in ((wallet.data or {}).get("balances") or {}).items()}


async def _session_live_for(db: AsyncSession, character_id: UUID) -> bool:
    row = (
        await db.execute(
            select(models.GameSession.id)
            .join(
                models.CharacterScenario,
                or_(
                    models.CharacterScenario.scenario_id == models.GameSession.launched_scenario_id,
                    models.CharacterScenario.scenario_id == models.GameSession.scenario_id,
                ),
            )
            .where(models.CharacterScenario.character_id == character_id, models.GameSession.is_active.is_(True))
            .limit(1)
        )
    ).first()
    return row is not None


async def _store(db: AsyncSession, wallet: models.Wallet, new_balances: dict[str, int]) -> None:
    data = copy.deepcopy(wallet.data or {})
    data["balances"] = {k: v for k, v in new_balances.items() if v}
    wallet.data = data
    wallet.version = int(wallet.version or 1) + 1
    wallet.changed_at = datetime.now(timezone.utc)
    # Объекты сессии доставляются по журналу: версия видна, только пока сессия идёт.
    if await _session_live_for(db, wallet.character_id):
        db.add(ObjectChange(object_type="wallet", object_id=wallet.id, version=wallet.version, op="updated"))


def _entry(wallet, currency, amount, kind, reason, op_id, user_id, counterparty=None) -> models.WalletEntry:
    return models.WalletEntry(
        id=uuid.uuid4(),
        wallet_id=wallet.id,
        currency_id=currency,
        amount=int(amount),
        kind=kind,
        reason=reason or "",
        counterparty_wallet_id=counterparty.id if counterparty is not None else None,
        operation_id=op_id,
        created_by_user_id=user_id,
    )


def _known(currencies: list[dict], currency: str) -> dict:
    found = next((c for c in currencies if c["id"] == currency), None)
    if found is None:
        raise WalletError(f"Неизвестная валюта: {currency}")
    return found


async def adjust(
    db: AsyncSession,
    wallet: models.Wallet,
    *,
    currency: str,
    amount: int,
    reason: str,
    user_id: UUID | None,
    currencies: list[dict],
) -> None:
    """Начислить (amount > 0) или списать (amount < 0) — мастерская операция."""
    _known(currencies, currency)
    if not amount:
        raise WalletError("Сумма не может быть нулевой")
    current = balances(wallet)
    left = current.get(currency, 0) + int(amount)
    if left < 0:
        raise WalletError(f"Не хватает: есть {current.get(currency, 0)}")
    current[currency] = left
    db.add(_entry(wallet, currency, amount, "adjust", reason, uuid.uuid4(), user_id))
    await _store(db, wallet, current)


async def transfer(
    db: AsyncSession,
    source: models.Wallet,
    target: models.Wallet,
    *,
    currency: str,
    amount: int,
    reason: str,
    user_id: UUID | None,
    currencies: list[dict],
) -> None:
    _known(currencies, currency)
    if amount <= 0:
        raise WalletError("Переводится положительная сумма")
    if source.id == target.id:
        raise WalletError("Перевод самому себе")
    src = balances(source)
    if src.get(currency, 0) < amount:
        raise WalletError(f"Не хватает: есть {src.get(currency, 0)}")
    dst = balances(target)
    src[currency] = src.get(currency, 0) - amount
    dst[currency] = dst.get(currency, 0) + amount
    op_id = uuid.uuid4()
    db.add(_entry(source, currency, -amount, "transfer", reason, op_id, user_id, counterparty=target))
    db.add(_entry(target, currency, amount, "transfer", reason, op_id, user_id, counterparty=source))
    await _store(db, source, src)
    await _store(db, target, dst)


async def convert(
    db: AsyncSession,
    wallet: models.Wallet,
    *,
    from_currency: str,
    to_currency: str,
    amount: int,
    user_id: UUID | None,
    currencies: list[dict],
    reason: str = "",
) -> int:
    """Обмен amount единиц from_currency на to_currency по курсам. Возвращает полученное."""
    src_cur = _known(currencies, from_currency)
    dst_cur = _known(currencies, to_currency)
    if from_currency == to_currency:
        raise WalletError("Обмен валюты на саму себя")
    if amount <= 0:
        raise WalletError("Обменивается положительная сумма")
    got = convert_amount(amount, src_cur["rate"], dst_cur["rate"])
    current = balances(wallet)
    if current.get(from_currency, 0) < amount:
        raise WalletError(f"Не хватает: есть {current.get(from_currency, 0)}")
    current[from_currency] = current.get(from_currency, 0) - amount
    current[to_currency] = current.get(to_currency, 0) + got
    op_id = uuid.uuid4()
    db.add(_entry(wallet, from_currency, -amount, "convert", reason or "обмен", op_id, user_id))
    db.add(_entry(wallet, to_currency, got, "convert", reason or "обмен", op_id, user_id))
    await _store(db, wallet, current)
    return got


async def journal(db: AsyncSession, wallet_id: UUID, limit: int = 50) -> list[models.WalletEntry]:
    rows = (
        await db.execute(
            select(models.WalletEntry)
            .where(models.WalletEntry.wallet_id == wallet_id)
            .order_by(models.WalletEntry.created_at.desc())
            .limit(limit)
        )
    ).scalars().all()
    return list(rows)


async def wallet_body(db: AsyncSession, wallet: models.Wallet, *, currencies: list[dict], limit: int = 50) -> dict[str, Any]:
    """Кошелёк для клиента: валюты с курсами, остатки и последние движения."""
    entries = await journal(db, wallet.id, limit)
    others = {e.counterparty_wallet_id for e in entries if e.counterparty_wallet_id}
    names: dict[UUID, str] = {}
    if others:
        rows = (
            await db.execute(
                select(models.Wallet.id, models.PlayerCharacter.name)
                .join(models.PlayerCharacter, models.PlayerCharacter.id == models.Wallet.character_id)
                .where(models.Wallet.id.in_(others))
            )
        ).all()
        names = {wid: name for wid, name in rows}
    return {
        "id": str(wallet.id),
        "character_id": str(wallet.character_id),
        "version": wallet.version,
        "data": dict(wallet.data or {}),
        "balances": balances(wallet),
        "currencies": currencies,
        "entries": [
            {
                "id": str(e.id),
                "currency_id": e.currency_id,
                "amount": int(e.amount),
                "kind": e.kind,
                "reason": e.reason or "",
                "counterparty": names.get(e.counterparty_wallet_id) if e.counterparty_wallet_id else None,
                "operation_id": str(e.operation_id),
                "created_at": e.created_at.isoformat() if e.created_at else None,
            }
            for e in entries
        ],
    }
