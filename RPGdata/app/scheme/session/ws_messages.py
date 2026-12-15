from __future__ import annotations

from typing import Any, Literal, Optional
from pydantic import BaseModel, Field, model_serializer

from app.scheme.audio import AudioTrackOut
from app.scheme.location import Location, LocationBase, LocationOut  # если у тебя другой импорт — поправь
from app.scheme.session.audio_queue import AudioPlayerState, AudioQueueEntry
from app.scheme.session.observer import Observer
from app.scheme.session.settings import Settings
from app.scheme.session.timeline import SessionTimeline
from app.scheme.story_beat import StoryBeatOut
from app.scheme.session.inner.scenario import Factory, InnerCharacter, InnerNPC, InnerFreeGameItem, InnerLocation
from app.scheme.notes import Note, Counter
from app.scheme.session.scene import MapOverlay, Scene, SceneInner  # твой файл из сообщения
from app.scheme.session import GameSession
from app.scheme.session.presentation import PresentedEntityView
from app.scheme.seen import PlayerSeenEntry

class WsBase(BaseModel):
    msg_type: str
    role: Literal["master", "player"]


# Чего игрок не получает ни в каком объекте: текст для мастера и контакты людей за столом.
_NOT_FOR_PLAYERS = {"description_for_master": "", "email": None, "telegram_id": None}


def hide_private_fields(body: Any) -> Any:
    """Стирает закрытые поля и у самого объекта, и у вложенных: вещей в сумке персонажа или НПС."""
    if isinstance(body, dict):
        return {
            key: _NOT_FOR_PLAYERS[key] if key in _NOT_FOR_PLAYERS else hide_private_fields(value)
            for key, value in body.items()
        }
    if isinstance(body, list):
        return [hide_private_fields(value) for value in body]
    return body


class PlayerMessage(BaseModel):
    """Пакет игроку: закрытые поля вырезаются на выходе, откуда бы объект ни взялся."""

    @model_serializer(mode="wrap")
    def _without_private_fields(self, handler):
        return hide_private_fields(handler(self))


class SessionUpdateBase(WsBase):
    fields: list[str] = Field(default_factory=list)

    def payload(self) -> dict:
        """Пакет клиенту: только то, что обновилось.

        Пустые значения остальных полей клиент принимал за новые: плеер
        останавливался, а показанный мастером объект закрывался от любой правки.
        """
        keep = {"msg_type", "role", "fields", *self.fields}
        if "audio_queue" in keep:
            keep.add("audio_player")
        # Эти поля клиент берёт и без упоминания в fields.
        keep |= {
            name for name in ("player_seen", "data_revealed_entities", "self_player")
            if getattr(self, name, None) is not None
        }
        return self.model_dump(mode="json", include=keep)


# --- MASTER ---
class MasterSessionInit(WsBase):
    msg_type: Literal["session_init"] = "session_init"
    role: Literal["master"] = "master"

    # init-only:
    locations: list[LocationOut] = Field(default_factory=list)
    story_beats: list[StoryBeatOut] = Field(default_factory=list)  # или InnerStoryBeat, как у тебя называется
    factories: list[Factory] = Field(default_factory=list)

    # always:
    notes: list[Note] = Field(default_factory=list)
    counters: list[Counter] = Field(default_factory=list)
    items: list[InnerFreeGameItem] = Field(default_factory=list)
    characters: list[InnerCharacter] = Field(default_factory=list)
    npcs: list[InnerNPC] = Field(default_factory=list)
    scenes: list[Scene] = Field(default_factory=list)
    map_overlays: list[MapOverlay] = Field(default_factory=list)

    dispatches: list = Field(default_factory=list)
    message_replies: list = Field(default_factory=list)

    # meta (по желанию)
    notifications: list = Field(default_factory=list)
    logs: list = Field(default_factory=list)
    actions: Optional[list] = None
    observers: list[Observer] = Field(default_factory=list)
    players: list = Field(default_factory=list)
    settings: Settings

    audio: list[AudioTrackOut] = Field(default_factory=list)  # ← ДОБАВИТЬ все 
    
    session: GameSession

    timeline: Optional[SessionTimeline] = None

    audio_queue: list[AudioQueueEntry] = Field(default_factory=list)
    audio_player: AudioPlayerState = Field(default_factory=AudioPlayerState)
    presented_entity: Optional[PresentedEntityView] = None
    data_revealed_entities: list[PlayerSeenEntry] = Field(default_factory=list)


