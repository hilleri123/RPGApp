from uuid import UUID
from fastapi import APIRouter, WebSocket, WebSocketDisconnect, WebSocketException, Depends, HTTPException
from pydantic import BaseModel
from sqlalchemy.ext.asyncio import AsyncSession

from app.auth import get_current_user, get_current_user_ws
from app.managers import observer_channels, ChannelKey, session_manager
from app.managers.connection_manager import is_websocket_gone, session_sockets
from app.managers.session import JOURNAL_FIELDS, expand_dependent_fields
from app.managers.session.locks import SessionLockTimeout
from app.infrastructure.database import AsyncSessionLocal
from app import models, scheme
from app.logger import logger
from fastapi import status

# новые ws сообщения
from app.routes._helpers import validate_entity_data
from app.routes.websocket.ws_rpc import SessionWsRpcHandler
from app.services import ws_idempotency
from app.scheme.session.ws_messages import (
    MasterSessionInit, MasterSessionUpdate,
    PlayerSessionInit, PlayerSessionUpdate,
)

router = APIRouter(prefix="/session", tags=["session"])




# Поля WS-апдейтов, которых нет в GameSessionInner (runtime / per-player DB).
_WS_EXTRA_UPDATE_FIELDS = frozenset({
    "player_seen",
    "data_revealed_entities",
    "self_player",
})


def _normalize_fields(fields: list[str]) -> list[str]:
    allowed = set(scheme.GameSessionInner.model_fields.keys()) | _WS_EXTRA_UPDATE_FIELDS
    return [f for f in fields if f in allowed]


def _forbidden_message(session_id, reason: str) -> dict:
    return {"msg_type": "session_forbidden", "session_id": str(session_id), "reason": reason}


async def _player_user_ids(session_m) -> set[str]:
    inner = await session_m.get_inner()
    return {str(p.user.id) for p in (inner.players or []) if getattr(p, "user", None)}


async def _drop_from_session(session_id, user_id, message: dict) -> None:
    """Закрыть все сокеты человека в этой сессии и снять его подписку на изменения.

    Без этого убранный игрок продолжал действовать через открытый сокет
    (роль считается один раз при подключении) и получать object_changes.
    """
    from app.services.change_scheduler import scheduler

    sockets = session_sockets(session_id)
    await sockets.send_json(user_id, message)
    await sockets.disconnect(user_id)
    scheduler.unwatch(session_id, user_id)



