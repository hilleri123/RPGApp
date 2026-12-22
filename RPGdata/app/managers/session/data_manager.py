from __future__ import annotations

import asyncio

from uuid import UUID

from app.rules.types import ValidateResult
from redis.commands.json.path import Path
from typing import Any, Dict, Optional

from redis.exceptions import ResponseError
from sqlalchemy import select
from app.services.character_membership import in_scenario
from app.infrastructure.redis_service import redis_client
from app.infrastructure.database import AsyncSessionLocal
from app.rules import systems
from app.logger import logger
from app import scheme, models
from app.scheme.session.runtime import SessionRuntimeState
from app.managers.session.entity_loader import SessionEntityLoader, ScenarioEntitiesSnapshot
from app.managers.session.locks import session_writer

SESSION_KEY_PREFIX = "session"
LAUNCHED_KEY_PREFIX = "launched"

_RUNTIME_FIELDS = frozenset(SessionRuntimeState.model_fields.keys())

# Поля сессии, у которых есть своя таблица: правки из сессии нужно писать в
# Postgres, иначе они исчезают на следующем get_inner().
_PERSISTED_ENTITY_MODELS: dict[str, Any] = {
    "npcs": models.NPC,
    "characters": models.PlayerCharacter,
    "items": models.GameItem,
    "locations": models.Location,
    "obstacles": models.Obstacle,
    "notes": models.Note,
    "story_beats": models.StoryBeat,
}

# Производные и рантайм-поля без своей таблицы: писать их некуда, но и делать
# вид, что запись прошла, нельзя.
_UNBACKED_ENTITY_FIELDS = frozenset({"counters", "todos", "audio", "factories"})

# Эти поля сессии лежат строками в Postgres. В Redis остаётся пустой список.
_PG_RUNTIME_FIELDS = frozenset({"scenes", "actions", "logs", "audio_queue", "map_overlays"})


