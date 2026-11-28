"""Кошелёк: валюты плагина и сценария, обмен нацело, переводы без ухода в минус."""

from __future__ import annotations

import uuid
from types import SimpleNamespace

import pytest

import app.main  # noqa: F401  (resolves circular imports)
from app.services import wallet_service
from app.services.wallet_service import WalletError, convert_amount, merge_currencies

CURRENCIES = [
    {"id": "copper", "title": "Медь", "rate": 1},
    {"id": "silver", "title": "Серебро", "rate": 10},
    {"id": "gold", "title": "Золото", "rate": 100},
]


class _Db:
    def __init__(self):
        self.added = []

    def add(self, obj):
        self.added.append(obj)


def _wallet(**balances):
    return SimpleNamespace(id=uuid.uuid4(), character_id=uuid.uuid4(), data={"balances": balances}, version=1, changed_at=None)


@pytest.fixture(autouse=True)
def _no_live_session(monkeypatch):
    async def never(db, character_id):
        return False

    monkeypatch.setattr(wallet_service, "_session_live_for", never)


def test_scenario_overrides_plugin_currencies():
    merged = merge_currencies([{"id": "coin", "title": "Монеты", "rate": 1}],
                              [{"id": "coin", "title": "Гроши"}, {"id": "gem", "title": "Самоцвет", "rate": 50}])
    assert merged == [{"id": "coin", "title": "Гроши", "rate": 1}, {"id": "gem", "title": "Самоцвет", "rate": 50}]


def test_convert_only_whole():
    assert convert_amount(3, 100, 10) == 30
    assert convert_amount(30, 10, 100) == 3
    with pytest.raises(WalletError):
        convert_amount(15, 10, 100)


@pytest.mark.asyncio
async def test_transfer_writes_two_entries_and_refuses_overdraft():
    db = _Db()
    a, b = _wallet(gold=5), _wallet()
    await wallet_service.transfer(db, a, b, currency="gold", amount=3, reason="за вино", user_id=None, currencies=CURRENCIES)
    assert wallet_service.balances(a) == {"gold": 2} and wallet_service.balances(b) == {"gold": 3}
    entries = [x for x in db.added if getattr(x, "kind", None) == "transfer"]
    assert sorted(e.amount for e in entries) == [-3, 3]
    assert len({e.operation_id for e in entries}) == 1
    with pytest.raises(WalletError):
        await wallet_service.transfer(db, a, b, currency="gold", amount=5, reason="", user_id=None, currencies=CURRENCIES)


@pytest.mark.asyncio
async def test_convert_moves_balances_by_rate():
    db = _Db()
    w = _wallet(gold=2)
    got = await wallet_service.convert(db, w, from_currency="gold", to_currency="silver", amount=1, user_id=None, currencies=CURRENCIES)
    assert got == 10
    assert wallet_service.balances(w) == {"gold": 1, "silver": 10}
    with pytest.raises(WalletError):
        await wallet_service.convert(db, w, from_currency="silver", to_currency="gold", amount=5, user_id=None, currencies=CURRENCIES)


@pytest.mark.asyncio
async def test_unknown_currency_and_overdraft_on_adjust():
    db = _Db()
    w = _wallet(coin=1)
    with pytest.raises(WalletError):
        await wallet_service.adjust(db, w, currency="coin", amount=-2, reason="", user_id=None, currencies=[{"id": "coin", "rate": 1}])
    with pytest.raises(WalletError):
        await wallet_service.adjust(db, w, currency="ruble", amount=1, reason="", user_id=None, currencies=[{"id": "coin", "rate": 1}])