@router.websocket("/ws/{session_id}")
async def websocket_endpoint(
    websocket: WebSocket,
    session_id: str,
):

    connection_manager = session_sockets(session_id)
    session_m = await session_manager.ensure_manager(session_id)
    current_user = None
    active_claim: str | None = None
    try:
        await websocket.accept()
        current_user = await get_current_user_ws(websocket)

        logger.debug("session websocket connected!")

        await connection_manager.connect(current_user.id, websocket)

        
        async with AsyncSessionLocal() as db:
            gs = await db.get(models.GameSession, UUID(str(session_id)))
        if gs and not gs.is_active:
            await connection_manager.send_json(
                current_user.id,
                {
                    "msg_type": "session_finished",
                    "session_id": str(session_id),
                },
            )
            await connection_manager.disconnect(current_user.id, websocket)
            return

        if not await session_m.session_exists():
            await connection_manager.send_json(
                current_user.id,
                {
                    "msg_type": "session_not_found",
                    "session_id": str(session_id),
                },
            )
            logger.warning(f"WS close: session not exists {session_id=}, user={current_user.id}")
            await connection_manager.disconnect(current_user.id, websocket)
            # await websocket.close(code=status.WS_1008_POLICY_VIOLATION)
            return

        # роль текущего пользователя
        is_master = await session_m.is_master(current_user)
        is_player = await session_m.is_player(current_user)
        if not (is_master or is_player):
            # Без явного ответа клиент переподключался бы по кругу.
            await websocket.send_json(_forbidden_message(session_id, "not_member"))
            await connection_manager.disconnect(current_user.id, websocket)
            logger.warning(f"WS close: forbidden {session_id=}, user={current_user.id}, {is_master=} {is_player=}")
            # await websocket.close(code=status.WS_1008_POLICY_VIOLATION)
            return

        async def send_init_to_current():
            if is_master:
                msg: MasterSessionInit = await session_m.build_master_init()
                await connection_manager.send_json(current_user.id, msg.model_dump(mode="json"))
            else:
                msg: PlayerSessionInit = await session_m.build_player_init(current_user.id)
                await connection_manager.send_json(current_user.id, msg.model_dump(mode="json"))

        async def broadcast_updates(fields: list[str]):
            # Собрать и отправить — одной очередью на стол: иначе пакет, собранный
            # раньше, но ушедший позже, вернул бы клиентам старое состояние.
            async with session_m.delivery:
                await _broadcast_updates(fields)

        async def _broadcast_updates(fields: list[str]):
            fields = expand_dependent_fields(_normalize_fields(fields))

            master_fields = session_m._filter_fields_for_master(fields)
            player_fields = session_m._filter_fields_for_player(fields)

            # если ничего релевантного — не шлём
            if not master_fields and not player_fields:
                return

            members = await session_m.get_recipients()

            master_msg = None
            player_msg = None

            # собираем payload 1 раз на рассылку, не на каждого пользователя
            if master_fields:
                master_msg = await session_m.build_master_update(master_fields)
                master_payload = master_msg.payload()


            for member in members:
                if player_fields:
                    player_msg = await session_m.build_player_update(member.id, player_fields)
                    player_payload = player_msg.payload()
                try:
                    if master_msg is not None and await session_m.is_master(member):
                        await connection_manager.send_json(member.id, master_payload)
                    elif player_msg is not None and await session_m.is_player(member):
                        await connection_manager.send_json(member.id, player_payload)
                except Exception as e:
                    logger.exception(f"send_json failed to user={getattr(member, 'id', None)}: {e}")


        async def broadcast_observer_updates(fields: list[str]) -> None:
            fields = session_m._filter_fields_for_observer(fields)
            if not fields:
                return

            observers = await session_m.get_observer_recipients()
            if not observers:
                return

            for o in observers:
                code = getattr(o, "code", None)
                if not code:
                    continue

                msg = await session_m.build_observer_update(str(code), fields)
                payload = msg.model_dump(mode="json")  # важно [web:189]
                await observer_channels.broadcast_json(ChannelKey(code=str(code)), payload)



        from app.services.change_scheduler import current_change_cursor, scheduler
        from app.services.visibility_service import rebuild_for_user

        ws_role = "master" if is_master else "player"
        await rebuild_for_user(UUID(str(session_id)), current_user.id, ws_role)
        # Курсор до оболочки: изменения во время GET /visible попадут в object_changes
        # и клиент применит их после снимка.
        change_cursor = await current_change_cursor()

        await send_init_to_current()

        scheduler.watch(
            session_id,
            current_user.id,
            ws_role,
            change_cursor,
            # Сокет за клиентом ядра на Go: зону и журнал ему ведёт Go (sessionchanges.go).
            relayed=websocket.headers.get("x-core-changes") == "go",
        )

        rpc = SessionWsRpcHandler(
            session_m=session_m,
            current_user=current_user,
            is_master=is_master,
            send_json_to_current=lambda payload: connection_manager.send_json(current_user.id, payload),
        )

        # active_claim: claim of the message being processed right now; released if processing fails so
        # that the client's retry after reconnect is not swallowed as a "duplicate".
        async def ack(
            client_msg_id: str | None, *, duplicate: bool = False, ok: bool = True, failed: bool = False,
        ) -> None:
            if not client_msg_id:
                return
            await connection_manager.send_json(
                current_user.id,
                {
                    "msg_type": "action_ack",
                    "client_msg_id": client_msg_id,
                    "duplicate": duplicate,
                    "ok": ok,
                    # Сервер сломался на действии, а не отказал по правилам.
                    "failed": failed,
                },
            )

        async def perform(action) -> tuple[bool, list[str]]:
            """Применить действие. Вызывать только внутри `session_m.writing()`."""
            ok = False
            fields: list[str] = []

            if is_master:
                if isinstance(action, scheme.SetLocationCheck):
                    ok, fields = await session_m.change_polygon_visibility(
                        action.location_id, action.polygon_id, action.is_visible
                    )
                elif isinstance(action, scheme.MakeNPCDead):
                    ok, fields = await session_m.make_npc_dead(action.npc_id, action.is_dead)
                elif isinstance(action, scheme.MoveToScene):
                    ok, fields = await session_m.move_to_scene(action.scene_id, action.npc_id, action.item_id)
                elif isinstance(action, scheme.MoveOutScene):
                    ok, fields = await session_m.move_out_scene(action.scene_id, action.npc_id, action.item_id, action.obstacle_id)
                elif isinstance(action, scheme.ClearSceneSide):
                    ok, fields = await session_m.clear_scene_side(action.scene_id, action.side)
                elif isinstance(action, scheme.AddScene):
                    ok, fields = await session_m.scene_from_location(action.location_id)
                elif isinstance(action, scheme.UpdateSceneData):
                    ok, fields = await session_m.update_scene_data(action.scene_id, action.data)
                elif isinstance(action, scheme.DelScene):
                    ok, fields = await session_m.del_scene(action.scene_id, action.slot)
                elif isinstance(action, scheme.ExpandScene):
                    ok, fields = await session_m.expand_scene(action.scene_id)
                elif isinstance(action, scheme.SetShowParentSceneMap):
                    ok, fields = await session_m.set_show_parent_scene_map(action.scene_id, action.value)
                elif isinstance(action, scheme.SetMergeSubscenes):
                    ok, fields = await session_m.set_merge_subscenes(action.scene_id, action.value)
                elif isinstance(action, scheme.CollapseScene):
                    ok, fields = await session_m.collapse_scene(action.scene_id)
                elif isinstance(action, scheme.SetSceneLocation):
                    ok, fields = await session_m.set_scene_location(action.scene_id, action.location_id)
                elif isinstance(action, scheme.MoveCharacterToScene):
                    ok, fields = await session_m.move_character_to_scene(action.scene_id, action.character_id)
                elif isinstance(action, scheme.SetSceneTime):
                    ok, fields = await session_m.set_scene_time(action.scene_id, action.time)
                elif isinstance(action, scheme.SetSessionTime):
                    ok, fields = await session_m.set_session_time(action.time)
                elif isinstance(action, scheme.MakeElementPublic):
                    ok, fields = await session_m.make_element_public(action.scene_id, action.public, action.npc_id, action.item_id, action.obstacle_id)
                elif isinstance(action, scheme.MasterCreateContainer):
                    ok, fields = await session_m.create_container(
                        current_user,
                        name=action.name,
                        character_id=action.character_id,
                        npc_id=action.npc_id,
                        open_to_players=action.open_to_players,
                    )
                elif isinstance(action, scheme.MasterUpdateContainer):
                    ok, fields = await session_m.update_container(
                        current_user,
                        action.container_id,
                        name=action.name,
                        open_to_players=action.open_to_players,
                        data=action.data,
                    )
                elif isinstance(action, scheme.MasterDeleteContainer):
                    ok, fields = await session_m.delete_container(current_user, action.container_id)
                elif isinstance(action, scheme.MasterMoveToContainer):
                    ok, fields = await session_m.move_to_container(
                        current_user, action.item_id, action.to_container_id, action.qty,
                    )
                elif isinstance(action, scheme.MasterWalletAdjust):
                    ok, fields = await session_m.wallet_adjust(
                        current_user, action.character_id, action.currency, action.amount, action.reason,
                    )
                elif isinstance(action, scheme.MasterWalletTransfer):
                    ok, fields = await session_m.wallet_transfer(
                        current_user, action.to_character_id, action.currency, action.amount, action.reason,
                        from_character_id=action.from_character_id,
                    )
                elif isinstance(action, scheme.MasterWalletConvert):
                    ok, fields = await session_m.wallet_convert(
                        current_user, action.from_currency, action.to_currency, action.amount,
                        character_id=action.character_id,
                    )
                elif isinstance(action, scheme.MasterMoveItem):
                    ok, fields = await session_m.move_item(current_user, action.item_id, action.to_character_id, action.to_npc_id, action.to_location_id)
                elif isinstance(action, scheme.MasterCreateObstacle):
                    ok, fields = await session_m.create_obstacle(current_user, action.scene_id, action.obstacle)
                elif isinstance(action, scheme.MasterUpdateObstacle):
                    ok, fields = await session_m.update_obstacle(current_user, action.scene_id, action.obstacle)
                elif isinstance(action, scheme.MasterReadNotifications):
                    ok, fields = await session_m.read_notifications(current_user, action.notifications_ids)
                elif isinstance(action, scheme.NoteShownAction):
                    ok, fields = await session_m.show_note(current_user, action.note_id, action.characters_ids)
                elif action.msg_type == 'note_create':
                    ok, fields = await session_m.create_note(current_user, action.note)
                elif action.msg_type == 'edit_note':
                    ok, fields = await session_m.edit_note(current_user, action.note_id, action.note)
                elif action.msg_type == 'add_message_reply':
                    ok, fields = await session_m.add_message_reply(current_user, action.note_id, action.text)
                elif action.msg_type == 'edit_message_reply':
                    ok, fields = await session_m.edit_message_reply(current_user, action.reply_id, action.text)
                elif action.msg_type == 'delete_message_reply':
                    ok, fields = await session_m.delete_message_reply(current_user, action.reply_id)
                elif isinstance(action, scheme.RevokeDispatch):
                    ok, fields = await session_m.revoke_dispatch(current_user, action.dispatch_id)
                elif isinstance(action, scheme.EditDispatch):
                    ok, fields = await session_m.edit_dispatch(
                        current_user, action.dispatch_id, action.note
                    )
                elif isinstance(action, scheme.MarkDispatchOpened):
                    ok, fields = await session_m.mark_dispatch_opened(current_user, action.dispatch_id)
                elif isinstance(action, scheme.MasterChangeNoteStatus):
                    ok, fields = await session_m.change_note_status(
                        current_user, action.note_id, action.status
                    )
                elif isinstance(action, scheme.RunSceneAction):
                    ok, fields = await session_m.run_scene_action(
                        current_user=current_user,
                        scene_id=action.scene_id,
                        action_key=action.action_key,
                    )
                elif isinstance(action, scheme.SubmitActionStep):
                    ok, fields = await session_m.submit_action_step(
                        current_user=current_user,
                        action_id=action.action_id,
                        input_data=action.input,
                    )
                elif isinstance(action, scheme.PatchActionStep):
                    ok, fields = await session_m.patch_action_step(
                        current_user=current_user,
                        action_id=action.action_id,
                        input_data=action.input,
                    )
                elif isinstance(action, scheme.CancelSceneAction):
                    ok, fields = await session_m.cancel_action(current_user=current_user, action_id=action.action_id)
                elif isinstance(action, scheme.CreateSceneCanvases):
                    ok, fields = await session_m.create_scene_canvases(
                        action.scene_id, action.location_id, action.all_maps
                    )
                elif isinstance(action, scheme.DeleteSceneCanvas):
                    ok, fields = await session_m.delete_scene_canvas(action.scene_id, action.canvas_id)
                elif isinstance(action, scheme.SetShownCanvas):
                    ok, fields = await session_m.set_shown_canvas(action.scene_id, action.canvas_id)
                elif isinstance(action, scheme.SetPlayerCanvas):
                    ok, fields = await session_m.set_player_canvas(
                        action.scene_id, action.player_id, action.canvas_id
                    )
                elif isinstance(action, scheme.UpdateSceneCanvas):
                    ok, fields = await session_m.update_scene_canvas(
                        action.scene_id,
                        action.canvas_id,
                        tokens=action.tokens,
                        grid_on=action.grid_on,
                        mask_ids=action.mask_ids,
                        name=action.name,
                    )
                elif isinstance(action, scheme.SaveMapOverlay):
                    ok, fields = await session_m.save_map_overlay(action.overlay)
                elif isinstance(action, scheme.DeleteMapOverlay):
                    ok, fields = await session_m.delete_map_overlay(action.overlay_id)
                elif isinstance(action, scheme.MergeMapOverlay):
                    ok, fields = await session_m.merge_map_overlay(action.overlay_id)
                elif isinstance(action, scheme.SetLocationMapGrid):
                    ok, fields = await session_m.set_location_map_grid(action.location_id, action.map_grid)
                elif isinstance(action, scheme.ApplyExposition):
                    ok, fields = await session_m.apply_exposition(current_user, scene_id=action.scene_id, exposition_id=action.exposition_id, from_location_id=action.from_location_id, from_story_beat=action.from_story_beat)
                elif isinstance(action, scheme.MasterToggleLocationHidden):
                    ok, fields = await session_m.toggle_location_hidden(current_user=current_user, location_id=action.location_id, hidden=action.hidden)
                elif isinstance(action, scheme.CreateObserver):
                    ok, fields = await session_m.add_observer(current_user=current_user)
                elif isinstance(action, scheme.UpdateObserver):
                    ok, fields = await session_m.update_observer(current_user=current_user, observer=action.observer)
                elif isinstance(action, scheme.DeleteObserver):
                    ok, fields = await session_m.delete_observer(current_user=current_user, code=action.code)
                elif isinstance(action, scheme.MasterSetSettings):
                    ok, fields = await session_m.set_settings(current_user, settings=action.settings)
                elif isinstance(action, scheme.MasterSetDefaultSettings):
                    ok, fields = await session_m.reset_settings(current_user)
                elif isinstance(action, scheme.CreateFactoryObject):
                    ok, fields = await session_m.create_factory_object(current_user, kind=action.kind, object_id=action.object_id, scene_id=action.scene_id)
                elif isinstance(action, scheme.AudioCommand):
                    ok, fields = await session_m.audio_command(current_user, action.command)
                elif isinstance(action, scheme.AudioCommandPlayEntry):
                    ok, fields = await session_m.audio_command(current_user, "play_entry", action.entry_id)
                elif isinstance(action, scheme.AudioCommandSetVolume):                          # ← NEW
                    ok, fields = await session_m.audio_command(current_user, "set_volume", extra={"volume": action.volume})
                elif isinstance(action, scheme.AudioCommandSyncPosition):                       # ← NEW
                    ok, fields = await session_m.audio_command(current_user, "sync_position", extra={"position_sec": action.position_sec})
                elif isinstance(action, scheme.AudioCommandEnqueueTrack):
                    ok, fields = await session_m.enqueue_audio_track(
                        current_user,
                        action.audio_track_id,
                        play=action.play,
                    )
                elif isinstance(action, scheme.PresentEntity):
                    ok, fields = await session_m.present_entity(
                        current_user,
                        scene_id=action.scene_id,
                        entity_type=action.entity_type,
                        entity_id=action.entity_id,
                        data_access=action.data_access,
                    )
                elif isinstance(action, scheme.GrantEntityDataAccess):
                    ok, fields = await session_m.grant_entity_data_access(
                        current_user,
                        scene_id=action.scene_id,
                        entity_type=action.entity_type,
                        entity_id=action.entity_id,
                    )
                elif isinstance(action, scheme.RevokeEntityDataAccess):
                    ok, fields = await session_m.revoke_entity_data_access(
                        current_user,
                        scene_id=action.scene_id,
                        entity_type=action.entity_type,
                        entity_id=action.entity_id,
                    )
                elif isinstance(action, scheme.DismissPresentedEntity):
                    ok, fields = await session_m.dismiss_presented_entity(current_user)
                elif isinstance(action, scheme.MasterKickPlayer):
                    before = await _player_user_ids(session_m)
                    ok, fields = await session_m.master_kick_player(current_user, action.player_id)
                    if ok:
                        for gone in before - await _player_user_ids(session_m):
                            await _drop_from_session(
                                session_id, UUID(gone), _forbidden_message(session_id, "kicked")
                            )
                elif isinstance(action, scheme.MasterDeselectPlayerCharacter):
                    ok, fields = await session_m.master_deselect_character(current_user, action.player_id)
                elif isinstance(action, scheme.MasterAssignPlayerCharacter):
                    ok, fields = await session_m.master_assign_character(
                        current_user, action.player_id, action.character_id,
                    )
                elif isinstance(action, scheme.MasterSetPlayerColor):
                    ok, fields = await session_m.master_set_player_color(
                        current_user, action.player_id, action.color,
                    )
                else:
                    # неизвестное/неразрешённое действие мастера
                    ok = False

            else:  # player
                if isinstance(action, scheme.PlayerWalletTransfer):
                    ok, fields = await session_m.wallet_transfer(
                        current_user, action.to_character_id, action.currency, action.amount, action.reason,
                    )
                elif isinstance(action, scheme.PlayerWalletConvert):
                    ok, fields = await session_m.wallet_convert(
                        current_user, action.from_currency, action.to_currency, action.amount,
                    )
                elif isinstance(action, scheme.PlayerMoveToContainer):
                    ok, fields = await session_m.move_to_container(
                        current_user, action.item_id, action.to_container_id, action.qty,
                    )
                elif isinstance(action, scheme.PlayerDropItem):
                    ok, fields = await session_m.drop_item(current_user, action.item_id)
                elif isinstance(action, scheme.PlayerTakeItem):
                    ok, fields = await session_m.take_item(current_user, action.item_id)
                elif isinstance(action, scheme.PlayerChangeNoteStatus):
                    ok, fields = await session_m.change_note_status(
                        current_user, action.note_id, action.status
                    )
                elif isinstance(action, scheme.PlayerCreateNote):
                    ok, fields = await session_m.player_create_note(current_user, action.note)
                elif isinstance(action, scheme.PlayerPublishNote):
                    ok, fields = await session_m.show_note(
                        current_user,
                        action.note_id,
                        action.characters_ids,
                        action.include_master,
                    )
                elif action.msg_type == 'edit_note':
                    ok, fields = await session_m.edit_note(current_user, action.note_id, action.note)
                elif action.msg_type == 'add_message_reply':
                    ok, fields = await session_m.add_message_reply(current_user, action.note_id, action.text)
                elif action.msg_type == 'edit_message_reply':
                    ok, fields = await session_m.edit_message_reply(current_user, action.reply_id, action.text)
                elif action.msg_type == 'delete_message_reply':
                    ok, fields = await session_m.delete_message_reply(current_user, action.reply_id)
                elif isinstance(action, scheme.PlayerDispatchNote):
                    ok, fields = await session_m.player_dispatch_note(
                        current_user,
                        action.note,
                        action.character_ids,
                        action.include_master,
                    )
                elif isinstance(action, scheme.PlayerMarkDispatchOpened):
                    ok, fields = await session_m.mark_dispatch_opened(current_user, action.dispatch_id)
                elif isinstance(action, scheme.PlayerEditDispatch):
                    ok, fields = await session_m.edit_dispatch(
                        current_user, action.dispatch_id, action.note
                    )
                elif isinstance(action, scheme.PlayerReadNotifications):
                    ok, fields = await session_m.read_notifications(current_user, action.notifications_ids)
                elif isinstance(action, scheme.PlayerRunSceneAction):
                    ok, fields = await session_m.run_scene_action(
                        current_user=current_user,
                        scene_id=action.scene_id,
                        action_key=action.action_key,
                    )
                elif isinstance(action, scheme.PlayerSubmitActionStep):
                    ok, fields = await session_m.submit_action_step(
                        current_user=current_user,
                        action_id=action.action_id,
                        input_data=action.input,
                    )
                elif isinstance(action, scheme.PlayerPatchActionStep):
                    ok, fields = await session_m.patch_action_step(
                        current_user=current_user,
                        action_id=action.action_id,
                        input_data=action.input,
                    )
                elif isinstance(action, scheme.PlayerCancelSceneAction):
                    ok, fields = await session_m.cancel_action(
                        current_user=current_user,
                        action_id=action.action_id,
                    )
                elif isinstance(action, scheme.PlayerReplaceCharacter):
                    ok, fields = await session_m.replace_character(
                        current_user,
                        new_character_id=action.character_id,
                        application_id=action.application_id,
                    )
                elif isinstance(action, scheme.PlayerSceneCue):
                    speaker = await session_m.scene_cue_speaker(current_user)
                    if not speaker:
                        ok = False
                    else:
                        payload = {"msg_type": "scene_cue", "kind": action.kind, **speaker}
                        for recipient in await session_m.get_recipients():
                            await connection_manager.send_json(recipient.id, payload)
                        ok = True
                        fields = []
                else:
                    ok = False

            return ok, fields

        while True:
            active_claim = None
            raw_data = await websocket.receive_json()

            logger.debug(
                "ws action session=%s user=%s master=%s player=%s msg_type=%s",
                session_id,
                getattr(current_user, "id", None),
                is_master,
                is_player,
                raw_data.get("msg_type"),
            )
            if await rpc.try_handle(raw_data):
                continue

            if raw_data.get("msg_type") == "request_sync":
                # Полный снимок больше не шлём: объекты приходят зоной на старте
                # и дальше только журналом изменений.
                continue

            if raw_data.get("msg_type") == "reload_entities" and is_master:
                fields = _normalize_fields(raw_data.get("fields") or [])
                await session_m.invalidate_entity_cache()
                await broadcast_updates(fields)
                continue

            client_msg_id = ws_idempotency.normalize_client_msg_id(raw_data.pop("client_msg_id", None))

            try:
                action = scheme.SessionActionBase.parse_action(raw_data)
            except ValueError as e:
                # Разрыв тут не лечит: клиент переподключится и пришлёт то же самое.
                logger.warning("ws action not understood session=%s: %s", session_id, e)
                await ack(client_msg_id, ok=False, failed=True)
                continue
            logger.debug("ws parsed msg_type=%s", getattr(action, "msg_type", None))

            if client_msg_id:
                if not await ws_idempotency.claim(session_id, current_user.id, client_msg_id):
                    logger.info(f"duplicate ws action dropped: {client_msg_id=} {raw_data.get('msg_type')=}")
                    await ack(client_msg_id, duplicate=True)
                    continue
                active_claim = client_msg_id

            failed = False
            try:
                async with session_m.writing():
                    ok, fields = await perform(action)
            except SessionLockTimeout:
                logger.warning("ws action refused: session is busy %s", session_id)
                ok, fields, failed = False, [], True
            except Exception as e:
                if is_websocket_gone(e):
                    raise
                # Упавшее действие не рвёт связь: иначе клиент повторял его
                # при каждом переподключении, и вкладка мигала минутами.
                logger.exception("ws action failed session=%s msg_type=%s", session_id, action.msg_type)
                ok, fields, failed = False, [], True

            if ok:
                # Подтверждение шага не ждёт рассылку. Тяжёлые списки уходят
                # шедулером как id. Остальные поля сессии — прежним пакетом.
                # Действие уже применено: сбой рассылки не должен разрешить повтор.
                active_claim = None
                await ack(client_msg_id, ok=ok)
                leftover = [name for name in fields if name not in JOURNAL_FIELDS]
                if leftover:
                    await broadcast_updates(leftover)
                await broadcast_observer_updates(fields)
            elif client_msg_id:
                # Отказ не менял состояние: разрешаем повтор с тем же id.
                await ws_idempotency.release(session_id, current_user.id, client_msg_id)
            active_claim = None
            if not ok:
                await ack(client_msg_id, ok=ok, failed=failed)

    except WebSocketException as e:
        # нет токена / политика / и т.п.
        try:
            await websocket.close(code=e.code)
        except Exception:
            pass
    except WebSocketDisconnect:
        pass
    except RuntimeError as e:
        if not is_websocket_gone(e):
            logger.exception("session websocket error")
            if active_claim:
                await ws_idempotency.release(session_id, current_user.id, active_claim)
            try:
                await websocket.close(code=status.WS_1011_INTERNAL_ERROR)
            except Exception:
                pass
    except Exception:
        logger.exception("session websocket error")
        if active_claim:
            await ws_idempotency.release(session_id, current_user.id, active_claim)
        try:
            await websocket.close(code=status.WS_1011_INTERNAL_ERROR)
        except Exception:
            pass
    finally:
        if current_user is not None:
            from app.services.change_scheduler import scheduler

            await connection_manager.disconnect(current_user.id, websocket)
            # Подписка общая на все вкладки человека в этой сессии (окно сцены,
            # основное окно): снимаем её только вместе с последним сокетом.
            if not connection_manager.is_online(current_user.id):
                scheduler.unwatch(session_id, current_user.id)


