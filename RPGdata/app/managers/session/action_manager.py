from __future__ import annotations

import functools
from typing import Any, Iterable, Optional, Tuple
from uuid import UUID, uuid4

from pydantic import BaseModel

from app import models, scheme
from app.logger import logger
from .locks import session_writer
from .scene_manager import SessionSceneManager
from app.infrastructure.database import AsyncSessionLocal
from app.models.session_object import SessionActionRow
from app.rules.client import RulesUnavailable, rules
from app.rules.operations import OperationError, Operations
from app.rules.types import ActionContext, ActionParticipants, ScenePayload, TurnResult
from app.services.action_events import extract_workflow_log_lines, log_event_draft_to_model
from app.scheme import ActionRecord
from app.services.action_cancel_policy import user_may_cancel_action
from app.services.prepared_seeds import fill_prepared_seeds, restore_for_user


def _serialized(method):
    """Один пишущий в список действий за раз (BE-16).

    Список действий читается целиком, меняется в памяти и записывается целиком,
    поэтому параллельные вызовы затирают друг друга. Оборачиваем только
    публичные методы; внутри действия из сокета очередь уже взята, и вложенный
    вызов проходит сразу.
    """

    @functools.wraps(method)
    async def wrapper(self, *args, **kwargs):
        async with session_writer(self._session_key()):
            return await method(self, *args, **kwargs)

    return wrapper


def _dump_json(x: Any) -> Any:
    if isinstance(x, BaseModel):
        return x.model_dump(mode="json")
    if isinstance(x, list):
        return [_dump_json(i) for i in x]
    if isinstance(x, dict):
        return {k: _dump_json(v) for k, v in x.items()}
    return x


