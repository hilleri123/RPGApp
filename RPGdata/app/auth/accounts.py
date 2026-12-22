"""Пользователь ядра и его учётная запись в auth.

Имя, email и привязка Telegram хранятся в auth, у ядра — их копия: по ней оно показывает
людей и шлёт уведомления. Роли, группы и картинки есть только в ядре.
"""

from __future__ import annotations

import asyncio
from typing import Any
from uuid import UUID

from fastapi import HTTPException, Response
from sqlalchemy import func, select, update
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.infrastructure.database import AsyncSessionLocal
from app.infrastructure.settings import settings
from app.logger import logger

from .client import auth_client

REFRESH_MAX_AGE = 60 * 60 * 24 * 14
# Кука живёт дольше самого токена: по просроченному ядро понимает, что вход пора продлить.
ACCESS_MAX_AGE = 60 * 60 * 24 * 7


def _cross_site_cookie() -> bool:
    """Веб-апп Telegram открывает игру во встроенном окне чужого сайта: Lax-куку там браузер не хранит.

    SameSite=None без Secure браузер выбрасывает, поэтому так только по HTTPS.
    """
    return bool(settings.cookie_secure)


def _mark_partitioned(response: Response, key: str) -> None:
    """Starlette 0.36 не умеет аргумент partitioned: дописываем его в последний Set-Cookie этой куки.

    Partitioned кладёт куку в банку верхнего сайта. Обычная вкладка и окно Telegram получают
    разные банки, браузер не режет такую куку вместе со сторонними, а чужой сайт
    не видит куку нашего — запросы с него приходят без входа.
    """
    prefix = f"{key}=".encode("latin-1")
    for index in range(len(response.raw_headers) - 1, -1, -1):
        name, value = response.raw_headers[index]
        if name.lower() != b"set-cookie" or not value.startswith(prefix):
            continue
        if b"partitioned" not in value.lower():
            response.raw_headers[index] = (name, value + b"; Partitioned")
        return


def set_cookies(response: Response, session: dict[str, Any]) -> None:
    cross_site = _cross_site_cookie()
    for name, value, age in (
        ("access_token", session["access_token"], ACCESS_MAX_AGE),
        ("refresh_token", session["refresh_token"], REFRESH_MAX_AGE),
    ):
        if cross_site:
            # Старая Lax-кука лежит в другой банке и иначе перекроет новую.
            response.delete_cookie(name, path="/", secure=True, httponly=True, samesite="lax")
        response.set_cookie(
            name, value, httponly=True, secure=settings.cookie_secure,
            samesite="none" if cross_site else "lax", path="/", max_age=age)
        if cross_site:
            _mark_partitioned(response, name)


def clear_cookies(response: Response) -> None:
    cross_site = _cross_site_cookie()
    for name in ("access_token", "refresh_token"):
        response.delete_cookie(name, path="/", secure=settings.cookie_secure, httponly=True, samesite="lax")
        if cross_site:
            response.delete_cookie(name, path="/", secure=True, httponly=True, samesite="none")
            _mark_partitioned(response, name)


async def mirror(db: AsyncSession, account: dict[str, Any], *, photo_url: str | None = None) -> models.User:
    """Записать в ядро то, что известно auth. Нового человека завести с тем же id."""
    user_id = UUID(account["id"])
    user = await db.get(models.User, user_id)
    if user is None:
        user = models.User(id=user_id, img_url=photo_url or None)
        db.add(user)
    values = {"full_name": account["name"], "email": account["email"], "tg": account["username"],
              "telegram_id": account["telegram_id"]}
    if any(getattr(user, k) != v for k, v in values.items()):
        if account["username"]:
            # Имя в Telegram перешло к этому человеку: у прежнего его больше нет.
            await db.execute(
                update(models.User)
                .where(func.lower(models.User.tg) == account["username"].lower(), models.User.id != user_id)
                .values(tg=None))
        for key, value in values.items():
            setattr(user, key, value)
    await db.commit()
    return user


async def push_accounts() -> None:
    """Передать в auth тех, кого там ещё нет: учётные записи раньше жили в ядре.

    Повторяется при каждом запуске и ничего не меняет у тех, кто уже перенесён.
    """
    async with AsyncSessionLocal() as db:
        rows = (await db.execute(select(
            models.User.id, models.User.full_name, models.User.tg, models.User.email,
            models.User.hashed_password, models.User.telegram_id))).all()
    people = [
        {"id": str(r.id), "name": r.full_name or r.tg or "Игрок", "email": r.email, "password_hash": r.hashed_password,
         "telegram_id": r.telegram_id, "username": r.tg}
        for r in rows
    ]
    while True:
        try:
            done = await auth_client.call("POST", "/accounts/import", {"accounts": people})
            logger.info("учётные записи в auth: добавлено %s, пропущено %s", done["added"], done["skipped"])
            return
        except HTTPException as exc:
            logger.warning("auth пока не отвечает: %s", exc.detail)
            await asyncio.sleep(2)