@router.get("/{session_id}/objects")
async def get_session_objects(
    session_id: UUID,
    ids: str = "",
    current_user: models.User = Depends(get_current_user),
):
    """Пачка тел по id. Клиент собирает стейт сам, сокет присылает только версии."""
    from app.services.object_bodies import project_objects

    manager = await session_manager.ensure_manager(str(session_id))
    if not await manager.session_exists():
        raise HTTPException(status_code=404, detail="session not found")
    # Зона видимости в Redis переживает кик: без проверки убранный игрок
    # дочитывал бы тела по старой зоне.
    if not await manager.is_master(current_user) and not await manager.is_player(current_user):
        raise HTTPException(status_code=403, detail="not a session member")

    pairs: list[tuple[str, UUID]] = []
    for part in ids.split(","):
        part = part.strip()
        if ":" not in part:
            continue
        object_type, raw_id = part.split(":", 1)
        try:
            pairs.append((object_type, UUID(raw_id)))
        except ValueError:
            continue
    if not pairs:
        return []
    return await project_objects(session_id, current_user, pairs[:80])


@router.get("/{session_id}/visible")
async def get_visible_objects(
    session_id: UUID,
    current_user: models.User = Depends(get_current_user),
):
    """Все тела зоны видимости текущего пользователя. Стартовый снимок, без лимита пачки."""
    from app.services.object_bodies import project_objects
    from app.services.visibility_service import load_visible_keys, rebuild_for_user

    manager = await session_manager.ensure_manager(str(session_id))
    if not await manager.session_exists():
        raise HTTPException(status_code=404, detail="session not found")
    is_master = await manager.is_master(current_user)
    if not is_master and not await manager.is_player(current_user):
        raise HTTPException(status_code=403, detail="not a session member")
    role = "master" if is_master else "player"
    await rebuild_for_user(session_id, current_user.id, role)
    zone = await load_visible_keys(session_id, current_user.id)
    return await project_objects(session_id, current_user, list(zone))