class SessionActionManager(SessionSceneManager):
    async def _get_state(self) -> scheme.GameSessionInner:
        return await self.get_inner()

    async def _rules_turn(
        self, inner: scheme.GameSessionInner, kind: str, payload: ActionContext, seen_by: Iterable[UUID] = (),
    ) -> TurnResult:
        """Шаг хода у сервиса правил."""
        body = payload.model_dump(mode="json")
        try:
            answer = await rules.turn(inner.rule_id_str, kind, body)
        except RulesUnavailable as exc:
            # Ход остаётся, каким был: экран покажет причину, шаг можно повторить.
            answer = {
                "ok": False,
                "issues": [{"path": "", "level": "error", "message": exc.detail}],
                "workflow": body.get("workflow") or {"actionKey": payload.actionKey, "stageKey": ""},
                "participantIds": list(seen_by),
            }
        return TurnResult.model_validate(answer)

    async def _commit_turn(
        self, inner: scheme.GameSessionInner, user: models.User, action: ActionRecord, operations: list[dict[str, Any]],
    ) -> None:
        """Операции правил и новое состояние хода — одной транзакцией."""
        from app.services.chronicle import stamp_from_inner
        from app.services.gesture_service import materialize_gestures

        body = await materialize_gestures(action.model_dump(mode="json"), session_id=self.session_id, user_id=None)
        async with AsyncSessionLocal() as db:
            done = Operations(
                db, session_id=UUID(str(self.session_id)), scenario_id=inner.scenario_id, user_id=user.id,
                stamp=stamp_from_inner(inner, action.scene_id))
            await done.apply(operations)
            row = await db.get(SessionActionRow, action.id, with_for_update=True)
            if row is None:
                raise OperationError("Ход уже убран")
            row.body = {**body, "_position": (row.body or {}).get("_position", 0)}
            await db.commit()
        if operations:
            await self.invalidate_entity_cache()
        else:
            # Бросок или выбор ничего на карточках не меняет: сценарий перечитывать незачем,
            # иначе каждый шаг хода ждёт полной загрузки сценария.
            self._mark_visibility_dirty()
        for item_id in done.gone_from_scenes:
            await self.forget_object(item_id)

    # ---------- actions storage (Redis boundary) ----------

    def _list_actions(self, inner: scheme.GameSessionInner) -> list[ActionRecord]:
        raw = getattr(inner, "actions", None) or []
        out: list[ActionRecord] = []
        for x in raw:
            out.append(x if isinstance(x, ActionRecord) else ActionRecord.model_validate(x))
        return out

    async def _save_actions(self, actions: list[ActionRecord]) -> None:
        # единственное место, где превращаем модели в JSON-friendly dict/list
        await self.set_field("actions", [a.model_dump(mode="json") for a in actions])

    def _find_action_index(self, actions: list[ActionRecord], action_id: UUID) -> int:
        for i, a in enumerate(actions):
            if a.id == action_id:
                return i
        return -1

    async def _log_step(
        self, user: models.User, action: ActionRecord, *, prev_status: str, log_events: list[dict[str, Any]],
    ) -> bool:
        """Записать шаг в журнал. Отвечает, было ли что писать."""
        wrote = False
        for draft in log_events:
            log = log_event_draft_to_model(user.id, {"action_id": action.id, "action_key": action.actionKey, **draft})
            if log is None:
                continue
            if getattr(log, "log_type", None) == "roll":
                await self._persist_and_add_roll_log(user, action, log)
            else:
                await self.add_log(log)
            wrote = True

        if action.status == "completed" and prev_status != "completed":
            for line in extract_workflow_log_lines(action.workflow):
                await self.add_log(scheme.LogActionText(
                    user_id=user.id, text=line, action_id=action.id, action_key=action.actionKey, tags=["workflow"]))
                wrote = True
        return wrote

    async def _persist_and_add_roll_log(self, user: models.User, action: ActionRecord, log) -> None:
        from app.services.gesture_service import create_gesture_from_seed
        from app.services.roll_persist import persist_roll_record, sanitize_log_seed

        meta = dict(getattr(log, "meta", None) or {})
        gesture_id = await create_gesture_from_seed(
            getattr(log, "seed", None),
            session_id=self.session_id,
            user_id=user.id,
            reason=str(getattr(log, "title", "") or "") or None,
        )
        if gesture_id is not None:
            try:
                log.gesture_id = gesture_id
            except Exception:
                pass
        await persist_roll_record(
            session_id=self.session_id,
            user_id=user.id,
            title=str(getattr(log, "title", "") or ""),
            dice=list(getattr(log, "dice", None) or []),
            total=getattr(log, "total", None),
            outcome=getattr(log, "outcome", None),
            seed=getattr(log, "seed", None),
            roll_kind=str(getattr(log, "roll_kind", None) or "dice.roll"),
            action_id=getattr(log, "action_id", None) or action.id,
            action_key=getattr(log, "action_key", None) or action.actionKey,
            expression=meta.get("expression") or meta.get("stat_id"),
            system_id=meta.get("system_id"),
            character_id=meta.get("character_id"),
            meta=meta,
        )
        # Keep Redis feed lean — no full PNG data-URLs.
        try:
            log.seed = sanitize_log_seed(getattr(log, "seed", None))
        except Exception:
            pass
        await self.add_log(log)

    # ---------- scene payload ----------

    def _build_scene_payload(
        self,
        inner: scheme.GameSessionInner,
        scene_id: UUID,
    ) -> ScenePayload:
        scenes = list(inner.scenes or [])
        scene = next((s for s in scenes if s.id == scene_id), None)
        if scene is None:
            raise RuntimeError(f"scene not found: {scene_id}")
        return self._scene_payload(inner, scene)


    def _build_action_context(
        self,
        inner: scheme.GameSessionInner,
        *,
        action_key: str,
        scene_id: UUID,
        actor_user_id: UUID,
        participants: ActionParticipants,
        workflow: Optional[dict[str, Any]] = None,
        input_data: Optional[dict[str, Any]] = None,
    ) -> ActionContext:
        return ActionContext(
            **self._build_scene_payload(inner, scene_id).model_dump(),
            actionKey=action_key,
            actorUserId=actor_user_id,
            participants=participants,
            workflow=workflow,
            input=input_data,
        )

    # ---------- public api ----------

    @_serialized
    async def run_scene_action(
        self,
        current_user: models.User,
        scene_id: UUID,
        action_key: str,
    ) -> tuple[bool, list[str]]:
        """Начать ход."""
        inner = await self._get_state()
        if inner.master is None or not any(s.id == scene_id for s in inner.scenes or []):
            return False, []

        participants = ActionParticipants(
            gmUserId=inner.master.id, initiatorUserId=current_user.id, participants=[], placeholders={})
        payload = self._build_action_context(
            inner, action_key=action_key, scene_id=scene_id, actor_user_id=current_user.id, participants=participants)
        result = await self._rules_turn(inner, "start", payload)
        if not result.ok:
            logger.error("workflow.start failed: action_key=%s scene_id=%s issues=%s", action_key, scene_id, result.issues)
            return False, []

        actions = self._list_actions(inner)
        actions.append(ActionRecord(
            id=uuid4(),
            actionKey=action_key,
            tags=result.workflow.tags,
            status=result.workflow.status,
            scene_id=scene_id,
            participants=participants,
            participantIds=result.participantIds,
            workflow=result.workflow.model_dump(),
            can_close=result.can_close,
        ))
        await self._save_actions(actions)
        return True, ["actions"]

    async def _take_prepared_seeds(self, user: models.User, workflow: Any, input_data: dict) -> list[str]:
        wf = workflow if isinstance(workflow, dict) else {}
        return await fill_prepared_seeds(
            session_id=self.session_id,
            user_id=user.id,
            workflow=wf,
            input_data=input_data,
        )

    async def _give_back_prepared_seeds(self, user: models.User, images: list[str]) -> None:
        if not images:
            return
        try:
            await restore_for_user(self.session_id, user.id, images)
        except Exception:
            logger.exception("prepared seed restore failed session=%s", self.session_id)

    async def _ask_rules(
        self, inner: scheme.GameSessionInner, user: models.User, kind: str, action: ActionRecord, input_data: dict[str, Any],
    ) -> tuple[TurnResult, list[str]]:
        """Шаг начатого хода и заготовленные рисунки, которые он забрал."""
        input_data = dict(input_data or {})
        claimed = await self._take_prepared_seeds(user, action.workflow or {}, input_data)
        try:
            payload = self._build_action_context(
                inner, action_key=action.actionKey, scene_id=action.scene_id, actor_user_id=user.id,
                participants=action.participants, workflow=action.workflow or {}, input_data=input_data)
            result = await self._rules_turn(inner, kind, payload, action.participantIds)
        except Exception:
            await self._give_back_prepared_seeds(user, claimed)
            raise
        logger.info(
            "workflow.%s action_id=%s key=%s ok=%s stage=%s issues=%s",
            kind, action.id, action.actionKey, result.ok, result.workflow.stageKey, len(result.issues),
        )
        return result, claimed

    @_serialized
    async def submit_action_step(
        self,
        current_user: models.User,
        action_id: UUID,
        input_data: dict[str, Any],
    ) -> tuple[bool, list[str]]:
        """Сделать шаг хода."""
        inner = await self._get_state()
        actions = self._list_actions(inner)
        idx = self._find_action_index(actions, action_id)
        if idx < 0:
            return False, []

        async def refuse(record: ActionRecord, issues: list[dict[str, Any]]) -> tuple[bool, list[str]]:
            await self._give_back_prepared_seeds(current_user, claimed)
            record.issues = issues
            record.lastError = {"at": "submit", "issues": issues}
            actions[idx] = record
            await self._save_actions(actions)
            return True, ["actions"]

        action = actions[idx]
        prev_status = action.status or ""
        before = action.model_copy(deep=True)
        result, claimed = await self._ask_rules(inner, current_user, "submit", action, input_data)
        action.participantIds = result.participantIds
        if not result.ok:
            return await refuse(action, result.issues)

        action.issues = result.issues
        action.workflow = result.workflow.model_dump()
        action.tags = result.workflow.tags
        action.status = result.workflow.status
        action.can_close = result.can_close
        if result.operations:
            action.sessionPatch = {"operations": len(result.operations)}  # ход уже изменил игру, отменить его нельзя
        try:
            await self._commit_turn(inner, current_user, action, result.operations)
        except OperationError as exc:
            logger.error("rules operation refused action=%s key=%s: %s", action_id, action.actionKey, exc)
            return await refuse(before, [{"path": "", "level": "error", "message": str(exc)}])
        except Exception:
            await self._give_back_prepared_seeds(current_user, claimed)
            raise

        fields = {"actions", "scenes"}
        if result.operations:
            fields |= {"characters", "npcs", "items"}
        try:
            if await self._log_step(current_user, action, prev_status=prev_status, log_events=result.logEvents):
                fields.add("logs")
        except Exception:
            # Ход уже применён. Ошибка заставила бы клиента прислать его ещё раз.
            logger.exception("action log failed action=%s", action_id)

        inner = await self._get_state()
        scene = next((s for s in inner.scenes if s.id == action.scene_id), None)
        if scene is not None:
            await self._recompute_available_actions_for_scene(inner, scene)
            await self._save_scenes(inner.scenes)
        return True, list(fields)

    @_serialized
    async def patch_action_step(
        self,
        current_user: models.User,
        action_id: UUID,
        input_data: dict[str, Any],
    ) -> tuple[bool, list[str]]:
        """Сохранить черновик шага: стадия остаётся той же."""
        inner = await self._get_state()
        actions = self._list_actions(inner)
        idx = self._find_action_index(actions, action_id)
        if idx < 0:
            return False, []

        action = actions[idx]
        result, claimed = await self._ask_rules(inner, current_user, "patch", action, input_data)
        action.participantIds = result.participantIds
        action.issues = result.issues
        if result.ok:
            stage = (action.workflow or {}).get("stageKey") or result.workflow.stageKey
            action.workflow = {**result.workflow.model_dump(), "stageKey": stage}
            action.tags = result.workflow.tags or action.tags
        else:
            await self._give_back_prepared_seeds(current_user, claimed)
            action.lastError = {"at": "patch", "issues": action.issues}
        await self._save_actions(actions)
        if not result.ok or not result.logEvents:
            return True, ["actions"]
        try:
            await self._log_step(current_user, action, prev_status=action.status or "", log_events=result.logEvents)
        except Exception:
            # Бросок уже записан в ход. Ошибка заставила бы клиента прислать его ещё раз.
            logger.exception("action log failed action=%s", action_id)
        return True, ["actions", "logs"]

    @_serialized
    async def cancel_action(
        self,
        current_user: models.User,
        *,
        action_id: UUID,
        reason: Optional[str] = None,
    ) -> Tuple[bool, list[str]]:
        inner = await self._get_state()
        actions = self._list_actions(inner)
        idx = self._find_action_index(actions, action_id)
        if idx < 0:
            return False, []

        action = actions[idx]
        if action.status == "canceled":
            return True, ["actions"]

        master = getattr(inner, "master", None)
        master_id = getattr(master, "id", None) if master is not None else None
        if not user_may_cancel_action(
            user_id=current_user.id,
            master_id=master_id,
            action=action,
        ):
            logger.info(
                "cancel_action denied: user=%s action=%s",
                current_user.id,
                action_id,
            )
            return False, []

        action.status = "canceled"
        if isinstance(action.workflow, dict):
            wf2 = dict(action.workflow)
            wf2["status"] = "canceled"
            action.workflow = wf2

        action.participantIds = []
        action.lastError = {
            "at": "cancel",
            "issues": [{"byUserId": str(current_user.id), "reason": reason or ""}],
        }

        actions[idx] = action
        await self._save_actions(actions)
        return True, ["actions"]
