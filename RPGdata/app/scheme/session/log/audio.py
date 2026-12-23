from typing import Literal, Optional
from uuid import UUID

from ..base_log import LogMsgBase


class LogAudio(LogMsgBase):
    """Что играло: пишет ядро на Go (sessionaudio.go), видит только мастер."""
    log_type: Literal['audio'] = 'audio'
    event: Literal['play', 'pause', 'stop', 'seek']
    entry_id: UUID
    audio_track_id: Optional[UUID] = None
    track_name: str = ""
    preset_id: Optional[UUID] = None
    preset_name: Optional[str] = None
    position_sec: float = 0.0
