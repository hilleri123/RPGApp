"""Тег игры: теги, которые получает всё созданное за столом.

Revision ID: a5b6c7d8e9f0
Revises: f4a5b6c7d8e9
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "a5b6c7d8e9f0"
down_revision: Union[str, None] = "f4a5b6c7d8e9"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    columns = {c["name"] for c in sa.inspect(op.get_bind()).get_columns("game_session")}
    if "default_tags" not in columns:
        op.add_column("game_session", sa.Column("default_tags", sa.JSON(none_as_null=True), nullable=True))


def downgrade() -> None:
    op.drop_column("game_session", "default_tags")
