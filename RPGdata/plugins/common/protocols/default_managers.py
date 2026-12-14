"""Менеджеры сущностей по умолчанию: плагин без своей реализации всё равно понимает их data."""

from __future__ import annotations

from typing import Any

from ..types import PluginPayload, ValidateResult


class DefaultContainersManager:
    """Контейнер предметов. data — словарь как есть; плагин может переопределить."""

    kind = "container"

    def __init__(self, codex: Any = None) -> None:
        self._codex = codex

    def config(self, context: dict[str, Any] | None = None) -> dict[str, Any]:
        return {"initialData": self.init(context)}

    def init(self, context: dict[str, Any] | None = None) -> dict[str, Any]:
        return {}

    def validate_and_enrich(self, payload: Any, context: dict[str, Any] | None = None) -> ValidateResult:
        data = dict((payload or {}).get("data") or {})
        tags = list((payload or {}).get("tags") or [])
        return ValidateResult(ok=True, issues=[], result=PluginPayload(data=data, tags=tags))


DEFAULT_CURRENCIES: list[dict[str, Any]] = [{"id": "coin", "title": "Монеты", "rate": 1}]


class DefaultWalletsManager:
    """Кошелёк персонажа: валюты и курсы. Курс — сколько базовых единиц в одной единице валюты.

    Плагин задаёт валюты атрибутом кодекса `currencies` (список {id, title, rate}) или
    своим менеджером; мастер перекрывает их в данных сценария (`currencies`).
    """

    kind = "wallet"

    def __init__(self, codex: Any = None) -> None:
        self._codex = codex

    def currencies(self, context: dict[str, Any] | None = None) -> list[dict[str, Any]]:
        own = getattr(self._codex, "currencies", None)
        rows = own() if callable(own) else own
        return [dict(r) for r in (rows or DEFAULT_CURRENCIES)]

    def config(self, context: dict[str, Any] | None = None) -> dict[str, Any]:
        return {"currencies": self.currencies(context), "initialData": self.init(context)}

    def init(self, context: dict[str, Any] | None = None) -> dict[str, Any]:
        return {"balances": {}}

    def validate_and_enrich(self, payload: Any, context: dict[str, Any] | None = None) -> ValidateResult:
        data = dict((payload or {}).get("data") or {})
        data["balances"] = {str(k): int(v or 0) for k, v in (data.get("balances") or {}).items()}
        return ValidateResult(ok=True, issues=[], result=PluginPayload(data=data, tags=[]))
