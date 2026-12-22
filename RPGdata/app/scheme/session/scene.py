from typing import Any, Dict, List, Literal, Optional
from datetime import datetime
from pydantic import BaseModel, ConfigDict, Field, field_validator, model_validator
from uuid import UUID

from ..auth import User
from ..player import PlayerWithCharacter
from ..scenario import FullScenario, Scenario
from ..character import PlayerCharacter
from ..npc import NPC
from ..game_item import GameItem
from ..lobby import Lobby
from ..location import Location
from ..obstacle import ObstacleOut




class SceneElements(BaseModel):
    npcs: List[NPC] = []
    items: List[GameItem] = []
    obstacles: List[ObstacleOut] = []

class SceneElementsInner(BaseModel):
    npc_ids: List[UUID] = []
    item_ids: List[UUID] = []
    obstacle_ids: List[UUID] = []
    obstacles: List[ObstacleOut] = []

    @model_validator(mode="before")
    @classmethod
    def _fill_obstacle_ids(cls, data: Any) -> Any:
        if not isinstance(data, dict) or data.get("obstacle_ids"):
            return data
        ids = []
        for ob in data.get("obstacles") or []:
            if isinstance(ob, dict) and ob.get("id"):
                ids.append(ob["id"])
            elif hasattr(ob, "id"):
                ids.append(ob.id)
        return {**data, "obstacle_ids": ids}


class SceneLocationBucket(BaseModel):
    """Списки объектов одной локации внутри сцены. Корень и подлокации."""
    location_id: UUID
    character_ids: List[UUID] = Field(default_factory=list)
    public: SceneElementsInner = Field(default_factory=SceneElementsInner)
    private: SceneElementsInner = Field(default_factory=SceneElementsInner)


class SceneToken(BaseModel):
    entity_type: Literal["character", "npc", "item", "obstacle"]
    entity_id: UUID
    col: int = 0
    row: int = 0
    span_w: int = 1
    span_h: int = 1
    x: Optional[float] = None
    y: Optional[float] = None


class SceneCanvas(BaseModel):
    """Доска показа: карта одной локации, токены и включённые маски. Локация не меняется."""
    id: UUID
    location_id: UUID
    name: str = ""
    tokens: List[SceneToken] = Field(default_factory=list)
    mask_ids: List[UUID] = Field(default_factory=list)
    grid_on: bool = False


class SceneCanvasOut(SceneCanvas):
    """Холст в ответе клиенту. Карта вложена, потому что игрок может её не «видеть» как локацию."""
    location: Optional[dict[str, Any]] = None


class MapOverlay(BaseModel):
    """Рисунок поверх карты холста. Удаляется вместе с холстом, влитый — исчезает."""
    id: UUID
    location_id: UUID
    canvas_id: Optional[UUID] = None
    name: str = ""
    scene: dict[str, Any] = Field(default_factory=dict)


def _empty_elements() -> SceneElementsInner:
    return SceneElementsInner()


def merged_family_scene_ids(scenes: list, own_scene_ids: set) -> set:
    """Сцены, которые игрок видит вдобавок к своим: семьи с «объединять подсцены».

    Семья — сцена с галочкой и все её подсцены вглубь. Если персонаж игрока стоит
    в любой из них, игрок видит всю семью.
    """
    def field(scene, name):
        return scene.get(name) if isinstance(scene, dict) else getattr(scene, name, None)

    def uid(value):
        return UUID(str(value)) if value else None

    children: dict = {}
    for scene in scenes or []:
        parent = uid(field(scene, "parent_scene_id"))
        if parent:
            children.setdefault(parent, []).append(uid(field(scene, "id")))
    own = {uid(x) for x in own_scene_ids}
    out: set = set()
    for scene in scenes or []:
        if not field(scene, "merge_subscenes"):
            continue
        family, stack = set(), [uid(field(scene, "id"))]
        while stack:
            current = stack.pop()
            if current in family:
                continue
            family.add(current)
            stack.extend(children.get(current, []))
        if family & own:
            out |= family
    return out - own


def sync_scene_projection(scene: "SceneInner") -> None:
    """Корень сцены зеркалит свои списки. character_ids — объединение всех локаций дерева."""
    if not scene.containers:
        scene.containers = [
            SceneLocationBucket(
                location_id=scene.location_id,
                character_ids=list(scene.character_ids or []),
                public=scene.public,
                private=scene.private,
            )
        ]
    root = next((bucket for bucket in scene.containers if bucket.location_id == scene.location_id), None)
    if root is None:
        root = SceneLocationBucket(
            location_id=scene.location_id,
            character_ids=[],
            public=scene.public,
            private=scene.private,
        )
        scene.containers.insert(0, root)
    else:
        root.public = scene.public
        root.private = scene.private
        known = {cid for bucket in scene.containers for cid in bucket.character_ids}
        for cid in scene.character_ids or []:
            if cid not in known:
                root.character_ids.append(cid)
                known.add(cid)
    union: list[UUID] = []
    seen: set[UUID] = set()
    for bucket in scene.containers:
        for cid in bucket.character_ids:
            if cid not in seen:
                seen.add(cid)
                union.append(cid)
    scene.character_ids = union


