from __future__ import annotations

import uuid
from datetime import datetime, timezone

from sqlalchemy import JSON, Boolean, Column, DateTime, ForeignKey, Integer, String, UniqueConstraint, Uuid
from sqlalchemy.ext.associationproxy import association_proxy
from sqlalchemy.orm import relationship

from app.infrastructure.database import Base


class Inventory(Base):
    """Контейнер предметов.

    Владелец — персонаж или НПС (ровно один из них) либо никто: тогда это общий
    контейнер сценария, и к нему можно открыть доступ всем игрокам. Предмет лежит
    ровно в одном контейнере; контейнер держит его так же, как раньше владелец.
    У контейнера своя data, её обрабатывает плагин правил.
    """

    __tablename__ = "inventory"

    id = Column(Uuid, primary_key=True, default=uuid.uuid4, index=True)
    # Сценарий общего контейнера; у личного — сценарий, где завели (у персонажа из заявки — нет).
    scenario_id = Column(Uuid, ForeignKey("scenario.id", ondelete="CASCADE"), nullable=True, index=True)
    name = Column(String, nullable=False, default="")
    character_id = Column(Uuid, ForeignKey("player_character.id", ondelete="CASCADE"), nullable=True, index=True)
    npc_id = Column(Uuid, ForeignKey("npc.id", ondelete="CASCADE"), nullable=True, index=True)
    data = Column(JSON, nullable=False, default=dict)
    open_to_players = Column(Boolean, nullable=False, default=False)
    is_default = Column(Boolean, nullable=False, default=False)
    sort_order = Column(Integer, nullable=False, default=0)
    membership_token = Column(Uuid, nullable=False, default=uuid.uuid4)
    version = Column(Integer, nullable=False, default=1)
    changed_at = Column(DateTime(timezone=True), default=lambda: datetime.now(timezone.utc), nullable=False)

    character = relationship("PlayerCharacter", back_populates="containers", lazy="joined")
    npc = relationship("NPC", back_populates="containers", lazy="joined")
    links = relationship(
        "InventoryItem",
        back_populates="inventory",
        cascade="all, delete-orphan",
        order_by="InventoryItem.id",
        lazy="selectin",
    )
    items = association_proxy("links", "item")


class InventoryParticipant(Base):
    __tablename__ = "inventory_participant"
    __table_args__ = (
        UniqueConstraint(
            "inventory_id",
            "participant_type",
            "participant_id",
            name="uq_inventory_participant",
        ),
    )

    id = Column(Uuid, primary_key=True, default=uuid.uuid4, index=True)
    inventory_id = Column(Uuid, ForeignKey("inventory.id", ondelete="CASCADE"), nullable=False, index=True)
    participant_type = Column(String(32), nullable=False)
    participant_id = Column(Uuid, nullable=False, index=True)


class InventoryItem(Base):
    __tablename__ = "inventory_item"
    __table_args__ = (
        UniqueConstraint("item_id", name="uq_inventory_item_item"),
    )

    id = Column(Uuid, primary_key=True, default=uuid.uuid4, index=True)
    inventory_id = Column(Uuid, ForeignKey("inventory.id", ondelete="CASCADE"), nullable=False, index=True)
    item_id = Column(Uuid, ForeignKey("game_item.id", ondelete="CASCADE"), nullable=False)
    qty = Column(Integer, nullable=False, default=1)
    equipped = Column(Boolean, nullable=False, default=False)
    # Ключ стопки: шаблон, из которого сделан предмет (copied_from). Одинаковые
    # предметы одного шаблона лежат одной строкой с количеством.
    stack_key = Column(Uuid, nullable=True, index=True)

    inventory = relationship("Inventory", back_populates="links", lazy="joined")
    item = relationship("GameItem", back_populates="container_link", lazy="selectin")
