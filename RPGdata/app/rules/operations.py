"""Операции, которыми правила меняют игру: данные, теги, предметы, деньги, летопись.

Правила только перечисляют их, пишет ядро. Все операции хода идут одной транзакцией: либо
применяются все, либо ни одной. Версию и журнал объектов ведут триггеры базы.

Тот же список со стороны автора правил — `go/internal/rules/operations.go`.
"""

from __future__ import annotations

import copy
from collections.abc import Callable
from typing import Any
from uuid import UUID, uuid4

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.models.inventory import Inventory, InventoryItem
from app.models.session_object import SessionSceneRow
from app.services import inventory_service, wallet_service
from app.services.character_membership import in_scenario
from app.services.chronicle import add_line

Change = Callable[[dict[str, Any]], None]


class OperationError(ValueError):
    """Операцию нельзя выполнить: объекта нет в этой игре, не хватает денег, неверный путь."""


class Operations:
    def __init__(
        self,
        db: AsyncSession,
        *,
        session_id: UUID,
        scenario_id: UUID,
        user_id: UUID | None = None,
        stamp: dict[str, Any] | None = None,
    ) -> None:
        self.db = db
        self.session_id = session_id
        self.scenario_id = scenario_id
        self.user_id = user_id
        self.stamp = stamp or {}
        # Предметы, которым больше не место в сценах: их отдали или потратили.
        self.gone_from_scenes: list[UUID] = []

    async def apply(self, operations: list[dict[str, Any]]) -> None:
        """Выполняет операции по порядку. Транзакцию закрывает тот, кто её открыл."""
        for op in operations:
            run = _HANDLERS.get(str(op.get("op")))
            if run is None:
                raise OperationError(f"Неизвестная операция {op.get('op')}")
            try:
                await run(self, op)
            except (wallet_service.WalletError, inventory_service.ContainerError) as exc:
                raise OperationError(str(exc)) from exc
            except (KeyError, TypeError) as exc:
                raise OperationError(f"Операция {op['op']} описана неверно: {exc!r}") from exc
            await self.db.flush()

    # ── данные и теги ───────────────────────────────────────────────────────

    async def data_set(self, op: dict) -> None:
        path, value = _path(op), op["value"]

        def change(body: dict) -> None:
            _parent(body["data"], path, create=True)[path[-1]] = value

        await self._change(op, change)

    async def data_add(self, op: dict) -> None:
        path, by = _path(op), op["by"]

        def change(body: dict) -> None:
            holder = _parent(body["data"], path, create=True)
            old = holder.get(path[-1]) or 0
            if isinstance(old, bool) or not isinstance(old, (int, float)):
                raise OperationError(f"В поле {'.'.join(path)} не число")
            holder[path[-1]] = old + by

        await self._change(op, change)

    async def data_unset(self, op: dict) -> None:
        path = _path(op)

        def change(body: dict) -> None:
            holder = _parent(body["data"], path, create=False)
            if holder is not None:
                holder.pop(path[-1], None)

        await self._change(op, change)

    async def tags_add(self, op: dict) -> None:
        await self._tags(op, lambda tags, given: list(dict.fromkeys([*tags, *given])))

    async def tags_remove(self, op: dict) -> None:
        await self._tags(op, lambda tags, given: [tag for tag in tags if tag not in given])

    async def tags_set(self, op: dict) -> None:
        await self._tags(op, lambda _tags, given: list(dict.fromkeys(given)))

    async def _tags(self, op: dict, fn: Callable[[list[str], list[str]], list[str]]) -> None:
        if op["kind"] in ("scene", "container"):
            raise OperationError("У сцен и контейнеров тегов нет")
        given = [str(tag) for tag in op["tags"]]

        def change(body: dict) -> None:
            body["tags"] = fn(body["tags"], given)

        await self._change(op, change)

    async def _change(self, op: dict, change: Change) -> None:
        kind, object_id = op["kind"], _uuid(op["id"])
        if kind in ("scene", "obstacle"):
            await self._change_scenes(kind, str(object_id), change)
            return
        row = await self._row(kind, object_id)
        body = {"data": copy.deepcopy(row.data or {}), "tags": list(getattr(row, "tags", None) or [])}
        change(body)
        row.data = body["data"]
        if hasattr(row, "tags"):
            row.tags = body["tags"]

    async def _change_scenes(self, kind: str, object_id: str, change: Change) -> None:
        """Сцена и её препятствия хранятся одним документом, препятствие — сразу в нескольких его местах."""
        found = False
        query = select(SessionSceneRow).where(SessionSceneRow.session_id == self.session_id).with_for_update()
        for row in (await self.db.execute(query)).scalars():
            body = copy.deepcopy(row.body)
            targets = [body] if kind == "scene" and str(body.get("id")) == object_id else []
            if kind == "obstacle":
                targets = [
                    obstacle
                    for holder in (body, *(body.get("containers") or []))
                    for side in ("public", "private")
                    for obstacle in (holder.get(side) or {}).get("obstacles") or []
                    if str(obstacle.get("id")) == object_id
                ]
            for target in targets:
                target["data"] = target.get("data") or {}
                target["tags"] = target.get("tags") or []
                change(target)
                found = True
            if targets:
                row.body = body
        if not found:
            raise OperationError(f"Объекта {kind} {object_id} нет в этой игре")

    async def _row(self, kind: str, object_id: UUID) -> Any:
        """Объект этой игры, запертый до конца транзакции. Чужой для правил не существует."""
        model = {"character": models.PlayerCharacter, "npc": models.NPC,
                 "item": models.GameItem, "container": Inventory}.get(kind)
        if model is None:
            raise OperationError(f"Неизвестный вид объекта {kind}")
        row = await self.db.get(model, object_id, with_for_update=True)
        if row is None or not await self._is_ours(kind, row):
            raise OperationError(f"Объекта {kind} {object_id} нет в этой игре")
        return row

    async def _is_ours(self, kind: str, row: Any) -> bool:
        if kind != "character" and row.scenario_id == self.scenario_id:
            return True
        if kind == "character":
            owner = row.id
        elif kind == "container":
            owner = row.character_id
        elif kind == "item":
            # Герой приносит вещи из прошлых игр: они числятся за другим сценарием.
            owner = (await self.db.execute(
                select(Inventory.character_id).join(InventoryItem, InventoryItem.inventory_id == Inventory.id)
                .where(InventoryItem.item_id == row.id))).scalars().first()
        else:
            return False
        if owner is None:
            return False
        query = select(models.PlayerCharacter.id).where(models.PlayerCharacter.id == owner, in_scenario(self.scenario_id))
        return (await self.db.execute(query)).first() is not None

    # ── предметы ────────────────────────────────────────────────────────────

    async def item_move(self, op: dict) -> None:
        item = await self._row("item", _uuid(op["id"]))
        target = await self._container(op["to"])
        await inventory_service.move_item(self.db, item_id=item.id, to_container_id=target, qty=op.get("qty"))
        self.gone_from_scenes.append(item.id)

    async def item_remove(self, op: dict) -> None:
        item = await self._row("item", _uuid(op["id"]))
        link = await inventory_service.link_of(self.db, item.id)
        have, spent = int(link.qty or 1) if link else 1, op.get("qty")
        if spent is not None and not 0 < int(spent) <= have:
            raise OperationError(f"«{item.name}»: есть {have}, убрать {spent} нельзя")
        if spent is not None and int(spent) < have:
            link.qty = have - int(spent)
            return
        await inventory_service.release_item(self.db, item.id)
        await self.db.delete(item)
        self.gone_from_scenes.append(item.id)

    async def item_add(self, op: dict) -> None:
        given = op["item"]
        target = await self._container(op["to"])
        item = models.GameItem(
            id=uuid4(), scenario_id=self.scenario_id, name=str(given["name"]),
            description_for_players=given.get("description"), description_for_master=given.get("description"),
            data=dict(given.get("data") or {}), tags=list(given.get("tags") or []),
        )
        self.db.add(item)
        await self.db.flush()
        await inventory_service.place_item(self.db, item_id=item.id, container_id=target, qty=given.get("qty"))

    async def _container(self, to: dict) -> UUID:
        owner = await self._row(to["kind"], _uuid(to["id"]))
        if to["kind"] == "container":
            return owner.id
        if to["kind"] not in ("character", "npc"):
            raise OperationError("Предмет можно отдать персонажу, NPC или в контейнер")
        box = await inventory_service.default_container(
            self.db, scenario_id=self.scenario_id, **{f"{to['kind']}_id": owner.id})
        return box.id

    # ── деньги и летопись ───────────────────────────────────────────────────

    async def money_add(self, op: dict) -> None:
        hero = await self._row("character", _uuid(op["id"]))
        currencies = await wallet_service.currencies_for_scenario(self.db, self.scenario_id)
        wallet = await wallet_service.ensure_wallet(self.db, hero.id)
        await wallet_service.adjust(
            self.db, wallet, currency=op["currency"], amount=op["amount"], reason=op.get("reason") or "",
            user_id=self.user_id, currencies=currencies)

    async def chronicle_add(self, op: dict) -> None:
        line = op["line"]
        add_line(
            self.db, self.scenario_id, kind=line["kind"], text=line.get("text") or "",
            subject_kind=line.get("subject_kind"), subject_id=line.get("subject_id"),
            payload=line.get("payload") or {}, author_user_id=self.user_id, stamp=self.stamp, render=True)


_HANDLERS = {
    "data.set": Operations.data_set, "data.add": Operations.data_add, "data.unset": Operations.data_unset,
    "tags.add": Operations.tags_add, "tags.remove": Operations.tags_remove, "tags.set": Operations.tags_set,
    "item.move": Operations.item_move, "item.remove": Operations.item_remove, "item.add": Operations.item_add,
    "money.add": Operations.money_add, "chronicle.add": Operations.chronicle_add,
}


def _uuid(value: Any) -> UUID:
    try:
        return UUID(str(value))
    except ValueError:
        raise OperationError(f"Неверный id {value}") from None


def _path(op: dict) -> list[str]:
    path = op["path"]
    if not isinstance(path, list) or not path or not all(isinstance(key, str) and key for key in path):
        raise OperationError("Не указано поле в data")
    return path


def _parent(data: dict, path: list[str], *, create: bool) -> dict | None:
    """Словарь, в котором лежит последнее поле пути."""
    node = data
    for depth, key in enumerate(path[:-1], 1):
        if node.get(key) is None:
            if not create:
                return None
            node[key] = {}
        node = node[key]
        if not isinstance(node, dict):
            raise OperationError(f"Поле {'.'.join(path[:depth])} — не объект")
    return node
