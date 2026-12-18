"""GET пачки объектов: тело по id, проекция по роли. Сцена уходит набором id."""

from __future__ import annotations

from typing import Any
from uuid import UUID

from sqlalchemy import select

from app.infrastructure.database import AsyncSessionLocal
from app.models.inventory import Inventory, InventoryItem, InventoryParticipant
from app.models.roll_gesture import RollGesture
from app.scheme.session.ws_messages import hide_private_fields
from app.services.damage_roll_visibility import hide_unrolled_damage
from app.services.roll_persist import seed_image_url
from app.services.visibility_service import character_ids_for_user, load_visible_keys

_LISTS = {
    "player_character": "characters",
    "npc": "npcs",
    "game_item": "items",
    "location": "locations",
    "obstacle": "obstacles",
    "note": "notes",
    "story_beat": "story_beats",
    "scene": "scenes",
    "action": "actions",
    "log": "logs",
    "audio_queue": "audio_queue",
}

_STRIP_TYPES = {
    "player_character": "player_character",
    "npc": "npc",
    "game_item": "game_item",
    "location": "location",
}


def _dump(obj: Any) -> dict | None:
    if obj is None:
        return None
    if hasattr(obj, "model_dump"):
        return obj.model_dump(mode="json")
    if isinstance(obj, dict):
        return dict(obj)
    return None


def _find(inner: Any, field: str, object_id: UUID) -> Any:
    for obj in getattr(inner, field, None) or []:
        oid = obj.get("id") if isinstance(obj, dict) else getattr(obj, "id", None)
        if oid is not None and str(oid) == str(object_id):
            return obj
    return None


def _in_session_order(inner: Any, pairs: list[tuple[str, UUID]]) -> list[tuple[str, UUID]]:
    """Объекты в том порядке, в каком они лежат в сессии.

    Зона видимости — множество без порядка: без этого вкладки сцен у мастера
    переставлялись после каждой перезагрузки страницы.
    """
    place: dict[tuple[str, str], int] = {}
    for object_type in {object_type for object_type, _ in pairs}:
        for index, obj in enumerate(getattr(inner, _LISTS.get(object_type, ""), None) or []):
            oid = obj.get("id") if isinstance(obj, dict) else getattr(obj, "id", None)
            place[(object_type, str(oid))] = index
    last = len(place)
    return sorted(pairs, key=lambda pair: (place.get((pair[0], str(pair[1])), last), str(pair[1])))


def _player_side(side: dict) -> dict:
    """Открытая сторона сцены. Препятствие лежит в ней целиком, а улики внутри знает только мастер."""
    obstacles = [
        {**obstacle, "data": {}}
        for obstacle in side.get("obstacles") or [] if "hidden" not in (obstacle.get("tags") or [])
    ]
    return {**side, "obstacles": obstacles}


def _player_scene(body: dict) -> dict:
    empty = {"npc_ids": [], "item_ids": [], "obstacle_ids": [], "obstacles": []}
    out = dict(body)
    out["private"] = empty
    out["public"] = _player_side(out.get("public") or {})
    public_ids = set()
    for side in [out.get("public") or {}, *(bucket.get("public") or {} for bucket in out.get("containers") or [])]:
        public_ids.update(str(item) for item in (side.get("npc_ids") or []))
        public_ids.update(str(item) for item in (side.get("item_ids") or []))
        public_ids.update(str(item) for item in (side.get("obstacle_ids") or []))
    containers = []
    for bucket in out.get("containers") or []:
        hidden = dict(bucket)
        hidden["private"] = empty
        hidden["public"] = _player_side(bucket.get("public") or {})
        containers.append(hidden)
    out["containers"] = containers
    canvases = []
    for canvas in out.get("canvases") or []:
        shown = dict(canvas)
        shown["tokens"] = [
            token for token in (canvas.get("tokens") or [])
            if token.get("entity_type") == "character" or str(token.get("entity_id")) in public_ids
        ]
        canvases.append(shown)
    out["canvases"] = canvases
    return out


async def _refresh_scene_actions(manager, inner, scene_ids: set[UUID]) -> None:
    """Подмешивает новые действия в отдаваемые сцены, не дожидаясь правки сцены.

    Только в памяти этого ответа. Запись сцен из GET меняла тело, триггер
    поднимал версию, журнал снова присылал сцену, клиент снова её читал —
    десятки GET /objects в минуту на одну изменённую сцену. А в правилах без
    issue_changes сцена считалась устаревшей вечно и пересохранялась на каждое чтение.
    """
    for scene in inner.scenes or []:
        if str(getattr(scene, "id", "")) not in scene_ids:
            continue
        listed = (getattr(scene, "available_actions_by_role", None) or {}).get("gm") or []
        keys = {str(item.get("key") or "") for item in listed if isinstance(item, dict)}
        if "issue_changes" not in keys:
            await manager._recompute_available_actions_for_scene(inner, scene)


