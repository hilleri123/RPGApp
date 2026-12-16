"""Ручки Telegram-бота: создать лобби с игроками и привязать к нему тему. Больше ему ничего нельзя."""

from __future__ import annotations

from typing import Any, Optional

from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel, Field

from app.auth.tokens import service
from app.services.bot_lobby_service import create_lobby_from_bot, result_to_dict

router = APIRouter(prefix="/bot", tags=["bot"], dependencies=[Depends(service("lobbies"))])


class LobbyIn(BaseModel):
    master_telegram_id: int
    master_username: Optional[str] = None
    lobby_name: str = Field("", max_length=300)
    tg_usernames: list[str] = Field(default_factory=list, max_length=50)
    chat_id: Optional[int] = None
    thread_id: Optional[int] = None


class TopicIn(BaseModel):
    topic_id: int


@router.post("/lobbies")
async def create_lobby(body: LobbyIn) -> dict[str, Any]:
    return result_to_dict(await create_lobby_from_bot(**body.model_dump()))


@router.put("/lobbies/{lobby_id}/topic")
async def set_topic(lobby_id: str, body: TopicIn) -> dict[str, bool]:
    from app.managers.lobby_manager import manager

    if not await manager.set_telegram_topic(lobby_id, body.topic_id):
        raise HTTPException(404, "Лобби не найдено")
    return {"ok": True}
