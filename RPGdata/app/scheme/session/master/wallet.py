from typing import Literal, Optional
from uuid import UUID

from ..base_actions import MasterSessionActionBase


class MasterWalletAdjust(MasterSessionActionBase):
    """Начислить (amount > 0) или списать (amount < 0) валюту персонажу."""
    msg_type: Literal['wallet_adjust'] = 'wallet_adjust'
    character_id: UUID
    currency: str
    amount: int
    reason: str = ""


class MasterWalletTransfer(MasterSessionActionBase):
    msg_type: Literal['wallet_transfer'] = 'wallet_transfer'
    from_character_id: UUID
    to_character_id: UUID
    currency: str
    amount: int
    reason: str = ""


class MasterWalletConvert(MasterSessionActionBase):
    msg_type: Literal['wallet_convert'] = 'wallet_convert'
    character_id: UUID
    from_currency: str
    to_currency: str
    amount: int