class SessionDataManager:
    def __init__(self, session_id: str, launched_scenario_id: str | None = None):
        self.session_id = session_id
        self.launched_scenario_id = launched_scenario_id
        self._entity_cache: dict[UUID, ScenarioEntitiesSnapshot] = {}
        self._entity_generation = 0
        # Чтение, которое уже идёт: одновременные запросы ждут его, а не грузят сценарий заново.
        self._entity_loading: dict[UUID, tuple[int, asyncio.Future]] = {}

    def _session_key(self) -> str:
        if self.launched_scenario_id:
            return f"{LAUNCHED_KEY_PREFIX}:{self.launched_scenario_id}"
        return f"{SESSION_KEY_PREFIX}:{self.session_id}"

    def writing(self):
        """Очередь записи: одно действие над сессией за раз, вложенность разрешена."""
        return session_writer(self._session_key())

    def _m_path(self, field: str) -> Path:
        assert field in _RUNTIME_FIELDS, f"Поле {field} отсутствует в SessionRuntimeState"
        return Path(f".{field}")

    async def session_exists(self) -> bool:
        return await redis_client.exists(self._session_key()) == 1

    async def delete_session(self) -> None:
        from app.services.session_object_store import SessionObjectStore

        await SessionObjectStore(self.session_id).delete_session_rows()
        await redis_client.delete(self._session_key())

    async def get_runtime(self) -> SessionRuntimeState:
        data = await redis_client.json().get(self._session_key())
        if not data:
            raise ValueError(f"session not found in redis: {self.session_id}")
        data = await self._overlay_session_objects(data)
        return SessionRuntimeState.model_validate(data)

    async def set_runtime(self, runtime: SessionRuntimeState) -> None:
        dumped = runtime.model_dump(mode="json")
        await self._store_session_objects(dumped)
        for field in _PG_RUNTIME_FIELDS:
            dumped[field] = []
        await redis_client.json().set(self._session_key(), Path.root_path(), dumped)
        self._mark_visibility_dirty()

    async def _overlay_session_objects(self, data: dict) -> dict:
        from app.services.session_object_store import SessionObjectStore

        store = SessionObjectStore(self.session_id)
        for field in _PG_RUNTIME_FIELDS:
            loaded = await store.load(field)
            if loaded is None and data.get(field):
                await store.save(field, data[field])
                loaded = data[field]
            if loaded is not None:
                data[field] = loaded
        return data

    async def _store_session_objects(self, dumped: dict) -> None:
        from app.services.gesture_service import materialize_gestures
        from app.services.session_object_store import SessionObjectStore

        store = SessionObjectStore(self.session_id)
        for field in _PG_RUNTIME_FIELDS:
            value = dumped.get(field) or []
            if field in ("actions", "logs"):
                value = await materialize_gestures(value, session_id=self.session_id, user_id=None)
                dumped[field] = value
            await store.save(field, value)

    def _mark_visibility_dirty(self) -> None:
        from app.services.change_scheduler import scheduler

        scheduler.mark_dirty(self.session_id)

    async def journal_objects(self, objects: list[tuple[str, Any]]) -> None:
        """Попросить стол перечитать тела, хотя сами объекты не менялись.

        Нужно, когда меняется не объект, а то, сколько его видит игрок:
        мастер открыл характеристики или передал персонажа.
        """
        from app.models.object_change import ObjectChange

        async with AsyncSessionLocal() as db:
            for object_type, object_id in objects:
                if object_id:
                    db.add(ObjectChange(
                        object_type=object_type, object_id=UUID(str(object_id)), version=0, op="updated",
                        session_id=UUID(str(self.session_id)),
                    ))
            await db.commit()
        self._mark_visibility_dirty()

    async def _load_entities(self, scenario_id: UUID) -> ScenarioEntitiesSnapshot:
        cached = self._entity_cache.get(scenario_id)
        if cached is not None:
            return cached

        generation = self._entity_generation
        pending = self._entity_loading.get(scenario_id)
        if pending is not None and pending[0] == generation:
            return await asyncio.shield(pending[1])

        task = asyncio.ensure_future(self._read_entities(scenario_id))
        self._entity_loading[scenario_id] = (generation, task)
        try:
            entities = await asyncio.shield(task)
        finally:
            if self._entity_loading.get(scenario_id, (None, None))[1] is task:
                self._entity_loading.pop(scenario_id, None)

        # Пока читали, кто-то сбросил кэш: отдать снимок можно, запоминать нельзя.
        if generation == self._entity_generation:
            self._entity_cache[scenario_id] = entities
        return entities

    async def _read_entities(self, scenario_id: UUID) -> ScenarioEntitiesSnapshot:
        async with AsyncSessionLocal() as db:
            return await SessionEntityLoader(db).load_snapshot(scenario_id, use_cache=False)

    async def invalidate_entity_cache(self) -> None:
        """Объекты сценария изменились: перечитать их и пересобрать зоны видимости.

        Без пересборки новая заметка или НПС не входили ни в чью зону и не
        появлялись за столом, пока зону не сдвигало что-нибудь другое.
        """
        await self.drop_entity_cache()
        self._mark_visibility_dirty()

    async def drop_entity_cache(self) -> None:
        self._entity_generation += 1
        runtime = await self.get_runtime()
        self._entity_cache.pop(runtime.scenario_id, None)

    async def get_inner(self) -> scheme.GameSessionInner:
        """View-model: runtime from Redis + entities from PostgreSQL."""
        runtime = await self.get_runtime()
        entities = await self._load_entities(runtime.scenario_id)

        scenario_fields = entities.as_inner_scenario_fields()
        scenario_fields.pop("id", None)

        return scheme.GameSessionInner.model_validate({
            **runtime.model_dump(mode="json"),
            **scenario_fields,
            "todos": entities.todos,
            "obstacles": entities.obstacles,
        })

    async def set_inner(self, inner: scheme.GameSessionInner) -> None:
        """Persist only runtime fields to Redis.

        Полей, которых в inner нет (подход, запущенный сценарий, партия), не теряем: без
        привязки к подходу список игр закрывает живую сессию как потерянную.
        """
        data = inner.model_dump(mode="json")
        missing = SessionRuntimeState.model_fields.keys() - data.keys()
        if missing and await self.session_exists():
            current = await self.get_runtime()
            data.update(current.model_dump(mode="json", include=set(missing)))
        runtime = SessionRuntimeState.model_validate(data)
        await self.set_runtime(runtime)

    async def get_scenario_id(self):
        runtime = await self.get_runtime()
        return runtime.scenario_id

    async def get_field(self, field: str) -> Any:
        if field in _PG_RUNTIME_FIELDS:
            runtime = await self.get_runtime()
            return getattr(runtime, field)
        if field in _RUNTIME_FIELDS:
            try:
                return await redis_client.json().get(self._session_key(), self._m_path(field))
            except ResponseError as exc:
                if "does not exist" not in str(exc):
                    raise
                runtime = await self.get_runtime()
                return getattr(runtime, field)
        inner = await self.get_inner()
        return getattr(inner, field)

    async def set_field(self, field: str, value: Any) -> None:
        if field in _PG_RUNTIME_FIELDS:
            from app.services.gesture_service import materialize_gestures
            from app.services.session_object_store import SessionObjectStore

            if field in ("actions", "logs"):
                value = await materialize_gestures(value, session_id=self.session_id, user_id=None)
            await SessionObjectStore(self.session_id).save(field, value)
            try:
                await redis_client.json().set(self._session_key(), self._m_path(field), [])
            except ResponseError as exc:
                if "does not exist" not in str(exc):
                    raise
            self._mark_visibility_dirty()
            return
        if field not in _RUNTIME_FIELDS:
            # Entity fields live in Postgres (not Redis). Session patches / WS
            # updates must write data+tags back or HP/resource changes are lost
            # on the next get_inner() reload.
            if field in _PERSISTED_ENTITY_MODELS:
                if value is not None:
                    await self._persist_entity_list_to_db(field, value)
                await self.invalidate_entity_cache()
            elif field in _UNBACKED_ENTITY_FIELDS:
                # Записывать некуда — у поля нет своей таблицы. Молчать здесь
                # нельзя: правка выглядит применённой до ближайшего get_inner(),
                # а потом бесследно исчезает.
                logger.warning(
                    "set_field: поле %s не имеет хранилища, запись потеряна session=%s",
                    field,
                    self.session_id,
                )
                await self.invalidate_entity_cache()
            return
        await redis_client.json().set(self._session_key(), self._m_path(field), value)

    async def _persist_entity_list_to_db(self, field: str, value: Any) -> None:
        """Write session-mutated entity data/tags to PostgreSQL."""
        items = value if isinstance(value, list) else []
        if not items:
            return

        model = _PERSISTED_ENTITY_MODELS.get(field)
        if model is None:
            return

        by_id: dict[UUID, dict] = {}
        for raw in items:
            if hasattr(raw, "model_dump"):
                raw = raw.model_dump(mode="json")
            if not isinstance(raw, dict):
                continue
            eid = raw.get("id")
            if not eid:
                continue
            try:
                by_id[UUID(str(eid))] = raw
            except ValueError:
                logger.warning("malformed entity id field=%s id=%r", field, eid)
        if not by_id:
            return

        scenario_id = await self.get_scenario_id()

        updated = 0
        async with AsyncSessionLocal() as db:
            # Only entities of this session's scenario may be written: the list
            # originates from the client payload and may reference foreign ids.
            scope = (
                in_scenario(scenario_id)
                if field == "characters"
                else model.scenario_id == scenario_id
            )
            rows = (await db.execute(
                select(model).where(
                    model.id.in_(by_id.keys()),
                    scope,
                )
            )).scalars().all()

            rejected = set(by_id) - {row.id for row in rows}
            if rejected:
                logger.warning(
                    "rejected %s foreign entity ids field=%s session=%s scenario=%s ids=%s",
                    len(rejected),
                    field,
                    self.session_id,
                    scenario_id,
                    sorted(str(i) for i in rejected),
                )

            # У части сущностей (заметки, вехи) нет колонки data — присваивание
            # создало бы обычный питоновский атрибут, и запись снова потерялась бы.
            columns = {c.name for c in model.__table__.columns}

            for obj in rows:
                raw = by_id[obj.id]
                changed = False
                if "data" in raw and raw["data"] is not None and "data" in columns and obj.data != raw["data"]:
                    obj.data = raw["data"]
                    changed = True
                if "tags" in raw and raw["tags"] is not None and "tags" in columns and list(obj.tags or []) != list(raw["tags"] or []):
                    obj.tags = list(raw["tags"] or [])
                    changed = True
                if changed:
                    updated += 1
            if updated:
                await db.commit()
                self._mark_visibility_dirty()
                logger.info(
                    "persisted %s entity field=%s session=%s",
                    updated,
                    field,
                    self.session_id,
                )

    async def get_scenes(self):
        return await self.get_field("scenes")

    async def set_scenes(self, scenes_value):
        if hasattr(scenes_value, "model_dump"):
            scenes_value = scenes_value.model_dump(mode="json")
        await self.set_field("scenes", scenes_value)

    async def add_log(self, log: scheme.LogUnion) -> None:
        logs = await self.get_field("logs") or []
        logs.append(log.model_dump(mode="json"))
        await self.set_field("logs", logs)

    async def add_notification(self, notif: scheme.NotificationUnion) -> None:
        notifications = await self.get_field("notifications") or []
        notifications.append(notif.model_dump(mode="json"))
        await self.set_field("notifications", notifications)

    async def persist_seen_delta(self, new_ids: set[UUID]) -> None:
        if not new_ids:
            return
        if self.launched_scenario_id:
            from app.services.player_seen_service import add_seen_for_users

            inner = await self.get_inner()
            async with AsyncSessionLocal() as db:
                user_ids = await self._approach_user_ids()
                await add_seen_for_users(
                    db,
                    launched_scenario_id=UUID(self.launched_scenario_id),
                    user_ids=user_ids,
                    seen_ids=new_ids,
                    inner=inner,
                )
                await db.commit()
            return

        inner = await self.get_inner()
        from app.services.entity_seen import resolve_seen_entries_from_inner

        entries = resolve_seen_entries_from_inner(inner, new_ids)
        inner.seen.update(entry[1] for entry in entries)
        await self.set_field("seen", [str(x) for x in inner.seen])

    async def _approach_user_ids(self) -> list[UUID]:
        inner = await self.get_inner()
        ids: list[UUID] = []
        for p in inner.players or []:
            uid = getattr(getattr(p, "user", None), "id", None)
            if uid:
                ids.append(UUID(str(uid)))
        return ids

    async def get_player_seen_sets(
        self, user_id: UUID
    ) -> tuple[set[UUID], list]:
        if self.launched_scenario_id:
            from app.services.player_seen_service import get_player_seen

            async with AsyncSessionLocal() as db:
                return await get_player_seen(
                    db,
                    launched_scenario_id=UUID(self.launched_scenario_id),
                    user_id=user_id,
                )
        inner = await self.get_inner()
        return set(inner.seen or []), []

    async def get_party_filter_tags(self) -> list[str]:
        runtime = await self.get_runtime()
        party_id = runtime.party_id
        if not party_id:
            return []
        async with AsyncSessionLocal() as db:
            party = await db.get(models.ScenarioParty, party_id)
            return list(party.filter_tags or []) if party else []

    async def validate_data(self, entity: str, data: dict[str, Any], tags: list[str], context: dict[str, Any]):
        runtime = await self.get_runtime()
        res = ValidateResult.model_validate(
            await systems.card(runtime.rule_id_str, "validate", entity, {"data": data, "tags": tags}, context))
        if res.result is None:  # не разобрать: через силу сохраняется то, что прислали
            return res.ok, res.issues, data, tags
        return res.ok, res.issues, res.result.data, res.result.tags
