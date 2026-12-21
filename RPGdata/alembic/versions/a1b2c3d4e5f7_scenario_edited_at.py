"""Дата последней правки заготовки: по ней список сценариев ставит свежие наверх.

Revision ID: a1b2c3d4e5f7
Revises: f0a1b2c3d4e5
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "a1b2c3d4e5f7"
down_revision: Union[str, None] = "f0a1b2c3d4e5"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    op.add_column("scenario", sa.Column("edited_at", sa.DateTime(timezone=True), nullable=True))
    op.execute("UPDATE scenario SET edited_at = created")


def downgrade() -> None:
    op.drop_column("scenario", "edited_at")
