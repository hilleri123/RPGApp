"""Кошелёк персонажа и журнал движений валют.

Revision ID: d2e3f4a5b6c7
Revises: c1d2e3f4a5b6
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "d2e3f4a5b6c7"
down_revision: Union[str, None] = "c1d2e3f4a5b6"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    insp = sa.inspect(op.get_bind())
    tables = set(insp.get_table_names())
    if "wallet" not in tables:
        op.create_table(
            "wallet",
            sa.Column("id", sa.Uuid(), primary_key=True),
            sa.Column("character_id", sa.Uuid(), sa.ForeignKey("player_character.id", ondelete="CASCADE"), nullable=False),
            sa.Column("data", sa.JSON(), nullable=False, server_default=sa.text("'{}'::json")),
            sa.Column("version", sa.Integer(), nullable=False, server_default="1"),
            sa.Column("changed_at", sa.DateTime(timezone=True), nullable=False, server_default=sa.func.now()),
            sa.UniqueConstraint("character_id", name="uq_wallet_character"),
        )
    if "wallet_entry" not in tables:
        op.create_table(
            "wallet_entry",
            sa.Column("id", sa.Uuid(), primary_key=True),
            sa.Column("wallet_id", sa.Uuid(), sa.ForeignKey("wallet.id", ondelete="CASCADE"), nullable=False),
            sa.Column("currency_id", sa.String(64), nullable=False),
            sa.Column("amount", sa.BigInteger(), nullable=False),
            sa.Column("kind", sa.String(32), nullable=False),
            sa.Column("reason", sa.String(), nullable=False, server_default=""),
            sa.Column("counterparty_wallet_id", sa.Uuid(), sa.ForeignKey("wallet.id", ondelete="SET NULL"), nullable=True),
            sa.Column("operation_id", sa.Uuid(), nullable=False),
            sa.Column("created_by_user_id", sa.Uuid(), sa.ForeignKey("user.id", ondelete="SET NULL"), nullable=True),
            sa.Column("created_at", sa.DateTime(timezone=True), nullable=False, server_default=sa.func.now()),
        )
        op.create_index("ix_wallet_entry_wallet_id", "wallet_entry", ["wallet_id"])
        op.create_index("ix_wallet_entry_operation_id", "wallet_entry", ["operation_id"])

    # Кошелёк каждому персонажу (как и основной контейнер — у кого есть сценарий или заявка).
    op.execute(
        """
        INSERT INTO wallet (id, character_id, data, version, changed_at)
        SELECT gen_random_uuid(), c.id, '{"balances": {}}'::json, 1, now()
        FROM player_character c
        WHERE (
            EXISTS (SELECT 1 FROM character_scenario cs WHERE cs.character_id = c.id)
            OR EXISTS (SELECT 1 FROM character_application a WHERE a.player_character_id = c.id)
        )
          AND NOT EXISTS (SELECT 1 FROM wallet w WHERE w.character_id = c.id)
        """
    )


def downgrade() -> None:
    op.drop_index("ix_wallet_entry_operation_id", table_name="wallet_entry")
    op.drop_index("ix_wallet_entry_wallet_id", table_name="wallet_entry")
    op.drop_table("wallet_entry")
    op.drop_table("wallet")
