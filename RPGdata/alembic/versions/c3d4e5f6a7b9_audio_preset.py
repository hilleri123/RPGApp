"""Заготовки трека: кусок от и до, по кругу, громкость. Экспозиция ссылается на заготовку.

Revision ID: c3d4e5f6a7b9
Revises: b2c3d4e5f6a8
"""
from alembic import op
import sqlalchemy as sa

revision = "c3d4e5f6a7b9"
down_revision = "b2c3d4e5f6a8"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "audio_preset",
        sa.Column("id", sa.Uuid(), primary_key=True),
        sa.Column("audio_track_id", sa.Uuid(), sa.ForeignKey("audio_track.id", ondelete="CASCADE"), nullable=False),
        sa.Column("name", sa.String(), nullable=False),
        sa.Column("start_sec", sa.Float(), nullable=False, server_default="0"),
        sa.Column("end_sec", sa.Float(), nullable=True),
        sa.Column("loop", sa.Boolean(), nullable=False, server_default=sa.true()),
        sa.Column("volume", sa.Float(), nullable=False, server_default="1"),
        sa.Column("fade_in", sa.Float(), nullable=False, server_default="0"),
        sa.Column("fade_out", sa.Float(), nullable=False, server_default="0"),
        sa.Column("order_num", sa.Integer(), nullable=False, server_default="0"),
        sa.Column("created_at", sa.DateTime(), nullable=False, server_default=sa.func.now()),
    )
    op.create_index("ix_audio_preset_audio_track_id", "audio_preset", ["audio_track_id"])
    op.add_column(
        "scene_exposure_audio",
        sa.Column("preset_id", sa.Uuid(), sa.ForeignKey("audio_preset.id", ondelete="SET NULL"), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("scene_exposure_audio", "preset_id")
    op.drop_index("ix_audio_preset_audio_track_id", table_name="audio_preset")
    op.drop_table("audio_preset")
