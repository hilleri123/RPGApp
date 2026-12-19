"""Записи стола и итоги переехали в сервис transcript, прежние таблицы ядра больше не нужны.

Revision ID: f0a1b2c3d4e5
Revises: e9f0a1b2c3d4
"""

from __future__ import annotations

from typing import Sequence, Union

from alembic import op

revision: str = "f0a1b2c3d4e5"
down_revision: Union[str, None] = "e9f0a1b2c3d4"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    # Порядок важен: сначала те, кто ссылается, потом те, на кого.
    for table in ("table_utterance", "table_segment", "table_music_span", "table_participant", "table_session", "game_report"):
        op.drop_table(table)


def downgrade() -> None:
    raise NotImplementedError("Записи живут в сервисе transcript, старые таблицы назад не собрать")
