"""PDF с итогами игры и группа Telegram, откуда создано лобби.

Revision ID: e3f4a5b6c7d8
Revises: d2e3f4a5b6c7
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "e3f4a5b6c7d8"
down_revision: Union[str, None] = "d2e3f4a5b6c7"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    insp = sa.inspect(op.get_bind())
    columns = {c["name"] for c in insp.get_columns("game_session")}
    if "telegram_chat_id" not in columns:
        op.add_column("game_session", sa.Column("telegram_chat_id", sa.BigInteger(), nullable=True))
    if "telegram_thread_id" not in columns:
        op.add_column("game_session", sa.Column("telegram_thread_id", sa.BigInteger(), nullable=True))
    if "game_report" not in set(insp.get_table_names()):
        op.create_table(
            "game_report",
            sa.Column("id", sa.Uuid(), primary_key=True),
            sa.Column(
                "game_session_id",
                sa.Uuid(),
                sa.ForeignKey("game_session.id", ondelete="CASCADE"),
                nullable=False,
            ),
            sa.Column("status", sa.String(), nullable=False, server_default="waiting"),
            sa.Column("file_path", sa.String(), nullable=True),
            sa.Column("error", sa.Text(), nullable=True),
            sa.Column("requested_at", sa.DateTime(timezone=True), nullable=False, server_default=sa.func.now()),
            sa.Column("built_at", sa.DateTime(timezone=True), nullable=True),
            sa.Column("sent_at", sa.DateTime(timezone=True), nullable=True),
        )
        op.create_index("ix_game_report_game_session_id", "game_report", ["game_session_id"], unique=True)


def downgrade() -> None:
    op.drop_index("ix_game_report_game_session_id", table_name="game_report")
    op.drop_table("game_report")
    op.drop_column("game_session", "telegram_thread_id")
    op.drop_column("game_session", "telegram_chat_id")
