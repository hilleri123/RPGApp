"""Application workflow entities stored in regular scenario tables."""

from __future__ import annotations

import copy
import uuid
from typing import Any
from uuid import UUID

from sqlalchemy import or_, select
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy.orm import selectinload

from app import models
from app.logger import logger
from app.services.character_membership import (
    ORIGIN_APPLICATION,
    has_any_link,
    link_character,
    unlink_character,
)

APPLICATION_CHARACTER_TAG = "application_character"
BOUND_ITEM_TAG = "application_bound"


def _character_items(pc) -> list:
    """Предметы персонажа: из его контейнеров и из прежнего владения (если оно загружено)."""
    out = []
    for container in getattr(pc, "containers", None) or []:
        out.extend(link.item for link in (getattr(container, "links", None) or []))
    out.extend(link.item for link in (getattr(pc, "owned_item_links", None) or []))
    return out


def _ensure_tag(tags: list | None, tag: str) -> list:
    result = [str(t) for t in (tags or [])]
    if tag not in result:
        result.append(tag)
    return result


async def create_player_character_for_application(
    db: AsyncSession,
    app: models.CharacterApplication,
) -> models.PlayerCharacter:
    pc = models.PlayerCharacter(
        id=uuid.uuid4(),
        name=app.name,
        short_desc=app.short_desc,
        story=app.story,
        tags=_ensure_tag(app.tags, APPLICATION_CHARACTER_TAG),
        data=copy.deepcopy(app.data) if app.data else {},
        icon_url=app.icon_url,
        icon_path=app.icon_path,
        img_url=app.img_url,
        img_path=app.img_path,
    )
    db.add(pc)
    await db.flush()
    app.player_character_id = pc.id
    return pc


def next_photo_url(*, current: str | None, uploaded: str | None, url: str | None, clear: bool) -> str | None:
    """Новый адрес картинки. Загрузка файла важнее ссылки, пустой патч поле не трогает."""
    if uploaded is not None:
        return uploaded
    if clear:
        return None
    if url:
        return url
    return current


def _photo_ids(item: dict) -> set[str]:
    return {
        str(item.get(key))
        for key in ("id", "source_entity_id", "copied_from", "application_id")
        if item.get(key)
    }


def apply_character_photo_urls(
    items: list | None,
    character_ids: set[str],
    *,
    icon_url: str | None,
    img_url: str | None,
) -> bool:
    """Подменяет иконку и портрет в снимке лобби. True, если хоть одна запись изменилась."""
    changed = False
    for item in items or []:
        if not isinstance(item, dict) or not (_photo_ids(item) & character_ids):
            continue
        item["icon_url"] = icon_url
        item["img_url"] = img_url
        changed = True
    return changed


async def refresh_lobby_character_photos(
    character_ids: set[str],
    *,
    icon_url: str | None,
    img_url: str | None,
) -> None:
    """Открытое лобби держит персонажей в Redis. Без этой подмены фото видно только после перезахода."""
    if not character_ids:
        return
    from redis.commands.json.path import Path

    from app.infrastructure.redis_service import redis_client
    from app.managers import lobby_manager
    from app.managers.connection_manager import lobby_sockets
    from app.routes.websocket.lobby import broadcast_lobby

    async for key in redis_client.scan_iter("lobby:*"):
        data = await redis_client.json().get(key)
        if not isinstance(data, dict):
            continue
        changed = False
        for field in ("characters", "imported_characters"):
            items = data.get(field) or []
            if apply_character_photo_urls(items, character_ids, icon_url=icon_url, img_url=img_url):
                await redis_client.json().set(key, Path(f".{field}"), items)
                changed = True
        players = data.get("players") or []
        players_changed = False
        for player in players:
            if not isinstance(player, dict):
                continue
            nested = player.get("character")
            if isinstance(nested, dict) and apply_character_photo_urls(
                [nested], character_ids, icon_url=icon_url, img_url=img_url
            ):
                players_changed = True
        if players_changed:
            await redis_client.json().set(key, Path(".players"), players)
            changed = True
        if not changed:
            continue
        lobby_id = key.split(":", 1)[1] if ":" in key else key
        await broadcast_lobby(lobby_manager[lobby_id], lobby_sockets(lobby_id))


