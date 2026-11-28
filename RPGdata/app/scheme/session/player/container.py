from typing import Literal, Optional
from uuid import UUID

from ..base_actions import PlayerSessionActionBase


class PlayerMoveToContainer(PlayerSessionActionBase):
    """Игрок перекладывает предмет между своими и общими открытыми контейнерами."""
    msg_type: Literal['move_to_container'] = 'move_to_container'
    item_id: UUID
    to_container_id: UUID
    qty: Optional[int] = None
