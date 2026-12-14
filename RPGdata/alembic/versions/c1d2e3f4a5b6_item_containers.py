"""Контейнеры предметов: владельцем персонажа и НПС становится контейнер.

Сумка `inventory` получает владельца (персонаж или НПС, у общего — никого),
свою data для плагина, доступ всем игрокам и признак основного контейнера.
Строка `inventory_item` — стопка: один предмет и его количество.

Каждому персонажу и НПС заводится основной контейнер «Снаряжение», туда
переносится прежнее владение из `item_ownership`. В `item_ownership`
остаются только вложения предмет-в-предмет.

Revision ID: c1d2e3f4a5b6
Revises: b0c1d2e3f4a5
"""

from __future__ import annotations

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "c1d2e3f4a5b6"
down_revision: Union[str, None] = "b0c1d2e3f4a5"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None

DEFAULT_NAME = "Снаряжение"


def upgrade() -> None:
    bind = op.get_bind()
    insp = sa.inspect(bind)
    inv_cols = {c["name"] for c in insp.get_columns("inventory")}

    if "character_id" not in inv_cols:
        op.add_column("inventory", sa.Column(
            "character_id", sa.Uuid(), sa.ForeignKey("player_character.id", ondelete="CASCADE"), nullable=True,
        ))
        op.create_index("ix_inventory_character_id", "inventory", ["character_id"])
    if "npc_id" not in inv_cols:
        op.add_column("inventory", sa.Column(
            "npc_id", sa.Uuid(), sa.ForeignKey("npc.id", ondelete="CASCADE"), nullable=True,
        ))
        op.create_index("ix_inventory_npc_id", "inventory", ["npc_id"])
    if "data" not in inv_cols:
        op.add_column("inventory", sa.Column("data", sa.JSON(), nullable=False, server_default=sa.text("'{}'::json")))
    if "open_to_players" not in inv_cols:
        op.add_column("inventory", sa.Column("open_to_players", sa.Boolean(), nullable=False, server_default=sa.false()))
    if "is_default" not in inv_cols:
        op.add_column("inventory", sa.Column("is_default", sa.Boolean(), nullable=False, server_default=sa.false()))
    if "sort_order" not in inv_cols:
        op.add_column("inventory", sa.Column("sort_order", sa.Integer(), nullable=False, server_default="0"))

    # Контейнер персонажа следует за персонажем: у персонажа из заявки сценария нет.
    op.alter_column("inventory", "scenario_id", existing_type=sa.Uuid(), nullable=True)

    item_cols = {c["name"] for c in insp.get_columns("inventory_item")}
    if "stack_key" not in item_cols:
        op.add_column("inventory_item", sa.Column("stack_key", sa.Uuid(), nullable=True))
        op.create_index("ix_inventory_item_stack_key", "inventory_item", ["stack_key"])

    # Не больше одного основного контейнера на владельца.
    op.execute(
        "CREATE UNIQUE INDEX IF NOT EXISTS uq_inventory_default_character "
        "ON inventory (character_id) WHERE is_default AND character_id IS NOT NULL"
    )
    op.execute(
        "CREATE UNIQUE INDEX IF NOT EXISTS uq_inventory_default_npc "
        "ON inventory (npc_id) WHERE is_default AND npc_id IS NOT NULL"
    )

    # Прежние теневые сумки с одним участником-владельцем становятся его основным контейнером.
    op.execute(
        """
        UPDATE inventory i SET character_id = p.participant_id, is_default = true
        FROM inventory_participant p
        WHERE p.inventory_id = i.id AND p.participant_type = 'character'
          AND i.character_id IS NULL AND i.npc_id IS NULL
          AND (SELECT count(*) FROM inventory_participant x WHERE x.inventory_id = i.id) = 1
          AND EXISTS (SELECT 1 FROM player_character c WHERE c.id = p.participant_id)
          AND NOT EXISTS (SELECT 1 FROM inventory d WHERE d.character_id = p.participant_id AND d.is_default)
        """
    )
    op.execute(
        """
        UPDATE inventory i SET npc_id = p.participant_id, is_default = true
        FROM inventory_participant p
        WHERE p.inventory_id = i.id AND p.participant_type = 'npc'
          AND i.character_id IS NULL AND i.npc_id IS NULL
          AND (SELECT count(*) FROM inventory_participant x WHERE x.inventory_id = i.id) = 1
          AND EXISTS (SELECT 1 FROM npc n WHERE n.id = p.participant_id)
          AND NOT EXISTS (SELECT 1 FROM inventory d WHERE d.npc_id = p.participant_id AND d.is_default)
        """
    )

    # Основной контейнер всем персонажам сценариев и персонажам заявок, у кого его нет.
    # Сценарий контейнера — первый из character_scenario (у персонажа заявки — пусто).
    # Шаблоны паков (без сценария и без заявки) остаются на прежнем владении.
    op.execute(
        f"""
        INSERT INTO inventory (id, scenario_id, name, membership_token, version, changed_at,
                               character_id, data, open_to_players, is_default, sort_order)
        SELECT gen_random_uuid(),
               (SELECT scenario_id FROM character_scenario WHERE character_id = c.id ORDER BY scenario_id LIMIT 1),
               '{DEFAULT_NAME}', gen_random_uuid(), 1, now(),
               c.id, '{{}}'::json, false, true, 0
        FROM player_character c
        WHERE (
            EXISTS (SELECT 1 FROM character_scenario cs WHERE cs.character_id = c.id)
            OR EXISTS (SELECT 1 FROM character_application a WHERE a.player_character_id = c.id)
        )
          AND NOT EXISTS (SELECT 1 FROM inventory d WHERE d.character_id = c.id AND d.is_default)
        """
    )
    op.execute(
        f"""
        INSERT INTO inventory (id, scenario_id, name, membership_token, version, changed_at,
                               npc_id, data, open_to_players, is_default, sort_order)
        SELECT gen_random_uuid(), n.scenario_id, '{DEFAULT_NAME}', gen_random_uuid(), 1, now(),
               n.id, '{{}}'::json, false, true, 0
        FROM npc n
        WHERE n.scenario_id IS NOT NULL
          AND NOT EXISTS (SELECT 1 FROM inventory d WHERE d.npc_id = n.id AND d.is_default)
        """
    )

    # Владение персонажем или НПС → стопка в его основном контейнере.
    op.execute(
        """
        INSERT INTO inventory_item (id, inventory_id, item_id, qty, equipped, stack_key)
        SELECT gen_random_uuid(), d.id, o.item_id, COALESCE(o.qty, 1), COALESCE(o.equipped, false), g.copied_from
        FROM item_ownership o
        JOIN inventory d ON d.is_default AND (
            (o.character_id IS NOT NULL AND d.character_id = o.character_id)
            OR (o.npc_id IS NOT NULL AND d.npc_id = o.npc_id)
        )
        JOIN game_item g ON g.id = o.item_id
        ON CONFLICT (item_id) DO UPDATE
            SET inventory_id = EXCLUDED.inventory_id, qty = EXCLUDED.qty,
                equipped = EXCLUDED.equipped, stack_key = EXCLUDED.stack_key
        """
    )
    op.execute(
        """
        DELETE FROM item_ownership o
        WHERE (o.character_id IS NOT NULL OR o.npc_id IS NOT NULL)
          AND EXISTS (SELECT 1 FROM inventory_item ii WHERE ii.item_id = o.item_id)
        """
    )
    op.execute("UPDATE inventory_item ii SET stack_key = g.copied_from FROM game_item g "
               "WHERE g.id = ii.item_id AND ii.stack_key IS NULL")
    # Теневые сумки, которые не стали ничьим контейнером (их участник — шаблон пака
    # или уже есть основной), пустые и безымянные: иначе они висят «общими» в сценарии.
    op.execute(
        """
        DELETE FROM inventory i
        WHERE i.character_id IS NULL AND i.npc_id IS NULL AND i.name = ''
          AND NOT EXISTS (SELECT 1 FROM inventory_item ii WHERE ii.inventory_id = i.id)
        """
    )