@router.get("", response_model=list[scheme.GameSessionPreview])
@router.get("/", response_model=list[scheme.GameSessionPreview])
async def list_sessions(
    current_user: models.User = Depends(get_current_user)
):
    return await session_manager.list_sessions(current_user)


# GET /{session_id} убран намеренно: он отдавал бы GameSession целиком, без
# ролевой фильтрации полей, которую делают build_master/player_init. Состояние
# сессии клиенты получают только через WebSocket.


@router.delete("/{session_id}")
async def delete_session(
    session_id: str,
    current_user: models.User = Depends(get_current_user)
):
    sm = await session_manager.ensure_manager(session_id)
    if not await sm.session_exists():
        raise HTTPException(status_code=404, detail="session not found")
    if not await sm.is_master(current_user):
        raise HTTPException(status_code=403, detail="only master can delete session")
    await sm.delete_session()
    return {"status": "deleted"}



class FinishSessionPayload(BaseModel):
    forced: bool = False
    close_launched_scenario: bool = False

@router.post("/{session_id}/finish")
async def finish_session(
    session_id: str,
    payload: FinishSessionPayload,
    current_user: models.User = Depends(get_current_user),
):
    sm = await session_manager.ensure_manager(session_id)
    if not await sm.session_exists():
        raise HTTPException(status_code=404, detail="session not found")

    # проверка "только мастер"
    if not await sm.is_master(current_user):
        raise HTTPException(status_code=403, detail="only master can finish session")

    async with sm.writing():
        ok, campaign_finish = await sm.finish_session(
            current_user,
            forced=payload.forced,
            close_launched_scenario=payload.close_launched_scenario,
        )
    if not ok:
        raise HTTPException(status_code=400, detail="cannot finish session")

    # Игроки узнавали о конце сессии только при переподключении и до этого
    # продолжали менять мир запущенного сценария уже между подходами.
    # Мастер завершает сам и дальше идёт по ответу этого запроса.
    finished = {"msg_type": "session_finished", "session_id": str(session_id)}
    sockets = session_sockets(session_id)
    for user_id in list(sockets.active_connections):
        if user_id == current_user.id:
            continue
        await _drop_from_session(session_id, user_id, finished)

    body: dict = {"status": "finished", "forced": payload.forced}
    if campaign_finish:
        body["campaign"] = campaign_finish.model_dump(mode="json")
    return body
