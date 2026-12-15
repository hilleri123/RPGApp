"""PDF с итогами сыгранной сессии: сборка и рассылка в Telegram."""

import uuid
from datetime import datetime, timezone

from sqlalchemy import Boolean, Column, DateTime, ForeignKey, Integer, String, Text, Uuid, false

from app.infrastructure.database import Base


def _now() -> datetime:
    return datetime.now(timezone.utc)


class GameReport(Base):
    __tablename__ = "game_report"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    game_session_id = Column(
        Uuid, ForeignKey("game_session.id", ondelete="CASCADE"), nullable=False, unique=True, index=True
    )
    # waiting — ждём распознавания речи; recap — ждём пересказ; building; ready — PDF собран;
    # sent; empty; error
    status = Column(String, nullable=False, default="waiting")
    file_path = Column(String, nullable=True)
    error = Column(Text, nullable=True)
    # NULL — пересказа ещё нет. Пишет его помощник, см. services/ai_jobs.py
    recap = Column(Text, nullable=True)
    recap_claimed_at = Column(DateTime(timezone=True), nullable=True)
    recap_attempts = Column(Integer, nullable=False, default=0, server_default="0")
    # Мастер решил не ждать помощника
    skip_ai = Column(Boolean, nullable=False, default=False, server_default=false())
    requested_at = Column(DateTime(timezone=True), nullable=False, default=_now)
    built_at = Column(DateTime(timezone=True), nullable=True)
    sent_at = Column(DateTime(timezone=True), nullable=True)
