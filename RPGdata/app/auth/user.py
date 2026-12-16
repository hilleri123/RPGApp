"""Кто делает запрос: человек по кукам входа."""

from __future__ import annotations

from typing import Any

from fastapi import Cookie, Depends, HTTPException, Response, WebSocket, WebSocketException, status
from sqlalchemy.ext.asyncio import AsyncSession

from app.infrastructure.database import AsyncSessionLocal, get_async_session
from app.logger import logger
from app.models.user import User

from .accounts import mirror, set_cookies
from .tokens import renew, user_id_of


async def _by_cookies(
    db: AsyncSession, access_token: str | None, refresh_token: str | None,
) -> tuple[User, dict[str, Any] | None]:
    """Человек и, если короткий токен закончился, его продлённый вход."""
    if access_token:
        try:
            user = await db.get(User, await user_id_of(access_token))
        except HTTPException as exc:
            if exc.status_code != 401 or not refresh_token:
                raise
        else:
            if user is None:
                raise HTTPException(401, "Пользователь не найден")
            return user, None
    if not refresh_token:
        raise HTTPException(401, "Не авторизован")
    # Картинки, музыка и сокет идут мимо клиента, который умеет обновлять вход сам.
    session = await renew(refresh_token)
    return await mirror(db, session["account"]), session


async def get_current_user(
    response: Response,
    access_token: str | None = Cookie(None),
    refresh_token: str | None = Cookie(None),
    db: AsyncSession = Depends(get_async_session),
) -> User:
    user, renewed = await _by_cookies(db, access_token, refresh_token)
    if renewed:
        set_cookies(response, renewed)
    return user


async def get_current_user_ws(
    websocket: WebSocket,
    db: AsyncSession | None = None,
) -> User:
    """Пользователь сокета по cookie рукопожатия.

    Без своей сессии БД открывает короткую: сокет живёт часами, и сессия из
    Depends держала бы транзакцию открытой всё подключение (idle in transaction
    мешает VACUUM всей базы).
    """
    if db is None:
        async with AsyncSessionLocal() as short_db:
            return await get_current_user_ws(websocket, short_db)
    # Сами cookie не логируем: в них токен входа.
    try:
        user, _ = await _by_cookies(
            db, websocket.cookies.get("access_token"), websocket.cookies.get("refresh_token"))
        return user
    except HTTPException as exc:
        logger.warning("сокет без входа: %s", exc.detail)
        raise WebSocketException(code=status.WS_1008_POLICY_VIOLATION) from None
