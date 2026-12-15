"""Распознавание и пересказ на машине мастера: аренда работы и готовый пересказ.

Revision ID: b6c7d8e9f0a1
Revises: a5b6c7d8e9f0
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "b6c7d8e9f0a1"
down_revision: Union[str, None] = "a5b6c7d8e9f0"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None

COLUMNS = {
    "table_segment": [
        lambda: sa.Column("claimed_at", sa.DateTime(timezone=True), nullable=True),
        lambda: sa.Column("attempts", sa.Integer(), nullable=False, server_default="0"),
    ],
    "game_report": [
        lambda: sa.Column("recap", sa.Text(), nullable=True),
        lambda: sa.Column("recap_claimed_at", sa.DateTime(timezone=True), nullable=True),
        lambda: sa.Column("recap_attempts", sa.Integer(), nullable=False, server_default="0"),
        lambda: sa.Column("skip_ai", sa.Boolean(), nullable=False, server_default=sa.false()),
    ],
}


def upgrade() -> None:
    insp = sa.inspect(op.get_bind())
    for table, columns in COLUMNS.items():
        have = {c["name"] for c in insp.get_columns(table)}
        for make in columns:
            column = make()
            if column.name not in have:
                op.add_column(table, column)


def downgrade() -> None:
    for table, columns in COLUMNS.items():
        for make in columns:
            op.drop_column(table, make().name)
