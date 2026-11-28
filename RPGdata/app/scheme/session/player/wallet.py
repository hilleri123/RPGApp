from typing import Literal, Optional
from uuid import UUID

from ..base_actions import PlayerSessionActionBase


class PlayerWalletTransfer(PlayerSessionActionBase):
    """Игрок переводит из кошелька своего персонажа другому персонажу."""
    msg_type: Literal['wallet_transfer'] = 'wallet_transfer'
    to_character_id: UUID
    currency: str
    amount: int
    reason: str = ""


class PlayerWalletConvert(PlayerSessionActionBase):
    msg_type: Literal['wallet_convert'] = 'wallet_convert'
    from_currency: str
    to_currency: str
    amount: int
