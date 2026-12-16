"""Игровое время к записям стола и черновики истории. Сами записи — в сервисе transcript."""

from __future__ import annotations

import uuid
from datetime import datetime, timezone

from sqlalchemy import Column, DateTime, ForeignKey, JSON, String, Text, Uuid

from app.infrastructure.database import Base


def _now() -> datetime:
    return datetime.now(timezone.utc)


class GameTimeMark(Base):
    """Пара «реальное время → игровое» на смене часов сессии."""

    __tablename__ = "game_time_mark"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    session_id = Column(Uuid, ForeignKey("game_session.id", ondelete="CASCADE"), nullable=False, index=True)
    real_at = Column(DateTime(timezone=True), nullable=False, default=_now, index=True)
    game_time = Column(String, nullable=False)


class TableRecap(Base):
    __tablename__ = "table_recap"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    game_session_id = Column(Uuid, ForeignKey("game_session.id", ondelete="CASCADE"), nullable=False, index=True)
    # Заход бота в комнату. Он хранится в transcript, поэтому без внешнего ключа.
    run_id = Column(Uuid, nullable=False, index=True)
    text = Column(Text, nullable=False, default="")
    images = Column(JSON, nullable=False, default=list)
    created_at = Column(DateTime(timezone=True), nullable=False, default=_now)
