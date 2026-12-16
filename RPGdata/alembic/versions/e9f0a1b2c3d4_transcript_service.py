"""Записи стола и итоги игры ведёт сервис transcript, ядро шлёт ему события.

Старые таблицы (table_session и соседние, game_report) остаются: из них сервис заберёт
данные при первом запуске. Их удалит отдельная миграция, когда перейдут все серверы.

Revision ID: e9f0a1b2c3d4
Revises: d8e9f0a1b2c3
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "e9f0a1b2c3d4"
down_revision: Union[str, None] = "d8e9f0a1b2c3"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    op.create_table(
        "outbox_event",
        sa.Column("id", sa.BigInteger(), sa.Identity(always=True), primary_key=True),
        sa.Column("event", sa.String(), nullable=False),
        sa.Column("session_id", sa.Uuid(), nullable=False),
    )
    # Сессии удаляются и каскадом, вместе со сценарием: код об этом не узнаёт, а база знает всегда.
    op.execute("""
        CREATE FUNCTION game_session_deleted() RETURNS trigger LANGUAGE plpgsql AS $$
        BEGIN
            INSERT INTO outbox_event (event, session_id) VALUES ('session.deleted', OLD.id);
            RETURN NULL;
        END $$
    """)
    op.execute("""
        CREATE TRIGGER game_session_deleted AFTER DELETE ON game_session
        FOR EACH ROW EXECUTE FUNCTION game_session_deleted()
    """)

    op.add_column("table_recap", sa.Column("game_session_id", sa.Uuid(), nullable=True))
    op.execute("""
        UPDATE table_recap SET game_session_id = t.game_session_id
        FROM table_session t WHERE t.id = table_recap.table_session_id
    """)
    op.alter_column("table_recap", "game_session_id", nullable=False)
    op.create_foreign_key(
        "table_recap_game_session_id_fkey", "table_recap", "game_session", ["game_session_id"], ["id"], ondelete="CASCADE")
    op.create_index("ix_table_recap_game_session_id", "table_recap", ["game_session_id"])
    op.drop_constraint("table_recap_table_session_id_fkey", "table_recap", type_="foreignkey")
    op.alter_column("table_recap", "table_session_id", new_column_name="run_id")
    op.execute("ALTER INDEX ix_table_recap_table_session_id RENAME TO ix_table_recap_run_id")


def downgrade() -> None:
    op.execute("ALTER INDEX ix_table_recap_run_id RENAME TO ix_table_recap_table_session_id")
    op.alter_column("table_recap", "run_id", new_column_name="table_session_id")
    op.execute("DELETE FROM table_recap WHERE table_session_id NOT IN (SELECT id FROM table_session)")
    op.create_foreign_key(
        "table_recap_table_session_id_fkey", "table_recap", "table_session", ["table_session_id"], ["id"], ondelete="CASCADE")
    op.drop_column("table_recap", "game_session_id")
    op.execute("DROP TRIGGER game_session_deleted ON game_session")
    op.execute("DROP FUNCTION game_session_deleted")
    op.drop_table("outbox_event")
