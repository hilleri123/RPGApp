"""Токены мастера для внешнего API и журнал того, что по ним изменили."""

from __future__ import annotations

import uuid
from datetime import datetime, timezone

from sqlalchemy import JSON, Column, DateTime, ForeignKey, String, Uuid

from app.infrastructure.database import Base


def _now() -> datetime:
    return datetime.now(timezone.utc)


class ApiToken(Base):
    """Сам токен не хранится — только хеш. Начало токена нужно, чтобы узнать его в списке."""

    __tablename__ = "api_token"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    user_id = Column(Uuid, ForeignKey("user.id", ondelete="CASCADE"), nullable=False, index=True)
    name = Column(String, nullable=False)
    token_hash = Column(String(64), nullable=False, unique=True)
    hint = Column(String, nullable=False)
    scopes = Column(JSON, nullable=False, default=list)  # read | write | comments | launched
    scenario_ids = Column(JSON, nullable=True)  # None — все сценарии владельца
    created_at = Column(DateTime(timezone=True), nullable=False, default=_now)
    expires_at = Column(DateTime(timezone=True), nullable=True)
    last_used_at = Column(DateTime(timezone=True), nullable=True)
    revoked_at = Column(DateTime(timezone=True), nullable=True)


class ApiChange(Base):
    """Что сделано по токену. before — прежние значения изменённых полей."""

    __tablename__ = "api_change"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    token_id = Column(Uuid, ForeignKey("api_token.id", ondelete="SET NULL"), nullable=True, index=True)
    user_id = Column(Uuid, ForeignKey("user.id", ondelete="SET NULL"), nullable=True)
    scenario_id = Column(Uuid, ForeignKey("scenario.id", ondelete="CASCADE"), nullable=False, index=True)
    entity_kind = Column(String, nullable=False)
    entity_id = Column(Uuid, nullable=False)
    entity_name = Column(String, nullable=True)
    action = Column(String, nullable=False)  # create | update | image | comment_done | ...
    before = Column(JSON, nullable=True)
    after = Column(JSON, nullable=True)
    created_at = Column(DateTime(timezone=True), nullable=False, default=_now, index=True)
