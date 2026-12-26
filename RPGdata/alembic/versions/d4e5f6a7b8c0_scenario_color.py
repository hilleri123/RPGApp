"""Цвет сценария: подсветка в списках, чтобы сценарии различались с одного взгляда.

Revision ID: d4e5f6a7b8c0
Revises: c3d4e5f6a7b9
"""
from alembic import op
import sqlalchemy as sa

revision = "d4e5f6a7b8c0"
down_revision = "c3d4e5f6a7b9"
branch_labels = None
depends_on = None


def upgrade() -> None:
    # #rrggbb или NULL — без цвета.
    op.add_column("scenario", sa.Column("color", sa.String(length=7), nullable=True))


def downgrade() -> None:
    op.drop_column("scenario", "color")