def downgrade() -> None:
    # Предметы основных и личных контейнеров снова принадлежат владельцу контейнера.
    op.execute(
        """
        INSERT INTO item_ownership (id, item_id, character_id, npc_id, qty, equipped)
        SELECT gen_random_uuid(), ii.item_id, i.character_id, i.npc_id, ii.qty, ii.equipped
        FROM inventory_item ii
        JOIN inventory i ON i.id = ii.inventory_id
        WHERE (i.character_id IS NOT NULL OR i.npc_id IS NOT NULL)
          AND NOT EXISTS (SELECT 1 FROM item_ownership o WHERE o.item_id = ii.item_id)
        """
    )
    # Контейнеры, которые завела эта миграция или код после неё (с владельцем и без
    # прежних участников), а также общие без участников, — удаляются: без колонок
    # владельца они превратились бы в бесхозные сумки.
    op.execute(
        """
        DELETE FROM inventory i
        WHERE NOT EXISTS (SELECT 1 FROM inventory_participant p WHERE p.inventory_id = i.id)
        """
    )
    op.execute("DELETE FROM inventory WHERE scenario_id IS NULL")
    op.alter_column("inventory", "scenario_id", existing_type=sa.Uuid(), nullable=False)
    op.execute("DROP INDEX IF EXISTS uq_inventory_default_character")
    op.execute("DROP INDEX IF EXISTS uq_inventory_default_npc")
    op.drop_index("ix_inventory_item_stack_key", table_name="inventory_item")
    op.drop_column("inventory_item", "stack_key")
    for col in ("sort_order", "is_default", "open_to_players", "data"):
        op.drop_column("inventory", col)
    op.drop_index("ix_inventory_npc_id", table_name="inventory")
    op.drop_column("inventory", "npc_id")
    op.drop_index("ix_inventory_character_id", table_name="inventory")
    op.drop_column("inventory", "character_id")
