from __future__ import annotations

from datetime import datetime
from uuid import uuid4, UUID
from typing import Optional, Tuple

from app import models, scheme
from app.logger import logger

from app.rules import systems
from app.rules.client import RulesUnavailable
from app.rules.types import Links, SceneContext, ScenePayload
from .data_manager import SessionDataManager



def _index_by_id(xs):
    return {x.id: x for x in (xs or []) if getattr(x, "id", None) is not None}


def _without_flat_items(body: dict) -> dict:
    body.pop("owned_items", None)
    return body


def _ensure_list(xs):
    return xs if isinstance(xs, list) else []



class SessionSceneManager(SessionDataManager):
    # --- helpers ---
    async def _save_scenes(self, scenes: list[scheme.SceneInner]) -> None:
        for scene in scenes:
            scheme.sync_scene_projection(scene)
        await self.set_field("scenes", [s.model_dump(mode="json") for s in scenes])

    async def _save_seen(self, seen_set, *, added: set[UUID] | None = None) -> None:
        if added:
            await self.persist_seen_delta(added)
            return
        if not self.launched_scenario_id:
            await self.set_field("seen", [str(x) for x in seen_set])

    def _ensure_scene_elements(self, el):
        return el or scheme.SceneElementsInner(npc_ids=[], item_ids=[], obstacles=[])

    # --- actions ---
    async def scene_from_location(self, location_id: UUID) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()

        loc = next((l for l in (inner.locations or []) if l.id == location_id), None)
        if not loc:
            return False, []

        # mark location seen
        inner.seen.add(location_id)

        # free items on location: только если у free item есть location_id
        item_ids: list[UUID] = []
        for it in (inner.items or []):
            if hasattr(it, "location_id") and it.location_id == location_id:
                item_ids.append(it.id)

        elements_private = scheme.SceneElementsInner(
            npc_ids=list(getattr(loc, "npc_ids", None) or []),
            item_ids=item_ids,
        )
        scenes = list(inner.scenes or [])
        names = [s.name for s in scenes]
        scene_name = ''
        for i in range(1000):
            tmp = f"Сцена {i+1}"
            if tmp not in names:
                scene_name = tmp
                break

        scene_init_data = await self._new_scene_data(inner)

        scene_time = self.inherit_scene_game_time(inner)

        scene = scheme.SceneInner(
            id=uuid4(),
            data=scene_init_data,
            name=scene_name,
            location_id=location_id,
            character_ids=[],
            public=scheme.SceneElementsInner(npc_ids=[], item_ids=[]),
            private=elements_private,
            datetime=scene_time,
            expanded=False,
            in_top_row=True,
        )
        await self._recompute_available_actions_for_scene(inner, scene)

        scenes.append(scene)

        # save
        await self._save_scenes(scenes)
        await self._save_seen(inner.seen, added={location_id})

        return True, ["scenes", "locations"]  # мастеру scenes достаточно; seen не шлешь апдейтом

    async def del_scene(self, scene_id: UUID, slot: str | None = None) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        # Один объект, два виджета: убираем только тот ряд, из которого удалили.
        if slot == "top" and scene.parent_scene_id is not None and scene.in_top_row:
            scene.in_top_row = False
            scene.expanded = False
            await self._save_scenes(scenes)
            return True, ["scenes"]
        if slot == "subscene" and scene.parent_scene_id is not None and scene.in_top_row:
            scene.parent_scene_id = None
            await self._save_scenes(scenes)
            return True, ["scenes"]

        # Подсцены удалённой сцены: с персонажами — в верхний ряд, иначе герои
        # остались бы в сцене, которую никто не может открыть. Пустые уходят следом.
        gone = {scene_id}
        while orphans := [s for s in scenes if s.parent_scene_id in gone and s.id not in gone]:
            for child in orphans:
                if child.in_top_row or child.character_ids:
                    child.parent_scene_id = None
                    child.in_top_row = True
                else:
                    gone.add(child.id)

        new_scenes = [s for s in scenes if s.id not in gone]
        await self._save_scenes(new_scenes)

        new_actions = [a for a in inner.actions if a.scene_id not in gone]
        serialized_actions = [
            a.model_dump(mode="json") if hasattr(a, "model_dump") else a
            for a in new_actions
        ]
        await self.set_field("actions", serialized_actions)
        return True, ["scenes", "actions"]

    async def forget_object(self, object_id: UUID) -> bool:
        """Убирает удалённый объект из всех сцен: из списков, подлокаций и фишек на картах.

        Ссылка, оставшаяся в сцене, держала удалённый объект в зоне мастера,
        и он висел на экране до перезагрузки.
        """
        inner = await self.get_inner()
        for scene in [s for s in inner.scenes or [] if s.location_id == object_id]:
            await self.del_scene(scene.id)
            inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        changed = False

        def drop(owner, name: str, same) -> None:
            nonlocal changed
            old = list(getattr(owner, name, None) or [])
            kept = [x for x in old if not same(x)]
            if len(kept) != len(old):
                setattr(owner, name, kept)
                changed = True

        for scene in scenes:
            for holder in (scene, *(scene.containers or [])):
                drop(holder, "character_ids", lambda x: x == object_id)
                for side in (holder.public, holder.private):
                    if side is None:
                        continue
                    for name in ("npc_ids", "item_ids", "obstacle_ids"):
                        drop(side, name, lambda x: x == object_id)
                    drop(side, "obstacles", lambda x: x.id == object_id)
            for canvas in scene.canvases or []:
                drop(canvas, "tokens", lambda t: t.entity_id == object_id)
        if changed:
            await self._save_scenes(scenes)
        return changed

    async def set_scene_location(self, scene_id: UUID, location_id: UUID) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = inner.scenes
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        loc = next((l for l in (inner.locations or []) if l.id == location_id), None)
        if not loc:
            return False, []

        inner.seen.add(location_id)
        private = scheme.SceneElementsInner(
            npc_ids=list(getattr(loc, "npc_ids", None) or []),
            item_ids=[
                it.id for it in (inner.items or [])
                if getattr(it, "location_id", None) == location_id
            ],
        )
        scheme.switch_scene_root(scene, location_id, private=private)

        await self._recompute_available_actions_for_scene(inner, scene)

        await self._save_scenes(scenes)
        await self._save_seen(inner.seen, added={location_id})

        return True, ["scenes", "locations"]


    def _child_location_ids(self, parent_loc, locations) -> list[UUID]:
        """Прямые подлокации и цели полигонов карты, без повторов."""
        seen: set[UUID] = set()
        ordered: list[UUID] = []
        parent_id = getattr(parent_loc, "id", None)
        for loc in locations or []:
            if parent_id is not None and getattr(loc, "parent_location_id", None) == parent_id:
                if loc.id not in seen:
                    seen.add(loc.id)
                    ordered.append(loc.id)
        for mo in (getattr(parent_loc, "map_objects", None) or []):
            target_id = getattr(mo, "target_location_id", None)
            if target_id is not None and target_id not in seen:
                seen.add(target_id)
                ordered.append(target_id)
        return ordered

    async def _append_missing_child_scenes(
        self,
        inner,
        scenes: list[scheme.SceneInner],
        parent_scene: scheme.SceneInner,
    ) -> list[scheme.SceneInner]:
        """Дописывает недостающие подсцены. Список scenes меняется на месте."""
        loc_index = {l.id: l for l in (inner.locations or [])}
        parent_loc = loc_index.get(parent_scene.location_id)
        if not parent_loc:
            return []

        existing_child_locs = {
            s.location_id for s in scenes if s.parent_scene_id == parent_scene.id
        }
        existing_names = {s.name for s in scenes}
        new_scenes: list[scheme.SceneInner] = []

        for child_loc_id in self._child_location_ids(parent_loc, inner.locations):
            if child_loc_id == parent_scene.location_id or child_loc_id in existing_child_locs:
                continue
            child_loc = loc_index.get(child_loc_id)
            if not child_loc:
                continue

            base_name = getattr(child_loc, "name", None) or str(child_loc_id)
            scene_name = base_name
            counter = 2
            while scene_name in existing_names:
                scene_name = f"{base_name} ({counter})"
                counter += 1
            existing_names.add(scene_name)

            scene_init_data = await self._new_scene_data(inner)
            child_time = self.inherit_scene_game_time(inner, parent_scene=parent_scene)
            child_scene = scheme.SceneInner(
                id=uuid4(),
                name=scene_name,
                data=scene_init_data,
                location_id=child_loc_id,
                character_ids=[],
                parent_scene_id=parent_scene.id,
                expanded=False,
                in_top_row=False,
                datetime=child_time,
                public=scheme.SceneElementsInner(npc_ids=[], item_ids=[]),
                private=scheme.SceneElementsInner(npc_ids=[], item_ids=[]),
            )
            await self._recompute_available_actions_for_scene(inner, child_scene)
            new_scenes.append(child_scene)
            existing_child_locs.add(child_loc_id)
            inner.seen.add(child_loc_id)

        scenes.extend(new_scenes)
        return new_scenes

    async def sync_subscenes_from_locations(self) -> bool:
        """Для уже существующих сцен дописывает подсцены новых подлокаций."""
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        created: list[scheme.SceneInner] = []
        for scene in list(scenes):
            created.extend(await self._append_missing_child_scenes(inner, scenes, scene))
        if not created:
            return False
        await self._save_scenes(scenes)
        await self._save_seen(inner.seen, added={s.location_id for s in created})
        return True

    async def expand_scene(self, scene_id: UUID) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])

        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        changed = False
        # Подсцена раскрывается в верхний ряд тем же объектом, без второй сцены.
        if scene.parent_scene_id is not None and not scene.in_top_row:
            scene.in_top_row = True
            changed = True
        if not scene.expanded:
            scene.expanded = True
            changed = True

        new_scenes = await self._append_missing_child_scenes(inner, scenes, scene)
        if not new_scenes and not changed:
            return False, []

        await self._save_scenes(scenes)
        if new_scenes:
            await self._save_seen(inner.seen, added={s.location_id for s in new_scenes})
        return True, ["scenes"]

    async def set_show_parent_scene_map(self, scene_id: UUID, value: bool) -> Tuple[bool, list[str]]:
        """Подсцена показывает карту локации родительской сцены всем, кто её видит."""
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene or scene.parent_scene_id is None:
            return False, []
        if bool(scene.show_parent_scene_map) == bool(value):
            return False, []
        scene.show_parent_scene_map = bool(value)
        await self._save_scenes(scenes)
        return True, ["scenes"]

    async def set_merge_subscenes(self, scene_id: UUID, value: bool) -> Tuple[bool, list[str]]:
        """Игроки сцены и её подсцен видят их все; чужие объекты у них серые."""
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene or bool(scene.merge_subscenes) == bool(value):
            return False, []
        scene.merge_subscenes = bool(value)
        await self._save_scenes(scenes)
        return True, ["scenes"]

    async def collapse_scene(self, scene_id: UUID) -> Tuple[bool, list[str]]:
        """
        Схлопывает прямых детей этой сцены.
        Ребёнок, который виден ещё и в верхнем ряду, только перестаёт быть подсценой.
        Остальные дети удаляются, их персонажи, NPC и предметы переносятся родителю.
        """
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])

        parent_scene = next((s for s in scenes if s.id == scene_id), None)
        if not parent_scene:
            return False, []

        child_scenes = [s for s in scenes if s.parent_scene_id == scene_id]
        if not child_scenes:
            return False, []

        parent_scene.public = self._ensure_scene_elements(parent_scene.public)
        parent_scene.private = self._ensure_scene_elements(parent_scene.private)

        existing_pub_npc   = set(parent_scene.public.npc_ids or [])
        existing_pub_item  = set(parent_scene.public.item_ids or [])
        existing_priv_npc  = set(parent_scene.private.npc_ids or [])
        existing_priv_item = set(parent_scene.private.item_ids or [])
        existing_ob_ids    = {
            getattr(ob, "id", None)
            for ob in (parent_scene.private.obstacles or [])
        }

        removable = [s for s in child_scenes if not s.in_top_row]
        for child in child_scenes:
            if child.in_top_row:
                child.parent_scene_id = None

        child_ids = {s.id for s in removable}
        parent_scene.expanded = False

        for child in removable:
            child.public  = self._ensure_scene_elements(child.public)
            child.private = self._ensure_scene_elements(child.private)

            for character_id in (child.character_ids or []):
                if character_id not in parent_scene.character_ids:
                    parent_scene.character_ids.append(character_id)

            # public NPC
            for nid in (child.public.npc_ids or []):
                if nid not in existing_pub_npc:
                    parent_scene.public.npc_ids.append(nid)
                    existing_pub_npc.add(nid)

            # public items
            for iid in (child.public.item_ids or []):
                if iid not in existing_pub_item:
                    parent_scene.public.item_ids.append(iid)
                    existing_pub_item.add(iid)

            # public obstacles
            for ob in (child.public.obstacles or []):
                ob_id = getattr(ob, "id", None)
                if ob_id not in existing_ob_ids:
                    parent_scene.public.obstacles.append(ob)
                    existing_ob_ids.add(ob_id)

            # private NPC
            for nid in (child.private.npc_ids or []):
                if nid not in existing_priv_npc:
                    parent_scene.private.npc_ids.append(nid)
                    existing_priv_npc.add(nid)

            # private items
            for iid in (child.private.item_ids or []):
                if iid not in existing_priv_item:
                    parent_scene.private.item_ids.append(iid)
                    existing_priv_item.add(iid)

            # private obstacles
            for ob in (child.private.obstacles or []):
                ob_id = getattr(ob, "id", None)
                if ob_id not in existing_ob_ids:
                    parent_scene.private.obstacles.append(ob)
                    existing_ob_ids.add(ob_id)

        # убираем дочерние сцены; незаконченные ходы продолжаются в родителе
        new_scenes = [s for s in scenes if s.id not in child_ids]
        new_actions = list(inner.actions or [])
        for action in new_actions:
            if action.scene_id in child_ids:
                action.scene_id = scene_id

        await self._recompute_available_actions_for_scene(inner, parent_scene)
        await self._save_scenes(new_scenes)
        await self.set_field("actions", [
            a.model_dump(mode="json") if hasattr(a, "model_dump") else a
            for a in new_actions
        ])

        return True, ["scenes", "actions"]

    async def move_character_to_scene(self, scene_id: UUID, character_id: UUID) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        found = False

        for scene in scenes:
            if scene.id == scene_id:
                if character_id not in scene.character_ids:
                    scene.character_ids.append(character_id)
                found = True
            else:
                scheme.remove_scene_character(scene, character_id)
            await self._recompute_available_actions_for_scene(inner, scene)

        if not found:
            return False, []

        await self._save_scenes(scenes)
        # можно считать, что сам факт “персонаж в сцене” не делает его seen — но если хочешь:
        # inner.seen.add(character_id); await self._save_seen(inner.seen)

        return True, ["scenes"]

    async def set_scene_time(self, scene_id: UUID, time: str) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        try:
            _ = datetime.fromisoformat(time) if time else None
            scene.datetime = time
        except ValueError:
            logger.warning(f"Invalid datetime format: {time!r}")
            return False, []

        await self._recompute_available_actions_for_scene(inner, scene)
        await self._save_scenes(scenes)
        return True, ["scenes"]


    async def move_to_scene(
        self,
        scene_id: UUID,
        npc_id: UUID = None,
        item_id: UUID = None,
        private: bool = True
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        scene.public = self._ensure_scene_elements(scene.public)
        scene.private = self._ensure_scene_elements(scene.private)

        target = scene.private if private else scene.public
        updated = False

        npc_added = False
        if npc_id is not None and npc_id not in (target.npc_ids or []):
            target.npc_ids.append(npc_id)
            updated = True
            npc_added = True

        if item_id is not None:
            existing = {str(x) for x in (target.item_ids or [])}
            if str(item_id) not in existing:
                target.item_ids = list(target.item_ids or [])
                target.item_ids.append(item_id)
                updated = True

        if not updated:
            return False, []
        
        await self._recompute_available_actions_for_scene(inner, scene)
        await self._save_scenes(scenes)
        if npc_added and npc_id is not None:
            await self._chronicle_npc(scene_id, npc_id, created=False, joined=True)
        return True, ["scenes"]

    async def _chronicle_npc(self, scene_id, npc_id, *, created: bool, joined: bool) -> None:
        from app.services.chronicle import KIND_NPC_CREATED, KIND_SCENE_JOIN, record_line, stamp_from_inner
        from app.services.scenario_entities.common import with_db

        try:
            inner = await self.get_inner()
            scenario_id = await self.get_scenario_id()
            stamp = stamp_from_inner(inner, scene_id)
            if created:
                await with_db(
                    lambda db: record_line(
                        db,
                        scenario_id,
                        kind=KIND_NPC_CREATED,
                        subject_kind="npc",
                        subject_id=npc_id,
                        stamp=stamp,
                        render=True,
                    )
                )
            if joined:
                await with_db(
                    lambda db: record_line(
                        db,
                        scenario_id,
                        kind=KIND_SCENE_JOIN,
                        subject_kind="npc",
                        subject_id=npc_id,
                        stamp=stamp,
                        render=True,
                    )
                )
        except Exception:
            logger.exception("chronicle npc scene=%s npc=%s", scene_id, npc_id)

    async def move_out_scene(
        self,
        scene_id: UUID,
        npc_id: Optional[UUID] = None,
        item_id: Optional[UUID] = None,
        obstacle_id: Optional[UUID] = None,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        scene.public = self._ensure_scene_elements(scene.public)
        scene.private = self._ensure_scene_elements(scene.private)

        updated = False
        item_key = str(item_id) if item_id is not None else None
        npc_key = str(npc_id) if npc_id is not None else None

        for part in (scene.public, scene.private):
            if npc_key is not None and part.npc_ids:
                before = list(part.npc_ids or [])
                part.npc_ids = [x for x in before if str(x) != npc_key]
                if len(part.npc_ids) != len(before):
                    updated = True

            if item_key is not None and part.item_ids:
                before = list(part.item_ids or [])
                part.item_ids = [x for x in before if str(x) != item_key]
                if len(part.item_ids) != len(before):
                    updated = True

            # препятствия – список моделей; фильтруем по id
            if obstacle_id is not None and getattr(part, "obstacles", None):
                before = len(part.obstacles)
                part.obstacles = [
                    ob for ob in part.obstacles
                    if getattr(ob, "id", None) != obstacle_id
                ]
                if len(part.obstacles) != before:
                    updated = True

        if not updated:
            return False, []

        await self._recompute_available_actions_for_scene(inner, scene)
        await self._save_scenes(scenes)
        return True, ["scenes"]


    async def clear_scene_side(self, scene_id: UUID, side: str) -> Tuple[bool, list[str]]:
        """Снять со сцены всё из одной части (во всех локациях сцены). НПС и предметы остаются в сценарии."""
        if side not in ("public", "private"):
            return False, []
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        scheme.sync_scene_projection(scene)
        sides = [getattr(bucket, side) for bucket in scene.containers or []]
        sides.append(getattr(scene, side))
        updated = False
        for part in sides:
            if part is None:
                continue
            if part.npc_ids or part.item_ids or part.obstacle_ids or part.obstacles:
                updated = True
            part.npc_ids = []
            part.item_ids = []
            part.obstacle_ids = []
            part.obstacles = []
        if not updated:
            return False, []

        # Фишки снятых объектов на холстах тоже убираем, персонажи остаются.
        remaining: set[str] = set()
        for bucket in scene.containers or []:
            for part in (bucket.public, bucket.private):
                remaining.update(str(x) for x in (part.npc_ids or []) + (part.item_ids or []) + (part.obstacle_ids or []))
        for canvas in scene.canvases or []:
            canvas.tokens = [
                t for t in (canvas.tokens or [])
                if t.entity_type == "character" or str(t.entity_id) in remaining
            ]

        await self._recompute_available_actions_for_scene(inner, scene)
        await self._save_scenes(scenes)
        return True, ["scenes"]

    async def make_element_public(
        self,
        scene_id: UUID,
        public: bool,
        npc_id: Optional[UUID] = None,
        item_id: Optional[UUID] = None,
        obstacle_id: Optional[UUID] = None,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        scene.public = self._ensure_scene_elements(scene.public)
        scene.private = self._ensure_scene_elements(scene.private)

        src = scene.private if public else scene.public
        dst = scene.public if public else scene.private

        updated = False
        seen_added: set[UUID] = set()

        def _place_id(ids_attr: str, entity_id: UUID) -> bool:
            """Move from src→dst if present; otherwise add to dst (catalog drop)."""
            nonlocal updated
            src_ids = list(getattr(src, ids_attr) or [])
            dst_ids = list(getattr(dst, ids_attr) or [])
            if entity_id in src_ids:
                src_ids = [x for x in src_ids if x != entity_id]
                if entity_id not in dst_ids:
                    dst_ids.append(entity_id)
                setattr(src, ids_attr, src_ids)
                setattr(dst, ids_attr, dst_ids)
                updated = True
                return True
            if entity_id not in dst_ids:
                dst_ids.append(entity_id)
                setattr(dst, ids_attr, dst_ids)
                updated = True
                return True
            return False

        if npc_id is not None and _place_id("npc_ids", npc_id):
            # Public placement (or move into public) marks the entity as seen by players.
            if public:
                inner.seen.add(npc_id)
                seen_added.add(npc_id)

        if item_id is not None and _place_id("item_ids", item_id):
            if public:
                inner.seen.add(item_id)
                seen_added.add(item_id)

        # препятствия: переносим сам объект по id (между public/private)
        if obstacle_id is not None and getattr(src, "obstacles", None):
            for idx, ob in enumerate(src.obstacles):
                if getattr(ob, "id", None) == obstacle_id:
                    obstacle_obj = src.obstacles.pop(idx)
                    dst_obstacles = getattr(dst, "obstacles", None) or []
                    dst_obstacles.append(obstacle_obj)
                    dst.obstacles = dst_obstacles
                    updated = True
                    break

        if not updated:
            return False, []

        await self._recompute_available_actions_for_scene(inner, scene)
        await self._save_scenes(scenes)
        if seen_added:
            await self._save_seen(inner.seen, added=seen_added)

        return True, ["scenes", "npcs", "items"]



    async def update_scene_data(self, scene_id: UUID, data: dict) -> Tuple[bool, list[str]]:
        """
        Обновляет scene.data и пересчитывает available_actions_by_role для этой сцены.
        Возвращает (ok, fields_to_broadcast).
        """
        inner = await self.get_inner()
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if not scene:
            return False, []

        # Нормализация: в redis/json пусть едет только json-совместимое
        # (если data вдруг pydantic-модель)
        if hasattr(data, "model_dump"):
            data = data.model_dump(mode="json")  # type: ignore[assignment]
        elif hasattr(data, "dict"):
            data = data.dict()  # type: ignore[assignment]

        if not isinstance(data, dict):
            return False, []

        scene.data = data

        await self._recompute_available_actions_for_scene(inner, scene)
        await self._save_scenes(scenes)

        # мастеру достаточно обновить scenes
        return True, ["scenes"]



    def _scene_context(self, inner: scheme.GameSessionInner, scene: scheme.SceneInner) -> SceneContext:
        # indexes
        loc_index = _index_by_id(getattr(inner, "locations", None))
        ch_index = _index_by_id(inner.characters)
        npc_index = _index_by_id(getattr(inner, "npcs", None))
        item_index = _index_by_id(getattr(inner, "items", None))

        # location (обязателен для scheme.Scene)
        loc = loc_index.get(scene.location_id)
        if not loc:
            # если локация исчезла — создаём заглушку, но лучше логировать
            loc = scheme.Location(id=scene.location_id, name="(unknown)", description=None)  # подстрой под твой Location
            # если Location требует другие поля — сделай минимальный валидный конструктор

        # TODO предметы в нпс
        # characters: ids -> objects
        characters = []
        for cid in _ensure_list(scene.character_ids):
            ch = ch_index.get(cid)
            if ch:
                ch: scheme.InnerCharacter
                character = ch.model_dump(mode="json")
                # Правила видят предметы только через контейнеры.
                character.pop("owned_items", None)
                characters.append(character)

        # public/private: ids -> objects
        pub_ids = scene.public.npc_ids if scene.public else []
        pub_items = scene.public.item_ids if scene.public else []

        npcs=[_without_flat_items(npc_index[n].model_dump(mode="json")) for n in pub_ids if n in npc_index]
        items=[item_index[i].model_dump(mode="json") for i in pub_items if i in item_index]


        location = loc.model_dump(mode="json")
        if "data" not in location:
            location["data"] = {}

        return SceneContext(
            id=scene.id,
            name=scene.name,
            data=scene.data if isinstance(scene.data, dict) else {},
            location=location,
            characters=characters,
            npcs=npcs,
            items=items,
            obstacles=[o.model_dump(mode="json") for o in scene.public.obstacles],
        )

    def _scene_payload(self, inner: scheme.GameSessionInner, scene: scheme.SceneInner) -> ScenePayload:
        sc: SceneContext = self._scene_context(inner, scene)

        players = getattr(inner, "players", None) or []
        # links лучше собирать из players, а не из inner.characters.player
        char_to_user: dict[str, str] = {}
        for p in players:
            cid = getattr(p, "character_id", None)
            user = getattr(p, "user", None)
            uid = getattr(user, "id", None) if user else None
            if cid and uid:
                char_to_user[str(cid)] = str(uid)

        return ScenePayload(
            scene=sc,
            players=[p.model_dump(mode="json") for p in players],
            links=Links(characterToUserId=char_to_user),
        )


    async def _new_scene_data(self, inner: scheme.GameSessionInner) -> dict:
        try:
            return await systems.card(inner.rule_id_str, "init", "scene")
        except RulesUnavailable:
            return {}  # сцена откроется и без правил, умолчания они подставят сами

    async def _recompute_available_actions_for_scene(self, inner: scheme.GameSessionInner, scene: scheme.SceneInner) -> None:
        payload = self._scene_payload(inner, scene).model_dump(mode="json")
        try:
            scene.available_actions_by_role = await systems.scene_actions(inner.rule_id_str, payload)
        except RulesUnavailable:
            # Игра идёт дальше с прежними кнопками.
            scene.available_actions_by_role = scene.available_actions_by_role or {role: [] for role in systems.ROLES}

    def _location_tree_ids(self, root_id: UUID, locations) -> list[UUID]:
        children: dict[UUID | None, list[UUID]] = {}
        for loc in locations or []:
            children.setdefault(getattr(loc, "parent_location_id", None), []).append(loc.id)
        ordered: list[UUID] = []
        stack = [root_id]
        seen: set[UUID] = set()
        while stack:
            current = stack.pop()
            if current in seen:
                continue
            seen.add(current)
            ordered.append(current)
            stack.extend(children.get(current, []))
        return ordered

    def _location_has_map(self, loc) -> bool:
        if getattr(loc, "map_url", None):
            return True
        drawing = getattr(loc, "excalidraw_map_json", None) or {}
        # Один размер без картинки и рисунка — пустой лист, а не карта.
        return bool(isinstance(drawing, dict) and drawing.get("elements"))

    def _bucket_for(self, scene: scheme.SceneInner, location_id: UUID) -> scheme.SceneLocationBucket:
        scheme.sync_scene_projection(scene)
        bucket = next((item for item in scene.containers if item.location_id == location_id), None)
        if bucket is None:
            bucket = scheme.SceneLocationBucket(location_id=location_id)
            scene.containers.append(bucket)
            if location_id == scene.location_id:
                scene.public = bucket.public
                scene.private = bucket.private
        return bucket

    async def create_scene_canvases(
        self,
        scene_id: UUID,
        location_id: UUID | None = None,
        all_maps: bool = False,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scene = next((item for item in (inner.scenes or []) if item.id == scene_id), None)
        if not scene:
            return False, []
        by_id = {loc.id: loc for loc in (inner.locations or [])}
        tree = self._location_tree_ids(scene.location_id, inner.locations or [])
        # Холст без карты пустой, его не создаём.
        if all_maps:
            wanted = [loc_id for loc_id in tree if loc_id in by_id and self._location_has_map(by_id[loc_id])]
        elif location_id is not None and location_id in by_id and self._location_has_map(by_id[location_id]):
            wanted = [location_id]
        else:
            return False, []
        existing = {canvas.location_id for canvas in scene.canvases}
        created = False
        for loc_id in wanted:
            if all_maps and loc_id in existing:
                continue
            loc = by_id[loc_id]
            scene.canvases.append(scheme.SceneCanvas(
                id=uuid4(),
                location_id=loc_id,
                name=getattr(loc, "name", None) or "Холст",
            ))
            created = True
            existing.add(loc_id)
        if not scene.shown_canvas_id and scene.canvases:
            scene.shown_canvas_id = scene.canvases[0].id
        if not created:
            return False, []
        await self._save_scenes(inner.scenes)
        return True, ["scenes"]

    async def delete_scene_canvas(self, scene_id: UUID, canvas_id: UUID) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scene = next((item for item in (inner.scenes or []) if item.id == scene_id), None)
        if not scene:
            return False, []
        scene.canvases = [canvas for canvas in scene.canvases if canvas.id != canvas_id]
        if scene.shown_canvas_id == canvas_id:
            scene.shown_canvas_id = scene.canvases[0].id if scene.canvases else None
        scene.player_canvas = {
            player_id: cid for player_id, cid in (scene.player_canvas or {}).items() if cid != canvas_id
        }
        await self._save_scenes(inner.scenes)
        # Рисунки холста уходят вместе с ним; влитое в карту остаётся в карте.
        overlays = await self._load_overlays()
        kept = [item for item in overlays if item.canvas_id != canvas_id]
        if len(kept) != len(overlays):
            await self.set_field("map_overlays", [item.model_dump(mode="json") for item in kept])
            return True, ["scenes", "map_overlays"]
        return True, ["scenes"]

    async def set_shown_canvas(self, scene_id: UUID, canvas_id: UUID) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scene = next((item for item in (inner.scenes or []) if item.id == scene_id), None)
        if not scene or not any(canvas.id == canvas_id for canvas in scene.canvases):
            return False, []
        scene.shown_canvas_id = canvas_id
        await self._save_scenes(inner.scenes)
        return True, ["scenes"]

    async def set_player_canvas(
        self,
        scene_id: UUID,
        player_id: UUID,
        canvas_id: UUID | None,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scene = next((item for item in (inner.scenes or []) if item.id == scene_id), None)
        if not scene:
            return False, []
        key = str(player_id)
        if canvas_id is None:
            scene.player_canvas.pop(key, None)
        elif any(canvas.id == canvas_id for canvas in scene.canvases):
            scene.player_canvas[key] = canvas_id
        else:
            return False, []
        await self._save_scenes(inner.scenes)
        return True, ["scenes"]

    async def update_scene_canvas(
        self,
        scene_id: UUID,
        canvas_id: UUID,
        *,
        tokens: list | None = None,
        grid_on: bool | None = None,
        mask_ids: list | None = None,
        name: str | None = None,
    ) -> Tuple[bool, list[str]]:
        inner = await self.get_inner()
        scene = next((item for item in (inner.scenes or []) if item.id == scene_id), None)
        if not scene:
            return False, []
        canvas = next((item for item in scene.canvases if item.id == canvas_id), None)
        if canvas is None:
            return False, []
        if tokens is not None:
            canvas.tokens = [scheme.SceneToken.model_validate(token) for token in tokens]
        if grid_on is not None:
            canvas.grid_on = grid_on
        if mask_ids is not None:
            canvas.mask_ids = [UUID(str(item)) for item in mask_ids]
        if name is not None:
            canvas.name = name
        await self._save_scenes(inner.scenes)
        return True, ["scenes"]

    async def _load_overlays(self) -> list[scheme.MapOverlay]:
        raw = await self.get_field("map_overlays") or []
        overlays = []
        for item in raw:
            overlays.append(item if isinstance(item, scheme.MapOverlay) else scheme.MapOverlay.model_validate(item))
        return overlays

    async def save_map_overlay(self, payload: dict) -> Tuple[bool, list[str]]:
        overlays = await self._load_overlays()
        overlay = scheme.MapOverlay.model_validate({
            **payload,
            "id": payload.get("id") or str(uuid4()),
        })
        replaced = False
        for index, current in enumerate(overlays):
            if current.id == overlay.id:
                overlay.location_id = current.location_id
                overlay.canvas_id = current.canvas_id
                overlays[index] = overlay
                replaced = True
                break
        if not replaced:
            overlays.append(overlay)
        await self.set_field("map_overlays", [item.model_dump(mode="json") for item in overlays])
        return True, ["map_overlays"]

    async def delete_map_overlay(self, overlay_id: UUID) -> Tuple[bool, list[str]]:
        overlays = [item for item in await self._load_overlays() if item.id != overlay_id]
        await self.set_field("map_overlays", [item.model_dump(mode="json") for item in overlays])
        inner = await self.get_inner()
        for scene in inner.scenes or []:
            for canvas in scene.canvases:
                canvas.mask_ids = [mask_id for mask_id in canvas.mask_ids if mask_id != overlay_id]
        await self._save_scenes(inner.scenes)
        return True, ["map_overlays", "scenes"]

    async def merge_map_overlay(self, overlay_id: UUID) -> Tuple[bool, list[str]]:
        from sqlalchemy import select
        from sqlalchemy.orm import selectinload

        from app.infrastructure.database import AsyncSessionLocal
        from app.services.map_polygons import append_overlay_elements, elements_to_map_objects

        overlays = await self._load_overlays()
        overlay = next((item for item in overlays if item.id == overlay_id), None)
        if overlay is None:
            return False, []
        inner = await self.get_inner()
        async with AsyncSessionLocal() as db:
            row = (await db.execute(
                select(models.Location).where(
                    models.Location.id == overlay.location_id,
                    models.Location.scenario_id == inner.scenario_id,
                ).options(selectinload(models.Location.map_objects))
            )).scalars().first()
            if row is None:
                return False, []
            merged = append_overlay_elements(row.excalidraw_map_json, overlay.scene, str(overlay.id))
            existing = [
                {
                    "id": poly.id,
                    "name": poly.name,
                    "name_is_manual": bool(getattr(poly, "name_is_manual", False)),
                    "internal_id": poly.internal_id,
                    "color": poly.color,
                    "polygon_list": poly.polygon_list,
                    "source_location_id": poly.source_location_id,
                    "target_location_id": poly.target_location_id,
                    "is_shown": poly.is_shown,
                    "is_line": poly.is_line,
                    "is_filled": poly.is_filled,
                    "alpha": poly.alpha,
                    "icon": poly.icon,
                    "icon_url": poly.icon_url,
                }
                for poly in (row.map_objects or [])
            ]
            rebuilt = elements_to_map_objects(merged.get("elements") or [], existing, str(row.id))
            by_internal = {poly.internal_id: poly for poly in (row.map_objects or []) if poly.internal_id}
            seen: set[str] = set()
            for obj in rebuilt:
                internal_id = obj.get("internal_id")
                seen.add(internal_id)
                current = by_internal.get(internal_id)
                payload = {key: value for key, value in obj.items() if key != "id"}
                payload["source_location_id"] = row.id
                if current is None:
                    db.add(models.MapObjectPolygon(**payload))
                    continue
                for key, value in payload.items():
                    setattr(current, key, value)
            for poly in list(row.map_objects or []):
                if poly.internal_id and poly.internal_id not in seen:
                    await db.delete(poly)
            row.excalidraw_map_json = merged
            await db.commit()
        await self.invalidate_entity_cache()
        # Влитый рисунок стал частью карты: отдельно его больше нет.
        await self.delete_map_overlay(overlay_id)
        return True, ["locations", "map_overlays", "scenes"]

    async def set_location_map_grid(self, location_id: UUID, map_grid: dict) -> Tuple[bool, list[str]]:
        from sqlalchemy import select

        from app.infrastructure.database import AsyncSessionLocal

        inner = await self.get_inner()
        async with AsyncSessionLocal() as db:
            row = (await db.execute(
                select(models.Location).where(
                    models.Location.id == location_id,
                    models.Location.scenario_id == inner.scenario_id,
                )
            )).scalars().first()
            if row is None:
                return False, []
            data = dict(row.data or {})
            data["map_grid"] = map_grid
            row.data = data
            await db.commit()
        await self.invalidate_entity_cache()
        return True, ["locations"]

    # async def apply_exposition(
    #     self,
    #     user: models.User,
    #     *,
    #     scene_id: UUID,
    #     exposition_id: UUID,
    #     from_location_id: Optional[UUID] = None,
    #     from_story_beat: Optional[UUID] = None,
    # ) -> Tuple[bool, list[str]]:
    #     """
    #     Применяет экспозицию к сцене:
    #     - NPC из экспозиции добавляются в private.npc_ids, если их ещё нет в локации;
    #     - предметы экспозиции добавляются в private.item_ids, если никем не владеют;
    #     - препятствия экспозиции копируются в private (внутри scene.data или отдельного поля).
    #     Всё это кладётся в private-часть сцены.
    #     """
    #     inner = await self.get_inner()

    #     scenes = list(inner.scenes or [])
    #     scene = next((s for s in scenes if s.id == scene_id), None)
    #     if not scene:
    #         logger.warning("apply_exposition: scene not found: %s", scene_id)
    #         return False, []

    #     # master-only, как и остальные scene-операции
    #     if not (inner.master and str(inner.master.id) == str(user.id)):
    #         return False, []

    #     # 1) найти экспозицию
    #     exposure = None

    #     # из локации
    #     if from_location_id:
    #         loc = next((l for l in (inner.locations or []) if l.id == from_location_id), None)
    #         if not loc:
    #             logger.warning("apply_exposition: location not found: %s", from_location_id)
    #             return False, []
    #         exposures = getattr(loc, "scene_exposures", None) or []
    #         exposure = next((e for e in exposures if e.id == exposition_id), None)

    #     # из сюжетного бита
    #     if exposure is None and from_story_beat:
    #         beat = next((b for b in (inner.story_beats or []) if b.id == from_story_beat), None)
    #         if not beat:
    #             logger.warning("apply_exposition: story_beat not found: %s", from_story_beat)
    #             return False, []
    #         exposures = getattr(beat, "scene_exposures", None) or []
    #         exposure = next((e for e in exposures if e.id == exposition_id), None)

    #     if exposure is None:
    #         logger.warning(
    #             "apply_exposition: exposition not found: %s (loc=%s, beat=%s)",
    #             exposition_id,
    #             from_location_id,
    #             from_story_beat,
    #         )
    #         return False, []
    #     exposure = scheme.InnerSceneExposure.model_validate(exposure)

    #     # 2) подготовить private часть сцены
    #     scene.private = self._ensure_scene_elements(scene.private)
    #     private = scene.private

    #     # logger.info(f"{exposure.npc_ids} -> {private.npc_ids=}")
    #     existing_npc_ids = set(private.npc_ids or [])
    #     existing_item_ids = set(private.item_ids or [])

    #     # 3) NPC экспозиции -> private, если ещё не в локации
    #     # предполагаю, что в InnerSceneExposure хранится список npc.id (или целые объекты)
    #     exposure_npc_ids: list[UUID] = []
    #     for npc_id in exposure.npc_ids:
    #         exposure_npc_ids.append(npc_id)

    #     # NPC, уже привязанные к локации (loc.npc_ids), считаем "в локации"
    #     loc_npc_ids = set()
    #     if scene.location_id:
    #         loc = next((l for l in (inner.locations or []) if l.id == scene.location_id), None)
    #         if loc:
    #             loc_npc_ids = set(getattr(loc, "npc_ids", None) or [])

    #     for nid in exposure_npc_ids:
    #         if nid in loc_npc_ids:
    #             # уже в локации, можно не добавлять
    #             continue
    #         if nid not in existing_npc_ids:
    #             private.npc_ids.append(nid)
    #             existing_npc_ids.add(nid)

    #     # 4) предметы экспозиции: только если ими никто не владеет
    #     # предполагаем, что в exposure.items лежат InnerFreeGameItem (id/location_id/...),
    #     # и фактические экземпляры уже есть в inner.items
    #     items_by_id = {it.id: it for it in inner.items}

    #     def _is_free_item(inner: scheme.GameSessionInner, item_id: UUID) -> bool:
    #         """
    #         "Никто не владеет":
    #         - item.id есть в inner.items,
    #         - нет в owned_items персонажей/нпс,
    #         - не привязан к другой локации (или привязан к локации сцены).
    #         """
    #         item = items_by_id.get(item_id)
    #         if not item:
    #             return False

    #         # у персонажей
    #         for ch in inner.characters or []:
    #             for it in getattr(ch, "owned_items", None) or getattr(ch, "owneditems", None) or []:
    #                 if getattr(it, "id", None) == item_id:
    #                     return False

    #         # у нпс
    #         for npc in inner.npcs or []:
    #             for it in getattr(npc, "owned_items", None) or getattr(npc, "owneditems", None) or []:
    #                 if getattr(it, "id", None) == item_id:
    #                     return False

    #         # локация: если у айтема есть location_id и она не совпадает с scene.location_id — не трогаем
    #         item_loc = getattr(item, "location_id", None)
    #         if item_loc and scene.location_id and item_loc != scene.location_id:
    #             return False

    #         return True

    #     for iid in exposure.item_ids:
    #         if not _is_free_item(inner, iid):
    #             continue
    #         if iid not in existing_item_ids:
    #             private.item_ids.append(iid)
    #             existing_item_ids.add(iid)

    #     # 5) препятствия: делаем копию и кладём в private‑часть сцены
    #     # нужно решить, где хранить препятствия сцены.
    #     # Допустим, в scene.data["obstacles_private"] : list[ObstacleOut]
    #     exposure_obstacles = getattr(exposure, "obstacles", None) or []
    #     if exposure_obstacles:
    #         obstacles_private = list(scene.private.obstacles or [])
    #         for ob in exposure_obstacles:
    #             # ob уже ObstacleOut (или совместимая модель)
    #             if hasattr(ob, "model_copy"):
    #                 new_ob = ob.model_copy(deep=True)
    #             else:
    #                 new_ob = scheme.ObstacleOut.model_validate(ob)

    #             # новый id
    #             try:
    #                 new_ob.id = uuid4()
    #             except Exception:
    #                 pass

    #             obstacles_private.append(new_ob)

    #         scene.private.obstacles = obstacles_private

    #     # 6) пересчитать available_actions и сохранить
    #     await self._recompute_available_actions_for_scene(inner, scene)
    #     await self._save_scenes(scenes)

    #     return True, ["scenes"]

