"""Контейнеры предметов.

Персонаж и НПС владеют контейнерами, контейнер — предметами. Предмет лежит ровно
в одном контейнере (строка `inventory_item` — стопка с количеством) либо свободен.
Общий контейнер сценария владельца не имеет; к нему мастер может открыть доступ
всем игрокам. Одинаковые предметы одного шаблона (`copied_from`) складываются
в одну строку: количество растёт, лишняя строка предмета удаляется.
"""

from __future__ import annotations

import uuid
from typing import Any, Iterable, Optional
from uuid import UUID

from sqlalchemy import delete, select
from sqlalchemy.ext.asyncio import AsyncSession
from sqlalchemy.orm import selectinload

from app import models
from app.models.inventory import Inventory, InventoryItem, InventoryParticipant

DEFAULT_CONTAINER_NAME = "Снаряжение"


class ContainerError(ValueError):
    """Перенос или правка контейнера невозможны (нет предмета, мало в стопке, нет прав)."""


def containers_load(owner_model) -> Any:
    """Опция загрузки: контейнеры владельца → стопки → предметы (для async без ленивой подгрузки)."""
    return (
        selectinload(owner_model.containers)
        .selectinload(Inventory.links)
        .selectinload(InventoryItem.item)
    )


# ── чтение ─────────────────────────────────────────────────────────────────────

async def owner_containers(
    db: AsyncSession,
    *,
    character_id: UUID | None = None,
    npc_id: UUID | None = None,
) -> list[Inventory]:
    q = select(Inventory).options(selectinload(Inventory.links))
    if character_id is not None:
        q = q.where(Inventory.character_id == character_id)
    elif npc_id is not None:
        q = q.where(Inventory.npc_id == npc_id)
    else:
        return []
    rows = (await db.execute(q)).scalars().all()
    return sorted(rows, key=lambda c: (not c.is_default, c.sort_order, c.name or ""))


async def link_of(db: AsyncSession, item_id: UUID) -> InventoryItem | None:
    return (
        await db.execute(select(InventoryItem).where(InventoryItem.item_id == item_id))
    ).scalars().first()


# ── контейнеры ─────────────────────────────────────────────────────────────────

async def default_container(
    db: AsyncSession,
    *,
    scenario_id: UUID | None,
    character_id: UUID | None = None,
    npc_id: UUID | None = None,
) -> Inventory:
    """Основной контейнер владельца; создаётся при первом обращении."""
    if (character_id is None) == (npc_id is None):
        raise ContainerError("Нужен ровно один владелец: персонаж или НПС")
    q = select(Inventory).where(Inventory.is_default.is_(True))
    q = q.where(Inventory.character_id == character_id) if character_id else q.where(Inventory.npc_id == npc_id)
    found = (await db.execute(q)).scalars().first()
    if found is not None:
        return found
    container = Inventory(
        id=uuid.uuid4(),
        scenario_id=scenario_id,
        name=DEFAULT_CONTAINER_NAME,
        character_id=character_id,
        npc_id=npc_id,
        data={},
        is_default=True,
    )
    db.add(container)
    await db.flush()
    return container


async def create_container(
    db: AsyncSession,
    *,
    scenario_id: UUID,
    name: str,
    character_id: UUID | None = None,
    npc_id: UUID | None = None,
    open_to_players: bool = False,
    data: dict | None = None,
) -> Inventory:
    if character_id is not None and npc_id is not None:
        raise ContainerError("Контейнер принадлежит одному владельцу")
    if character_id is not None or npc_id is not None:
        # Основной заводится всегда первым: новые предметы владельца падают в него.
        await default_container(db, scenario_id=scenario_id, character_id=character_id, npc_id=npc_id)
    container = Inventory(
        id=uuid.uuid4(),
        scenario_id=scenario_id,
        name=(name or "").strip() or "Контейнер",
        character_id=character_id,
        npc_id=npc_id,
        data=dict(data or {}),
        open_to_players=bool(open_to_players) if character_id is None and npc_id is None else False,
        is_default=False,
    )
    db.add(container)
    await db.flush()
    return container


