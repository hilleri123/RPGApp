"""Чем ядро обменивается с правилами: карточка, сцена, шаг хода.

Модуль ничего не тянет из `app`: его берут и схемы, и менеджеры сессии.
"""

from __future__ import annotations

from typing import Annotated, Any, Literal, Optional
from uuid import UUID

from pydantic import BaseModel, BeforeValidator, ConfigDict, Field

# ── карточка ────────────────────────────────────────────────────────────────


class EntityPayload(BaseModel):
    data: dict[str, Any] = Field(default_factory=dict)
    tags: list[str] = Field(default_factory=list)


class ValidationResult(BaseModel):
    """Ответ правил о карточке, как он есть."""

    ok: bool
    issues: list[dict[str, Any]] = Field(default_factory=list)
    result: Optional[EntityPayload]


class ValidationIssue(BaseModel):
    path: str
    message: str
    icon: Optional[str] = None
    level: Literal["error", "warning"] = "error"


class ValidateResult(BaseModel):
    """То же для клиента."""

    ok: bool
    issues: list[ValidationIssue] = []
    result: Optional[EntityPayload] = None


# ── ход ─────────────────────────────────────────────────────────────────────


class ActionParticipants(BaseModel):
    gmUserId: Optional[UUID] = None
    initiatorUserId: Optional[UUID] = None
    participants: list[UUID]
    placeholders: dict[str, UUID] = Field(default_factory=dict)


class Workflow(BaseModel):
    actionKey: str
    stageKey: str
    stageData: dict[str, Any] = Field(default_factory=dict)
    context: dict[str, Any] = Field(default_factory=dict)
    status: Literal["active", "completed", "canceled"] = "active"
    tags: list[str] = Field(default_factory=list)


class TurnResult(BaseModel):
    """Ответ правил на шаг хода. Операции применяет app/rules/operations.py."""

    ok: bool
    issues: list[dict[str, Any]] = Field(default_factory=list)
    workflow: Workflow
    participantIds: list[UUID] = Field(default_factory=list)
    operations: list[dict[str, Any]] = Field(default_factory=list)
    logEvents: list[dict[str, Any]] = Field(default_factory=list)
    can_close: bool = False


# ── сцена ───────────────────────────────────────────────────────────────────

Url = Annotated[Optional[str], BeforeValidator(lambda v: None if v is None else str(v))]


class _Entity(BaseModel):
    model_config = ConfigDict(extra="allow")

    id: UUID
    name: str
    tags: Optional[list[str]] = Field(default_factory=list)
    data: dict[str, Any] = Field(default_factory=dict)


class ItemContext(_Entity):
    qty: int = 1
    equipped: bool = False
    icon_url: Url = None
    img_url: Url = None


class ContainerContext(BaseModel):
    """Контейнер предметов. Правила видят предметы персонажа только в контейнерах."""

    model_config = ConfigDict(extra="allow")

    id: UUID
    name: str = ""
    data: dict[str, Any] = Field(default_factory=dict)
    open_to_players: bool = False
    is_default: bool = False
    items: list[ItemContext] = Field(default_factory=list)


class CharacterContext(_Entity):
    short_desc: Optional[str] = None
    story: Optional[str] = None
    icon_url: Url = None
    img_url: Url = None
    containers: list[ContainerContext] = Field(default_factory=list)


class NPCContext(_Entity):
    description_for_master: Optional[str] = None
    description_for_players: Optional[str] = None
    icon_url: Url = None
    img_url: Url = None
    containers: list[ContainerContext] = Field(default_factory=list)


class LocationContext(_Entity):
    map_url: Url = None
    map_width: Optional[int] = None
    map_height: Optional[int] = None


class SceneContext(BaseModel):
    id: UUID
    name: str
    location: Optional[LocationContext] = None
    characters: list[CharacterContext] = Field(default_factory=list)
    npcs: list[NPCContext] = Field(default_factory=list)
    items: list[ItemContext] = Field(default_factory=list)
    obstacles: list[_Entity] = Field(default_factory=list)
    data: dict[str, Any]


class Links(BaseModel):
    characterToUserId: dict[UUID, UUID]


class _User(BaseModel):
    id: UUID
    full_name: Optional[str] = None
    img_url: Url = None


class _Player(BaseModel):
    id: UUID
    user: _User


class ScenePayload(BaseModel):
    scene: SceneContext
    players: list[_Player] = Field(default_factory=list)
    links: Links = Field(default_factory=lambda: Links(characterToUserId={}))


class ActionContext(ScenePayload):
    actionKey: str
    actorUserId: UUID
    participants: ActionParticipants
    workflow: Optional[Workflow] = None
    input: Optional[dict[str, Any]] = None
