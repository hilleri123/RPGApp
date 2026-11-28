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