async def delete_container(db: AsyncSession, container_id: UUID) -> None:
    """Удаляет контейнер. Его предметы уходят в основной контейнер владельца или становятся свободными."""
    container = await db.get(Inventory, container_id)
    if container is None:
        return
    if container.is_default:
        raise ContainerError("Основной контейнер удалить нельзя")
    links = (
        await db.execute(select(InventoryItem).where(InventoryItem.inventory_id == container_id))
    ).scalars().all()
    target = None
    if container.character_id or container.npc_id:
        target = await default_container(
            db,
            scenario_id=container.scenario_id,
            character_id=container.character_id,
            npc_id=container.npc_id,
        )
    for link in links:
        if target is None:
            await db.delete(link)
        else:
            await db.flush()
            await place_item(db, item_id=link.item_id, container_id=target.id, qty=link.qty, equipped=link.equipped)
    await db.flush()
    await db.delete(container)


# ── предметы ───────────────────────────────────────────────────────────────────

def _same_stack(a: models.GameItem, b: models.GameItem) -> bool:
    return (
        a.copied_from is not None
        and a.copied_from == b.copied_from
        and (a.name or "") == (b.name or "")
        and (a.data or {}) == (b.data or {})
        and list(a.tags or []) == list(b.tags or [])
    )


async def release_item(db: AsyncSession, item_id: UUID) -> None:
    """Предмет больше нигде не лежит и ничьим не числится (свободный предмет сценария)."""
    await db.execute(delete(InventoryItem).where(InventoryItem.item_id == item_id))
    await db.execute(delete(models.ItemOwnership).where(models.ItemOwnership.item_id == item_id))
    await db.flush()


async def place_item(
    db: AsyncSession,
    *,
    item_id: UUID,
    container_id: UUID,
    qty: int | None = None,
    equipped: bool | None = None,
    merge: bool = True,
) -> UUID:
    """Кладёт предмет (всю его стопку) в контейнер. Возвращает id предмета, где он теперь лежит.

    Если в контейнере уже есть стопка того же шаблона с теми же данными, количество
    прибавляется к ней, а строка переносимого предмета удаляется.
    """
    item = await db.get(models.GameItem, item_id)
    if item is None:
        raise ContainerError("Предмет не найден")
    container = await db.get(Inventory, container_id)
    if container is None:
        raise ContainerError("Контейнер не найден")

    current = await link_of(db, item_id)
    amount = int(qty if qty is not None else (current.qty if current else 1) or 1)
    worn = bool(equipped if equipped is not None else (current.equipped if current else False))

    await db.execute(delete(models.ItemOwnership).where(models.ItemOwnership.item_id == item_id))
    if current is not None:
        await db.delete(current)
    await db.flush()

    if merge and item.copied_from is not None:
        rows = (
            await db.execute(
                select(InventoryItem, models.GameItem)
                .join(models.GameItem, models.GameItem.id == InventoryItem.item_id)
                .where(InventoryItem.inventory_id == container_id)
                .where(InventoryItem.stack_key == item.copied_from)
                .where(InventoryItem.item_id != item_id)
            )
        ).all()
        for link, other in rows:
            if _same_stack(other, item):
                link.qty = int(link.qty or 1) + amount
                await db.delete(item)
                await db.flush()
                return other.id

    db.add(
        InventoryItem(
            inventory_id=container_id,
            item_id=item_id,
            qty=max(1, amount),
            equipped=worn,
            stack_key=item.copied_from,
        )
    )
    await db.flush()
    return item_id