class MasterSessionUpdate(SessionUpdateBase):
    msg_type: Literal["session_update"] = "session_update"
    role: Literal["master"] = "master"

    locations: Optional[list[LocationOut]] = None
    story_beats: Optional[list[StoryBeatOut]] = None
    notes: Optional[list[Note]] = None
    counters: Optional[list[Counter]] = None
    items: Optional[list[InnerFreeGameItem]] = None
    characters: Optional[list[InnerCharacter]] = None
    npcs: Optional[list[InnerNPC]] = None
    scenes: Optional[list[Scene]] = None
    map_overlays: Optional[list[MapOverlay]] = None
    players: Optional[list] = None
    dispatches: Optional[list] = None
    message_replies: Optional[list] = None
    observers: list[Observer] = None
    notifications: Optional[list] = None
    logs: Optional[list] = None
    actions: Optional[list] = None
    settings: Optional[Settings] = None

    timeline: Optional[SessionTimeline] = None

    audio_queue: list[AudioQueueEntry] = Field(default_factory=list)
    audio_player: AudioPlayerState = Field(default_factory=AudioPlayerState)
    presented_entity: Optional[PresentedEntityView] = None
    data_revealed_entities: Optional[list[PlayerSeenEntry]] = None


# --- PLAYER ---
class PlayerSessionInit(PlayerMessage, WsBase):
    msg_type: Literal["session_init"] = "session_init"
    role: Literal["player"] = "player"

    locations: list[LocationOut] = Field(default_factory=list)
    characters: list[InnerCharacter] = Field(default_factory=list)
    npcs: list[InnerNPC] = Field(default_factory=list)
    items: list[InnerFreeGameItem] = Field(default_factory=list)
    scenes: list[Scene] = Field(default_factory=list)  # ВАЖНО: denorm
    map_overlays: list[MapOverlay] = Field(default_factory=list)

    dispatches: list = Field(default_factory=list)
    notes: list[Note] = Field(default_factory=list)
    message_replies: list = Field(default_factory=list)

    # meta
    notifications: list = Field(default_factory=list)
    logs: list = Field(default_factory=list)
    actions: Optional[list] = None
    players: list = Field(default_factory=list)
    session: GameSession
    self_player: Optional[dict] = None
    settings: Optional[Settings] = None

    audio_queue: list[AudioQueueEntry] = Field(default_factory=list)
    audio_player: AudioPlayerState = Field(default_factory=AudioPlayerState)
    player_seen: list[PlayerSeenEntry] = Field(default_factory=list)
    presented_entity: Optional[PresentedEntityView] = None


class PlayerSessionUpdate(PlayerMessage, SessionUpdateBase):
    msg_type: Literal["session_update"] = "session_update"
    role: Literal["player"] = "player"

    locations: Optional[list[LocationOut]] = None
    characters: Optional[list[InnerCharacter]] = None
    npcs: Optional[list[InnerNPC]] = None
    items: Optional[list[InnerFreeGameItem]] = None
    scenes: Optional[list[Scene]] = None  # denorm
    map_overlays: Optional[list[MapOverlay]] = None
    dispatches: Optional[list] = None
    notes: Optional[list[Note]] = None
    message_replies: Optional[list] = None
    notifications: Optional[list] = None
    logs: Optional[list] = None
    actions: Optional[list] = None
    settings: Optional[Settings] = None

    audio_queue: list[AudioQueueEntry] = Field(default_factory=list)
    audio_player: AudioPlayerState = Field(default_factory=AudioPlayerState)
    player_seen: Optional[list[PlayerSeenEntry]] = None
    presented_entity: Optional[PresentedEntityView] = None
    self_player: Optional[dict] = None
    players: Optional[list] = None


class ObserverSessionInit(BaseModel):
    msg_type: str = "observer_init"
    session: GameSession
    
    location: list[Location] = Field(default_factory=list)
    characters: list[InnerCharacter] = Field(default_factory=list)
    players: list = Field(default_factory=list)

    locations: list[LocationOut] = Field(default_factory=list)
    scenes: list[Scene] = Field(default_factory=list)

    audio_queue: list[AudioQueueEntry] = Field(default_factory=list)
    audio_player: AudioPlayerState = Field(default_factory=AudioPlayerState)
    presented_entity: Optional[PresentedEntityView] = None


class ObserverSessionUpdate(BaseModel):
    msg_type: str = "observer_update"
    fields: list[str] = Field(default_factory=list)

    location: list[Location] = Field(default_factory=list)

    locations: list[LocationOut] = Field(default_factory=list)
    scenes: list[Scene] = Field(default_factory=list)

    audio_queue: list[AudioQueueEntry] = Field(default_factory=list)
    audio_player: AudioPlayerState = Field(default_factory=AudioPlayerState)
    presented_entity: Optional[PresentedEntityView] = None