async def _inventory_body(object_id: UUID, *, is_master: bool = True) -> dict | None:
    """Контейнер: data, владелец, доступ и стопки с телами предметов."""
    from app import scheme
    from app.services.inventory_service import container_body

    async with AsyncSessionLocal() as db:
        row = await db.get(Inventory, object_id)
        if row is None:
            return None
        participants = (
            await db.execute(
                select(InventoryParticipant).where(InventoryParticipant.inventory_id == object_id)
            )
        ).scalars().all()
        body = container_body(row, with_items=False)
        items = []
        for link in row.links or []:
            if link.item is None:
                continue
            item = scheme.GameItemOut.model_validate(link.item).model_dump(mode="json")
            if not is_master:
                item["description_for_master"] = ""
            item.update({
                "item_id": str(link.item_id),
                "qty": int(link.qty or 1),
                "equipped": bool(link.equipped),
                "stack_key": str(link.stack_key) if link.stack_key else None,
            })
            items.append(item)
    body["items"] = items
    body["participants"] = [
        {"participant_type": p.participant_type, "participant_id": str(p.participant_id)}
        for p in participants
    ]
    return body


async def _wallet_body(object_id: UUID, scenario_id) -> dict | None:
    from app import models
    from app.services import wallet_service

    async with AsyncSessionLocal() as db:
        wallet = await db.get(models.Wallet, object_id)
        if wallet is None:
            return None
        currencies = await wallet_service.currencies_for_scenario(db, scenario_id)
        return await wallet_service.wallet_body(db, wallet, currencies=currencies)


async def _gesture_body(object_id: UUID) -> dict | None:
    async with AsyncSessionLocal() as db:
        row = await db.get(RollGesture, object_id)
    if row is None:
        return None
    return {
        "id": str(row.id),
        "seed_hash": row.seed_hash,
        "gesture_url": seed_image_url(row.image_ref),
        "reason": row.reason,
        "version": row.version,
    }


async def project_objects(session_id: UUID, user, pairs: list[tuple[str, UUID]]) -> list[dict]:
    from app.managers import session_manager

    manager = await session_manager.ensure_manager(str(session_id))
    is_master = await manager.is_master(user)
    zone = await load_visible_keys(session_id, user.id)
    inner = await manager.get_inner()
    scene_ids = {str(object_id) for object_type, object_id in pairs if object_type == "scene"}
    if scene_ids:
        await _refresh_scene_actions(manager, inner, scene_ids)
    access_map = None
    own_ids: set[UUID] = set()
    if not is_master:
        _, records = await manager.get_player_seen_sets(user.id)
        access_map = manager._seen_access_map(records)
        own_ids = character_ids_for_user(inner, user.id)

    out: list[dict] = []
    for object_type, object_id in _in_session_order(inner, pairs):
        if object_type == "gesture":
            if not is_master and not await manager.is_player(user):
                continue
        elif (object_type, object_id) not in zone:
            continue
        body = await _project_one(
            manager,
            inner,
            object_type,
            object_id,
            is_master=is_master,
            access_map=access_map,
            own_ids=own_ids,
        )
        if body is None:
            continue
        if object_type == "action" and not is_master:
            hide_unrolled_damage(body, user.id)
        out.append({"object_type": object_type, "object_id": str(object_id), "body": body})
    return out


async def _project_one(
    manager,
    inner,
    object_type: str,
    object_id: UUID,
    *,
    is_master: bool,
    access_map,
    own_ids: set[UUID],
) -> dict | None:
    if object_type == "inventory":
        return await _inventory_body(object_id, is_master=is_master)
    if object_type == "wallet":
        return await _wallet_body(object_id, getattr(inner, "scenario_id", None))
    if object_type == "gesture":
        return await _gesture_body(object_id)

    field = _LISTS.get(object_type)
    if field is None:
        return None
    found = _find(inner, field, object_id)
    if found is None:
        return None

    if not is_master and object_type in _STRIP_TYPES and access_map is not None:
        if object_type == "player_character" and object_id in own_ids:
            # Свой персонаж открыт целиком, кроме тегов: это пометки мастера.
            body = {**_dump(found), "tags": []}
        elif object_type == "location":
            body = _dump(manager._strip_tags_for_player(found))
        else:
            body = _dump(manager._strip_entity_data_for_player(found, _STRIP_TYPES[object_type], access_map))
    else:
        body = _dump(found)

    if body is None:
        return None
    if not is_master:
        body = hide_private_fields(body)
        if object_type == "scene":
            body = _player_scene(body)
            locations = getattr(inner, "locations", None) or []
            canvases = []
            for canvas in body.get("canvases") or []:
                item = dict(canvas)
                item["location"] = manager.canvas_map_location(
                    canvas.get("location_id"), locations, hide_master=True,
                )
                canvases.append(item)
            body["canvases"] = canvases
        if object_type == "action":
            body.pop("scene", None)
    return body
