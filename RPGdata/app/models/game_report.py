"""PDF с итогами сыгранной сессии: сборка и рассылка в Telegram."""

import uuid
from datetime import datetime, timezone

from sqlalchemy import Column, DateTime, ForeignKey, String, Text, Uuid

from app.infrastructure.database import Base


def _now() -> datetime:
    return datetime.now(timezone.utc)


class GameReport(Base):
    __tablename__ = "game_report"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    game_session_id = Column(
        Uuid, ForeignKey("game_session.id", ondelete="CASCADE"), nullable=False, unique=True, index=True
    )
    # waiting — ждём распознавания речи; building; ready — PDF собран; sent; error
    status = Column(String, nullable=False, default="waiting")
    file_path = Column(String, nullable=True)
    error = Column(Text, nullable=True)
    requested_at = Column(DateTime(timezone=True), nullable=False, default=_now)
    built_at = Column(DateTime(timezone=True), nullable=True)
    sent_at = Column(DateTime(timezone=True), nullable=True)
