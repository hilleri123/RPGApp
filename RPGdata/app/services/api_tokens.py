"""Выпуск и проверка токенов мастера."""

from __future__ import annotations

import hashlib
import secrets
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from uuid import UUID

from fastapi import HTTPException
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth.permissions import PERM_EDIT_PARTIAL, PERM_READ
from app.routes.scenarios.access import require_scenario_access

PREFIX = "rpg_"
SCOPES = ("read", "write", "comments", "launched")
# Чаще не пишем: на каждый запрос ИИ обновлять строку незачем.
SEEN_STEP = timedelta(minutes=1)


def digest(token: str) -> str:
    # Токен — 256 случайных бит, подбирать его бессмысленно: медленный хеш не нужен.
    return hashlib.sha256(token.encode("utf-8")).hexdigest()


def _now() -> datetime:
    return datetime.now(timezone.utc)


async def issue(
    db: AsyncSession,
    *,
    user: models.User,
    name: str,
    scopes: list[str],
    scenario_ids: list[UUID] | None,
    days: int | None,
) -> tuple[models.ApiToken, str]:
    token = PREFIX + secrets.token_urlsafe(32)
    row = models.ApiToken(
        user_id=user.id,
        name=name.strip(),
        token_hash=digest(token),
        hint=token[:10],
        scopes=[s for s in SCOPES if s in scopes],
        scenario_ids=[str(i) for i in scenario_ids] if scenario_ids is not None else None,
        expires_at=_now() + timedelta(days=days) if days else None,
    )
    db.add(row)
    await db.commit()
    return row, token


@dataclass
class Caller:
    """Кто пришёл по токену. Токен не даёт больше прав, чем есть у самого мастера."""

    user: models.User
    token: models.ApiToken

    def need(self, scope: str) -> None:
        if scope not in (self.token.scopes or []):
            raise HTTPException(403, f"У токена нет права «{scope}»")

    def may_see(self, scenario: models.Scenario) -> bool:
        """Токен на заготовку открывает и её запущенные копии, если отмечены запущенные игры."""
        allowed = self.token.scenario_ids
        return allowed is None or str(scenario.id) in allowed or str(scenario.source_scenario_id) in allowed

    async def scenario(self, db: AsyncSession, scenario_id: UUID, *, write: bool = False) -> models.Scenario:
        scenario = await db.get(models.Scenario, scenario_id)
        if scenario is None or not self.may_see(scenario):
            raise HTTPException(404, "Сценарий не найден")
        if scenario.is_session_snapshot:
            if "launched" not in (self.token.scopes or []):
                raise HTTPException(403, "Запущенные игры этому токену не открыты: только заготовка")
            if write and scenario.lifecycle_status == "closed":
                raise HTTPException(403, "Эта игра закрыта, менять её нельзя")
        # Место игрока за чужим столом прав не даёт: API показывает тайны мастера.
        await require_scenario_access(
            db, self.user, scenario, PERM_EDIT_PARTIAL if write else PERM_READ, players=False)
        return scenario


async def resolve(db: AsyncSession, authorization: str | None) -> Caller:
    kind, _, token = (authorization or "").partition(" ")
    token = token.strip()
    denied = HTTPException(401, "Токен не подходит", headers={"WWW-Authenticate": "Bearer"})
    if kind.lower() != "bearer" or not token.startswith(PREFIX):
        raise denied
    row = (await db.execute(
        select(models.ApiToken).where(models.ApiToken.token_hash == digest(token))
    )).scalars().first()
    now = _now()
    if row is None or row.revoked_at is not None or (row.expires_at is not None and row.expires_at <= now):
        raise denied
    user = await db.get(models.User, row.user_id)
    if user is None or not (user.can_be_master or user.is_admin):
        raise denied
    if row.last_used_at is None or now - row.last_used_at > SEEN_STEP:
        row.last_used_at = now
        await db.commit()
    return Caller(user=user, token=row)