async def propagate_character_photos(
    db: AsyncSession,
    *,
    icon_url: str | None,
    img_url: str | None,
    source_character_id: UUID | None,
    application: models.CharacterApplication | None = None,
) -> None:
    """Пишет иконку и портрет в заявку, исходного персонажа и копии в сессиях."""
    if application is not None:
        application.icon_url = icon_url
        application.img_url = img_url
        if source_character_id is None:
            source_character_id = application.player_character_id

    if source_character_id is None:
        await db.commit()
        return

    rows = list(
        (
            await db.execute(
                select(models.PlayerCharacter).where(
                    or_(
                        models.PlayerCharacter.id == source_character_id,
                        models.PlayerCharacter.source_entity_id == source_character_id,
                        models.PlayerCharacter.copied_from == source_character_id,
                    )
                )
            )
        ).scalars().all()
    )
    row_ids = []
    scenario_ids: set[UUID] = set()
    for row in rows:
        row.icon_url = icon_url
        row.img_url = img_url
        row_ids.append(row.id)

    if row_ids:
        scenario_ids.update(
            (
                await db.execute(
                    select(models.CharacterScenario.scenario_id).where(
                        models.CharacterScenario.character_id.in_(row_ids)
                    )
                )
            ).scalars().all()
        )
        players = list(
            (
                await db.execute(
                    select(models.Player).where(models.Player.character_id.in_(row_ids))
                )
            ).scalars().all()
        )
        for player in players:
            snapshot = dict(player.character_snapshot or {})
            snapshot["icon_url"] = icon_url
            snapshot["img_url"] = img_url
            player.character_snapshot = snapshot

    await db.commit()

    photo_ids = {str(row_id) for row_id in row_ids}
    for row in rows:
        if row.source_entity_id:
            photo_ids.add(str(row.source_entity_id))
        if row.copied_from:
            photo_ids.add(str(row.copied_from))
    if source_character_id is not None:
        photo_ids.add(str(source_character_id))
    if application is not None:
        photo_ids.add(str(application.id))
        if application.player_character_id:
            photo_ids.add(str(application.player_character_id))
    try:
        await refresh_lobby_character_photos(photo_ids, icon_url=icon_url, img_url=img_url)
    except Exception:
        logger.exception("Не удалось обновить фото персонажа в открытых лобби")

    if not scenario_ids:
        return
    from app.routes._helpers import notify_active_sessions_for_scenario

    for scenario_id in scenario_ids:
        scenario = await db.get(models.Scenario, scenario_id)
        if scenario is None:
            continue
        await notify_active_sessions_for_scenario(db, scenario, ["characters"])


async def sync_application_character_from_application(
    db: AsyncSession,
    app: models.CharacterApplication,
) -> models.PlayerCharacter:
    if app.player_character_id:
        pc = await db.get(models.PlayerCharacter, app.player_character_id)
        if pc is None:
            app.player_character_id = None
        elif await has_any_link(db, pc.id):
            # Персонаж уже в каком-то сценарии. Заявка не должна откатывать его назад.
            return pc
        else:
            pc.name = app.name
            pc.short_desc = app.short_desc
            pc.story = app.story
            pc.tags = _ensure_tag(app.tags, APPLICATION_CHARACTER_TAG)
            pc.data = copy.deepcopy(app.data) if app.data else {}
            pc.icon_url = app.icon_url
            pc.icon_path = app.icon_path
            pc.img_url = app.img_url
            pc.img_path = app.img_path
            await db.flush()
            return pc

    return await create_player_character_for_application(db, app)


async def load_application_with_character(
    db: AsyncSession,
    application_id: UUID,
) -> models.CharacterApplication | None:
    stmt = (
        select(models.CharacterApplication)
        .where(models.CharacterApplication.id == application_id)
        .options(
            selectinload(models.CharacterApplication.player_character)
            .selectinload(models.PlayerCharacter.owned_item_links)
            .selectinload(models.ItemOwnership.item),
        )
    )
    return (await db.execute(stmt)).scalars().first()


async def grant_item_to_application_character(
    db: AsyncSession,
    app: models.CharacterApplication,
    *,
    item_id: UUID,
    master_id: UUID | None = None,
    master_comment: str | None = None,
) -> models.InventoryItem:
    pc = await sync_application_character_from_application(db, app)
    item = await db.get(models.GameItem, item_id)
    if item is None:
        raise ValueError("item not found")

    from app.services import inventory_service

    # Уже у этого персонажа (повторная выдача при одобрении) — ничего не делаем.
    current = await inventory_service.link_of(db, item.id)
    if current is not None:
        container = await db.get(models.Inventory, current.inventory_id)
        if container is not None and container.character_id == pc.id:
            return current

    # Персонаж получает свою копию. Шаблон из набора, предмет сценария или
    # чужой предмет остаются на месте: иначе выдача унесла бы сам образец.
    pool_item = models.GameItem(
        id=uuid.uuid4(),
        name=item.name,
        description_for_master=item.description_for_master,
        description_for_players=item.description_for_players,
        tags=_ensure_tag(item.tags, BOUND_ITEM_TAG),
        data=copy.deepcopy(item.data) if item.data else {},
        icon_url=item.icon_url,
        img_url=item.img_url,
        quest_html_mark=item.quest_html_mark,
        scenario_id=None,
        copied_from=item.id,
    )
    db.add(pool_item)
    await db.flush()

    # Предмет кладётся в основной контейнер персонажа (у персонажа заявки сценария нет).
    placed_id = await inventory_service.put_in_default(
        db,
        item_id=pool_item.id,
        scenario_id=None,
        character_id=pc.id,
        qty=1,
        equipped=False,
    )
    await db.flush()
    return await inventory_service.link_of(db, placed_id)


