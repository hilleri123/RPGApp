from __future__ import annotations

import uuid
from datetime import datetime, timezone

from sqlalchemy import JSON, BigInteger, Column, DateTime, ForeignKey, Integer, String, UniqueConstraint, Uuid
from sqlalchemy.orm import relationship

from app.infrastructure.database import Base


def _now():
    return datetime.now(timezone.utc)


class Wallet(Base):
    """Кошелёк персонажа: остатки по валютам в data.balances. Один на персонажа."""

    __tablename__ = "wallet"
    __table_args__ = (UniqueConstraint("character_id", name="uq_wallet_character"),)

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    character_id = Column(Uuid, ForeignKey("player_character.id", ondelete="CASCADE"), nullable=False)
    data = Column(JSON, nullable=False, default=lambda: {"balances": {}})
    version = Column(Integer, nullable=False, default=1)
    changed_at = Column(DateTime(timezone=True), nullable=False, default=_now)

    character = relationship("PlayerCharacter", back_populates="wallet")


class WalletEntry(Base):
    """Строка журнала: одна валюта, знак суммы — приход или расход этого кошелька.

    Одна операция (перевод, обмен) пишет несколько строк с общим operation_id.
    """

    __tablename__ = "wallet_entry"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4)
    wallet_id = Column(Uuid, ForeignKey("wallet.id", ondelete="CASCADE"), nullable=False, index=True)
    currency_id = Column(String(64), nullable=False)
    amount = Column(BigInteger, nullable=False)
    kind = Column(String(32), nullable=False)  # adjust | transfer | convert
    reason = Column(String, nullable=False, default="")
    counterparty_wallet_id = Column(Uuid, ForeignKey("wallet.id", ondelete="SET NULL"), nullable=True)
    operation_id = Column(Uuid, nullable=False, index=True)
    created_by_user_id = Column(Uuid, ForeignKey("user.id", ondelete="SET NULL"), nullable=True)
    created_at = Column(DateTime(timezone=True), nullable=False, default=_now)
