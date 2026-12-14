from typing import Any, Literal, Optional
from uuid import UUID

from ..base_actions import MasterSessionActionBase


class MasterCreateContainer(MasterSessionActionBase):
    """Новый контейнер: персонажа, НПС или общий (без владельца)."""
    msg_type: Literal['create_container'] = 'create_container'
    name: str = ""
    character_id: Optional[UUID] = None
    npc_id: Optional[UUID] = None
    open_to_players: bool = False


class MasterUpdateContainer(MasterSessionActionBase):
    msg_type: Literal['update_container'] = 'update_container'
    container_id: UUID
    name: Optional[str] = None
    open_to_players: Optional[bool] = None
    data: Optional[dict[str, Any]] = None


class MasterDeleteContainer(MasterSessionActionBase):
    msg_type: Literal['delete_container'] = 'delete_container'
    container_id: UUID


class MasterMoveToContainer(MasterSessionActionBase):
    """Переложить предмет (или часть стопки) в контейнер."""
    msg_type: Literal['move_to_container'] = 'move_to_container'
    item_id: UUID
    to_container_id: UUID
    qty: Optional[int] = None