def remove_scene_character(scene: "SceneInner", character_id: UUID) -> bool:
    """Убрать персонажа из сцены целиком.

    character_ids сцены — объединение контейнеров (sync_scene_projection), поэтому
    вычеркнуть его только из scene.character_ids нельзя: при сохранении он вернётся
    из контейнера локации и останется сразу в двух сценах.
    """
    key = str(character_id)
    changed = False
    for bucket in scene.containers or []:
        kept = [cid for cid in bucket.character_ids if str(cid) != key]
        if len(kept) != len(bucket.character_ids):
            bucket.character_ids = kept
            changed = True
    kept = [cid for cid in (scene.character_ids or []) if str(cid) != key]
    if len(kept) != len(scene.character_ids or []):
        scene.character_ids = kept
        changed = True
    return changed


def switch_scene_root(scene: "SceneInner", location_id: UUID, private: Optional[SceneElementsInner] = None) -> None:
    """Смена корня не стирает списки прежней локации. Новая локация получает свой контейнер."""
    sync_scene_projection(scene)
    scene.location_id = location_id
    bucket = next((item for item in scene.containers if item.location_id == location_id), None)
    if bucket is None:
        bucket = SceneLocationBucket(
            location_id=location_id,
            public=_empty_elements(),
            private=private or _empty_elements(),
        )
        scene.containers.append(bucket)
    scene.public = bucket.public
    scene.private = bucket.private
    sync_scene_projection(scene)


class Scene(BaseModel):
    id: UUID
    name: str
    data: dict[str, Any] = Field(default_factory=dict)
    location: Optional[Location] = None
    characters: List[PlayerCharacter]
    public: SceneElements
    private: SceneElements
    containers: List[SceneLocationBucket] = Field(default_factory=list)
    canvases: List[SceneCanvasOut] = Field(default_factory=list)
    shown_canvas_id: Optional[UUID] = None
    player_canvas: Dict[str, UUID] = Field(default_factory=dict)

    parent_scene_id: Optional[UUID] = None
    # Раскрыта: у сцены заведены подсцены и полоса «↳ подсцены» для неё открыта.
    expanded: bool = False
    # Верхний ряд. Подсцена без этого флага видна только в нижнем ряду родителя.
    in_top_row: bool = False
    # Подсцена показывает карту локации родительской сцены. Видят и мастер, и игроки.
    show_parent_scene_map: bool = False
    # Игрок любой сцены этой семьи (сама сцена и её подсцены) видит их все; чужие объекты — серыми.
    merge_subscenes: bool = False
    # Старые сессии: копия, которую больше не создаём. Поле оставлено, чтобы Redis читался.
    sublocation_of_scene_id: Optional[UUID] = None
    # Локация родительской сцены, если включён показ её карты. В Redis не хранится.
    parent_scene_location: Optional[Location] = None

    datetime: Optional[str] = None

    available_actions: List[Dict[str, Any]] = Field(default_factory=list)



class SceneInner(BaseModel):
    id: UUID
    name: str
    data: dict[str, Any] = Field(default_factory=dict)
    location_id: UUID
    character_ids: List[UUID]
    public: SceneElementsInner
    private: SceneElementsInner
    containers: List[SceneLocationBucket] = Field(default_factory=list)
    canvases: List[SceneCanvas] = Field(default_factory=list)
    shown_canvas_id: Optional[UUID] = None
    player_canvas: Dict[str, UUID] = Field(default_factory=dict)

    parent_scene_id: Optional[UUID] = None
    expanded: bool = False
    in_top_row: bool = False
    show_parent_scene_map: bool = False
    merge_subscenes: bool = False
    sublocation_of_scene_id: Optional[UUID] = None

    datetime: Optional[str] = None

    available_actions_by_role: Dict[str, List[Dict[str, Any]]] = Field(default_factory=dict)

    @model_validator(mode="before")
    @classmethod
    def _default_row_flags(cls, data: Any) -> Any:
        """Старые сцены в Redis без новых полей: корень в верхнем ряду, подсцена — нет."""
        if not isinstance(data, dict):
            return data
        if "in_top_row" not in data:
            data = {**data, "in_top_row": data.get("parent_scene_id") is None}
        if "expanded" not in data:
            data = {**data, "expanded": False}
        if not data.get("containers") and data.get("location_id"):
            data = {
                **data,
                "containers": [{
                    "location_id": data.get("location_id"),
                    "character_ids": data.get("character_ids") or [],
                    "public": data.get("public") or {},
                    "private": data.get("private") or {},
                }],
            }
        return data