def character_dict_from_application(app: models.CharacterApplication) -> dict[str, Any]:
    base_application_id = str(app.id)
    if pc := app.player_character:
        return {
            "id": str(pc.id),
            "application_id": base_application_id,
            "name": pc.name,
            "short_desc": pc.short_desc,
            "story": pc.story,
            "icon_url": str(pc.icon_url) if pc.icon_url else None,
            "img_url": str(pc.img_url) if pc.img_url else None,
            "tags": pc.tags or [],
            "data": pc.data or {},
            "owned_items": [
                {
                    "id": str(link.item_id),
                    "name": getattr(link.item, "name", None),
                    "qty": link.qty,
                    "equipped": link.equipped,
                }
                for container in (pc.containers or [])
                for link in (container.links or [])
                if link.item is not None
            ],
            "location_id": str(pc.location_id) if pc.location_id else None,
        }

    return {
        "id": str(app.player_character_id or app.id),
        "application_id": base_application_id,
        "name": app.name,
        "short_desc": app.short_desc,
        "story": app.story,
        "icon_url": str(app.icon_url) if app.icon_url else None,
        "img_url": str(app.img_url) if app.img_url else None,
        "tags": app.tags or [],
        "data": app.data or {},
        "owned_items": [],
        "location_id": None,
    }


def index_applications_by_id(
    apps: list[models.CharacterApplication],
) -> dict[UUID, models.CharacterApplication]:
    """Index by both application id and pool character id."""
    out: dict[UUID, models.CharacterApplication] = {}
    for app in apps:
        out[app.id] = app
        if app.player_character_id:
            out[app.player_character_id] = app
    return out


async def ensure_applications_attached_to_scenario(
    db: AsyncSession,
    *,
    scenario_id: UUID,
    apps_by_id: dict[UUID, models.CharacterApplication],
) -> dict[UUID, models.PlayerCharacter]:
    """Deduplicate apps_by_id values and attach pool characters to scenario."""
    if not apps_by_id:
        return {}
    unique_apps = {app.id: app for app in apps_by_id.values()}
    return await attach_application_characters_to_scenario(
        db,
        scenario_id=scenario_id,
        applications=list(unique_apps.values()),
    )


async def attach_application_characters_to_scenario(
    db: AsyncSession,
    *,
    scenario_id: UUID,
    applications: list[models.CharacterApplication],
) -> dict[UUID, models.PlayerCharacter]:
    attached: dict[UUID, models.PlayerCharacter] = {}
    for app in applications:
        if not app.player_character_id:
            await sync_application_character_from_application(db, app)
        if not app.player_character_id:
            continue

        pc = app.player_character
        if pc is None:
            pc = await db.get(
                models.PlayerCharacter,
                app.player_character_id,
                options=[selectinload(models.PlayerCharacter.owned_item_links).selectinload(models.ItemOwnership.item)],
            )
        if pc is None:
            continue

        await link_character(db, pc.id, scenario_id, ORIGIN_APPLICATION)
        if getattr(app, "user_id", None):
            pc.bound_user_id = app.user_id
        attached[pc.id] = pc

        for item in _character_items(pc):
            if item is None:
                continue
            item.scenario_id = scenario_id
            item.tags = _ensure_tag(item.tags, BOUND_ITEM_TAG)

    await db.flush()
    return attached


async def detach_application_pool_from_scenario(
    db: AsyncSession,
    scenario_id: UUID,
) -> None:
    stmt = (
        select(models.PlayerCharacter)
        .join(
            models.CharacterApplication,
            models.CharacterApplication.player_character_id == models.PlayerCharacter.id,
        )
        .join(
            models.CharacterScenario,
            models.CharacterScenario.character_id == models.PlayerCharacter.id,
        )
        .where(
            models.CharacterScenario.scenario_id == scenario_id,
            models.CharacterScenario.origin == ORIGIN_APPLICATION,
        )
        .options(
            selectinload(models.PlayerCharacter.owned_item_links).selectinload(models.ItemOwnership.item),
        )
    )
    characters = list((await db.execute(stmt)).scalars().all())

    for pc in characters:
        await unlink_character(db, pc.id, scenario_id, origin=ORIGIN_APPLICATION)
        if pc.location_id is not None:
            loc = await db.get(models.Location, pc.location_id)
            if loc is not None and loc.scenario_id == scenario_id:
                pc.location_id = None
        for item in _character_items(pc):
            if item is None:
                continue
            if item.scenario_id == scenario_id:
                item.scenario_id = None

    await db.flush()
