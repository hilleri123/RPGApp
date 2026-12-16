"""Внешний API мастера: токены, журнал изменений, ответы и ссылки у комментариев.

Revision ID: c7d8e9f0a1b2
Revises: b6c7d8e9f0a1
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "c7d8e9f0a1b2"
down_revision: Union[str, None] = "b6c7d8e9f0a1"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def _moment(name: str, **kw) -> sa.Column:
    return sa.Column(name, sa.DateTime(timezone=True), **kw)


def upgrade() -> None:
    op.create_table(
        "api_token",
        sa.Column("id", sa.Uuid(), primary_key=True),
        sa.Column("user_id", sa.Uuid(), sa.ForeignKey("user.id", ondelete="CASCADE"), nullable=False),
        sa.Column("name", sa.String(), nullable=False),
        sa.Column("token_hash", sa.String(64), nullable=False, unique=True),
        sa.Column("hint", sa.String(), nullable=False),
        sa.Column("scopes", sa.JSON(), nullable=False),
        sa.Column("scenario_ids", sa.JSON(), nullable=True),
        _moment("created_at", nullable=False, server_default=sa.func.now()),
        _moment("expires_at"),
        _moment("last_used_at"),
        _moment("revoked_at"),
    )
    op.create_index("ix_api_token_user_id", "api_token", ["user_id"])

    op.create_table(
        "api_change",
        sa.Column("id", sa.Uuid(), primary_key=True),
        sa.Column("token_id", sa.Uuid(), sa.ForeignKey("api_token.id", ondelete="SET NULL"), nullable=True),
        sa.Column("user_id", sa.Uuid(), sa.ForeignKey("user.id", ondelete="SET NULL"), nullable=True),
        sa.Column("scenario_id", sa.Uuid(), sa.ForeignKey("scenario.id", ondelete="CASCADE"), nullable=False),
        sa.Column("entity_kind", sa.String(), nullable=False),
        sa.Column("entity_id", sa.Uuid(), nullable=False),
        sa.Column("entity_name", sa.String(), nullable=True),
        sa.Column("action", sa.String(), nullable=False),
        sa.Column("before", sa.JSON(), nullable=True),
        sa.Column("after", sa.JSON(), nullable=True),
        _moment("created_at", nullable=False, server_default=sa.func.now()),
    )
    for column in ("token_id", "scenario_id", "created_at"):
        op.create_index(f"ix_api_change_{column}", "api_change", [column])

    # Сайт давно предлагает комментарии к счётчикам и заметкам, а база их не принимала.
    for value in ("counter", "note"):
        op.execute(f"ALTER TYPE todoelementtype ADD VALUE IF NOT EXISTS '{value}'")
    op.add_column("scenario_todo", sa.Column(
        "author_id", sa.Uuid(), sa.ForeignKey("user.id", ondelete="SET NULL"), nullable=True))
    for name in ("page_url", "screenshot_url", "answer"):
        op.add_column("scenario_todo", sa.Column(name, sa.Text(), nullable=True))
    op.add_column("scenario_todo", sa.Column("done_by", sa.String(), nullable=True))

    op.create_table(
        "scenario_todo_link",
        sa.Column("id", sa.Uuid(), primary_key=True),
        sa.Column("todo_id", sa.Uuid(), sa.ForeignKey("scenario_todo.id", ondelete="CASCADE"), nullable=False),
        sa.Column("entity_kind", sa.String(), nullable=False),
        sa.Column("entity_id", sa.Uuid(), nullable=False),
        _moment("created_at", nullable=False, server_default=sa.func.now()),
    )
    op.create_index("ix_scenario_todo_link_todo_id", "scenario_todo_link", ["todo_id"])


def downgrade() -> None:
    op.drop_table("scenario_todo_link")
    for name in ("done_by", "answer", "screenshot_url", "page_url", "author_id"):
        op.drop_column("scenario_todo", name)
    op.drop_table("api_change")
    op.drop_table("api_token")
    # Значения перечисления Postgres убирать не умеет, лишние не мешают.
