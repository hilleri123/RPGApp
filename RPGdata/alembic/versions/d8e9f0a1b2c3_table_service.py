"""Комнатой управляет сервис table: в ядре остаётся только копия записей.

Revision ID: d8e9f0a1b2c3
Revises: c7d8e9f0a1b2
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "d8e9f0a1b2c3"
down_revision: Union[str, None] = "c7d8e9f0a1b2"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None

OLD = {
    "table_session": [
        sa.Column("domain", sa.String(), nullable=False, server_default=""),
        sa.Column("room_code", sa.String(), nullable=False, server_default=""),
        sa.Column("lobby_id", sa.Uuid(), nullable=True),
        sa.Column("preview", sa.Boolean(), nullable=False, server_default=sa.false()),
        sa.Column("password", sa.String(), nullable=True),
        sa.Column("music_enabled", sa.Boolean(), nullable=False, server_default=sa.false()),
        sa.Column("auto_connect", sa.Boolean(), nullable=False, server_default=sa.false()),
        sa.Column("test_requested", sa.Boolean(), nullable=False, server_default=sa.false()),
        sa.Column("test_report", sa.Text(), nullable=True),
    ],
    "table_participant": [
        sa.Column("live_bytes", sa.BigInteger(), nullable=False, server_default="0"),
        sa.Column("live_seconds", sa.Float(), nullable=False, server_default="0"),
    ],
}


def upgrade() -> None:
    op.execute("DELETE FROM table_session WHERE preview OR game_session_id IS NULL")
    # Этих ботов новый сервис не знает: незакрытый заход вечно держал бы итоги игры.
    op.execute("""
        UPDATE table_session t SET left_at = coalesce(left_at, now()), status = CASE WHEN EXISTS (
            SELECT 1 FROM table_segment s WHERE s.table_session_id = t.id AND s.status IN ('pending', 'transcribing')
        ) THEN 'transcribing' ELSE 'ready' END
        WHERE status IN ('joining', 'live', 'lobby', 'stopping', 'idle')
    """)
    op.alter_column("table_session", "game_session_id", existing_type=sa.Uuid(), nullable=False)
    op.drop_index("ix_table_session_lobby_id", table_name="table_session")
    for table, columns in OLD.items():
        for column in columns:
            op.drop_column(table, column.name)


def downgrade() -> None:
    for table, columns in OLD.items():
        for column in columns:
            op.add_column(table, column.copy())
    op.create_index("ix_table_session_lobby_id", "table_session", ["lobby_id"])
    op.alter_column("table_session", "game_session_id", existing_type=sa.Uuid(), nullable=True)
