"""Тема оформления сценария: лобби и стол одеваются в неё.

Revision ID: e5f6a7b8c0d1
Revises: d4e5f6a7b8c0
"""
from alembic import op
import sqlalchemy as sa

revision = "e5f6a7b8c0d1"
down_revision = "d4e5f6a7b8c0"
branch_labels = None
depends_on = None


def upgrade() -> None:
    # id темы из клиента (app/lib/themes) или NULL — обычный вид.
    op.add_column("scenario", sa.Column("theme", sa.String(length=32), nullable=True))


def downgrade() -> None:
    op.drop_column("scenario", "theme")
