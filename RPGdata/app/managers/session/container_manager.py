"""Контейнеры предметов в сессии: создание, доступ, перекладывание между контейнерами."""

from __future__ import annotations

from typing import Any, Optional, Tuple
from uuid import UUID

from app import models
from app.logger import logger
from app.services import inventory_service
from app.services.inventory_service import ContainerError
from app.services.scenario_entities.common import with_db

from .item_manager import SessionItemManager


class SessionContainerManager(SessionItemManager):
    def _is_master_user(self, inner, user: models.User) -> bool:
        return bool(inner.master and str(inner.master.id) == str(user.id))

    def _player_character_ids(self, inner, user: models.User) -> set[str]:
        return {
            str(p.character_id)
            for p in (inner.players or [])
            if getattr(p, "user", None) and str(p.user.id) == str(user.id) and p.character_id
        }

    def _session_scenario_ids(self, inner) -> set[str]:
        out = {str(inner.scenario_id)} if getattr(inner, "scenario_id", None) else set()
        launched = getattr(inner, "launched_scenario_id", None)
        if launched:
            out.add(str(launched))
        return out

    def _player_can_use(self, inner, user: models.User, container: models.Inventory) -> bool:
        """Игроку доступны контейнеры его персонажа и общие открытые контейнеры этой сессии."""
        if container.character_id is not None:
            return str(container.character_id) in self._player_character_ids(inner, user)
        if container.npc_id is not None:
            return False
        return bool(container.open_to_players) and str(container.scenario_id) in self._session_scenario_ids(inner)

    async def _after_container_change(self) -> None:
        await self.invalidate_entity_cache()
        self._mark_visibility_dirty()

    # ── мастер ────────────────────────────────────────────────────────────────

    async def create_container(
        self,
        user: models.User,
        *,
        name: str,
        character_id: Optional[UUID] = None,
        npc_id: Optional[UUID] = None,
        open_to_players: bool = False,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        if not self._is_master_user(inner, user):
            return False, []
        scenario_id = inner.scenario_id

        async def run(db):
            await inventory_service.create_container(
                db,
                scenario_id=scenario_id,
                name=name,
                character_id=character_id,
                npc_id=npc_id,
                open_to_players=open_to_players,
            )
            await db.commit()

        try:
            await with_db(run)
        except ContainerError as exc:
            logger.info("create_container refused: %s", exc)
            return False, []
        await self._after_container_change()
        return True, ["characters", "npcs"]

    async def update_container(
        self,
        user: models.User,
        container_id: UUID,
        *,
        name: Optional[str] = None,
        open_to_players: Optional[bool] = None,
        data: Optional[dict[str, Any]] = None,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        if not self._is_master_user(inner, user):
            return False, []
        checked = await self._validated_container_data(inner, data) if data is not None else None

        async def run(db):
            container = await db.get(models.Inventory, container_id)
            if container is None:
                return False
            if name is not None:
                container.name = name.strip() or container.name
            if open_to_players is not None and container.character_id is None and container.npc_id is None:
                container.open_to_players = bool(open_to_players)
            if checked is not None:
                container.data = checked
            await db.commit()
            return True

        if not await with_db(run):
            return False, []
        await self._after_container_change()
        return True, ["characters", "npcs"]

    async def delete_container(self, user: models.User, container_id: UUID) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        if not self._is_master_user(inner, user):
            return False, []

        async def run(db):
            await inventory_service.delete_container(db, container_id)
            await db.commit()

        try:
            await with_db(run)
        except ContainerError as exc:
            logger.info("delete_container refused: %s", exc)
            return False, []
        await self._after_container_change()
        return True, ["characters", "npcs", "items"]

    async def _validated_container_data(self, inner, data: dict[str, Any]) -> dict[str, Any]:
        """data контейнера через плагин правил. Плагин без поддержки контейнеров — как есть."""
        try:
            factory = self._get_rules_factory(inner)
            res = factory.handle(kind="validate", entity="container", payload={"data": data, "tags": []}, context={})
        except Exception:
            logger.exception("container validate failed")
            return dict(data)
        if isinstance(res, dict):
            result = res.get("result") or {}
            if res.get("ok") and isinstance(result.get("data"), dict):
                return result["data"]
        return dict(data)

    # ── мастер и игрок ────────────────────────────────────────────────────────

    async def move_to_container(
        self,
        user: models.User,
        item_id: UUID,
        to_container_id: UUID,
        qty: Optional[int] = None,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        is_master = self._is_master_user(inner, user)

        async def run(db):
            target = await db.get(models.Inventory, to_container_id)
            if target is None:
                raise ContainerError("Контейнер не найден")
            link = await inventory_service.link_of(db, item_id)
            if not is_master:
                # Игрок не берёт предметы со сцены и не отдаёт в чужие контейнеры.
                if link is None:
                    raise ContainerError("Предмет не лежит в контейнере")
                source = await db.get(models.Inventory, link.inventory_id)
                if source is None or not self._player_can_use(inner, user, source):
                    raise ContainerError("Нет доступа к контейнеру с предметом")
                if not self._player_can_use(inner, user, target):
                    raise ContainerError("Нет доступа к целевому контейнеру")
            await inventory_service.move_item(db, item_id=item_id, to_container_id=to_container_id, qty=qty)
            await db.commit()

        try:
            await with_db(run)
        except ContainerError as exc:
            logger.info("move_to_container refused user=%s item=%s: %s", user.id, item_id, exc)
            return False, []
        await self._remove_item_from_any_scene(item_id)
        await self._after_container_change()
        return True, ["characters", "npcs", "items", "scenes"]
