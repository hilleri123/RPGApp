"""Контейнер предметов в ответах API и в том, что видят правила."""

from __future__ import annotations

from typing import Any, Dict, Optional
from uuid import UUID

from pydantic import BaseModel, Field, model_validator

from .game_item import GameItemOut


class ContainerItemOut(GameItemOut):
    """Предмет в контейнере: сам предмет плюс количество в стопке."""
    qty: int = 1
    equipped: bool = False


class ItemContainerOut(BaseModel):
    id: UUID
    scenario_id: Optional[UUID] = None
    name: str = ""
    data: Dict[str, Any] = Field(default_factory=dict)
    owner_type: Optional[str] = None
    owner_id: Optional[UUID] = None
    open_to_players: bool = False
    is_default: bool = False
    sort_order: int = 0
    items: list[ContainerItemOut] = Field(default_factory=list)

    @model_validator(mode="before")
    @classmethod
    def _from_orm(cls, obj: Any) -> Any:
        if isinstance(obj, dict) or not hasattr(obj, "__table__"):
            return obj
        owner_type, owner_id = None, None
        if getattr(obj, "character_id", None):
            owner_type, owner_id = "character", obj.character_id
        elif getattr(obj, "npc_id", None):
            owner_type, owner_id = "npc", obj.npc_id
        items = []
        for link in getattr(obj, "links", None) or []:
            item = getattr(link, "item", None)
            if item is None:
                continue
            body = GameItemOut.model_validate(item).model_dump(mode="python")
            body["qty"] = int(link.qty or 1)
            body["equipped"] = bool(link.equipped)
            items.append(body)
        return {
            "id": obj.id,
            "scenario_id": obj.scenario_id,
            "name": obj.name or "",
            "data": dict(obj.data or {}),
            "owner_type": owner_type,
            "owner_id": owner_id,
            "open_to_players": bool(obj.open_to_players),
            "is_default": bool(obj.is_default),
            "sort_order": int(obj.sort_order or 0),
            "items": items,
        }