def _clone_item(item: models.GameItem) -> models.GameItem:
    from app.services.session_tags import skip_session_tags

    half = models.GameItem(
        id=uuid.uuid4(),
        name=item.name,
        description_for_master=item.description_for_master,
        description_for_players=item.description_for_players,
        icon_url=item.icon_url,
        img_url=item.img_url,
        data=dict(item.data or {}),
        tags=list(item.tags or []),
        quest_html_mark=item.quest_html_mark,
        scenario_id=item.scenario_id,
        copied_from=item.copied_from,
        source_entity_id=item.source_entity_id,
    )
    # Та же вещь, только отделённая от стопки: с другими тегами она бы не слилась обратно.
    skip_session_tags(half)
    return half


async def move_item(
    db: AsyncSession,
    *,
    item_id: UUID,
    to_container_id: UUID,
    qty: int | None = None,
) -> UUID:
    """Переносит предмет или часть стопки. При частичном переносе стопка делится на две строки."""
    current = await link_of(db, item_id)
    if current is None:
        return await place_item(db, item_id=item_id, container_id=to_container_id, qty=qty)
    have = int(current.qty or 1)
    take = have if qty is None else int(qty)
    if take < 1 or take > have:
        raise ContainerError(f"В стопке {have}, перенести {take} нельзя")
    if current.inventory_id == to_container_id:
        return item_id
    if take == have:
        return await place_item(db, item_id=item_id, container_id=to_container_id, qty=have)

    item = await db.get(models.GameItem, item_id)
    part = _clone_item(item)
    db.add(part)
    current.qty = have - take
    await db.flush()
    return await place_item(db, item_id=part.id, container_id=to_container_id, qty=take, equipped=False)


async def put_in_default(
    db: AsyncSession,
    *,
    item_id: UUID,
    scenario_id: UUID | None,
    character_id: UUID | None = None,
    npc_id: UUID | None = None,
    qty: int | None = None,
    equipped: bool | None = None,
) -> UUID:
    container = await default_container(db, scenario_id=scenario_id, character_id=character_id, npc_id=npc_id)
    return await place_item(db, item_id=item_id, container_id=container.id, qty=qty, equipped=equipped)


def container_owner(container: Inventory) -> tuple[str | None, UUID | None]:
    if container.character_id is not None:
        return "character", container.character_id
    if container.npc_id is not None:
        return "npc", container.npc_id
    return None, None


def container_body(container: Inventory, *, with_items: bool = True) -> dict[str, Any]:
    """Контейнер для клиента и для плагинов: data, владелец, доступ и стопки."""
    owner_type, owner_id = container_owner(container)
    body: dict[str, Any] = {
        "id": str(container.id),
        "scenario_id": str(container.scenario_id) if container.scenario_id else None,
        "name": container.name or "",
        "data": dict(container.data or {}),
        "owner_type": owner_type,
        "owner_id": str(owner_id) if owner_id else None,
        "open_to_players": bool(container.open_to_players),
        "is_default": bool(container.is_default),
        "sort_order": int(container.sort_order or 0),
        "version": container.version,
    }
    if with_items:
        body["items"] = [
            {
                "item_id": str(link.item_id),
                "qty": int(link.qty or 1),
                "equipped": bool(link.equipped),
                "stack_key": str(link.stack_key) if link.stack_key else None,
            }
            for link in container.links or []
        ]
    return body


async def add_participant(
    db: AsyncSession,
    inventory_id: UUID,
    participant_type: str,
    participant_id: UUID,
) -> None:
    """Отдельный доступ к контейнеру конкретному участнику (помимо «всем игрокам»)."""
    existing = (
        await db.execute(
            select(InventoryParticipant).where(
                InventoryParticipant.inventory_id == inventory_id,
                InventoryParticipant.participant_type == participant_type,
                InventoryParticipant.participant_id == participant_id,
            )
        )
    ).scalars().first()
    if existing is not None:
        return
    db.add(
        InventoryParticipant(
            inventory_id=inventory_id,
            participant_type=participant_type,
            participant_id=participant_id,
        )
    )
