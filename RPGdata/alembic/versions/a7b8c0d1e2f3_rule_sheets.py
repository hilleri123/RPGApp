"""Карточки объекта по прежним правилам: сценарий сменил систему и может вернуться к старой.

Revision ID: a7b8c0d1e2f3
Revises: f6a7b8c0d1e2
"""
from alembic import op
import sqlalchemy as sa

revision = "a7b8c0d1e2f3"
down_revision = "f6a7b8c0d1e2"
branch_labels = None
depends_on = None

TABLES = ("npc", "game_item", "player_character", "obstacle")


def upgrade() -> None:
    # {"dungeon_world": {…data…}}; NULL — правила у объекта не менялись.
    for table in TABLES:
        op.add_column(table, sa.Column("rule_sheets", sa.JSON(), nullable=True))


def downgrade() -> None:
    for table in TABLES:
        op.drop_column(table, "rule_sheets")
