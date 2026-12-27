"""Пробная игра мастера: чем помечены её копия сценария, сессия и подставные игроки.

Revision ID: f6a7b8c0d1e2
Revises: e5f6a7b8c0d1
"""
from alembic import op
import sqlalchemy as sa

revision = "f6a7b8c0d1e2"
down_revision = "e5f6a7b8c0d1"
branch_labels = None
depends_on = None

DELETED = """
    CREATE OR REPLACE FUNCTION game_session_deleted() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN
        {body}
        RETURN NULL;
    END $$
"""


def upgrade() -> None:
    # Чья это пробная копия и чей подставной игрок. NULL — настоящие.
    for table in ("scenario", "user"):
        op.add_column(table, sa.Column("test_owner_id", sa.Uuid(), nullable=True))
        op.create_foreign_key(f"{table}_test_owner_id_fkey", table, "user", ["test_owner_id"], ["id"])
        op.create_index(f"ix_{table}_test_owner_id", table, ["test_owner_id"],
                        postgresql_where=sa.text("test_owner_id IS NOT NULL"))
    op.add_column("game_session", sa.Column("is_test", sa.Boolean(), nullable=False, server_default=sa.text("false")))
    # Записей и итогов у пробной игры нет: сервису transcript о ней знать незачем.
    op.execute(DELETED.format(body="""IF NOT OLD.is_test THEN
            INSERT INTO outbox_event (event, session_id) VALUES ('session.deleted', OLD.id);
        END IF;"""))


def downgrade() -> None:
    op.execute(DELETED.format(body="INSERT INTO outbox_event (event, session_id) VALUES ('session.deleted', OLD.id);"))
    op.drop_column("game_session", "is_test")
    for table in ("user", "scenario"):
        op.drop_column(table, "test_owner_id")
