"""События, которые ещё не ушли в брокер. Пишет и читает `services/outbox.py`."""

from sqlalchemy import BigInteger, Column, Identity, String, Uuid

from app.infrastructure.database import Base


class OutboxEvent(Base):
    __tablename__ = "outbox_event"

    id = Column(BigInteger, Identity(always=True), primary_key=True)
    event = Column(String, nullable=False)
    # Без внешнего ключа: событие об удалённой сессии должно её пережить.
    session_id = Column(Uuid, nullable=False)
