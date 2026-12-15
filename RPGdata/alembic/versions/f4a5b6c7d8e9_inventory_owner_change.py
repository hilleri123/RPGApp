"""Правка вложенной части попадает в журнал вместе с целым.

Тело персонажа и НПС показывает вложенные предметы, но в журнал попадал только
контейнер: вкладка «Вещи» молчала до перезагрузки. У персонажа из заявки контейнер
не привязан к сценарию, и тогда в журнал не попадало вообще ничего.
Так же молчали полигоны карты и состав экспозиций: они лежат в своих таблицах,
а показываются внутри локации.

Revision ID: f4a5b6c7d8e9
Revises: e3f4a5b6c7d8
"""

from __future__ import annotations

from typing import Sequence, Union

from alembic import op

revision: str = "f4a5b6c7d8e9"
down_revision: Union[str, None] = "e3f4a5b6c7d8"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None

_LIVE = """
CREATE OR REPLACE FUNCTION inventory_is_live(inv inventory) RETURNS boolean AS $$
  SELECT EXISTS (
    SELECT 1 FROM game_session gs
    WHERE gs.is_active AND (
      inv.scenario_id IN (gs.launched_scenario_id, gs.scenario_id)
      OR EXISTS (
        SELECT 1 FROM character_scenario cs
        WHERE cs.character_id = inv.character_id
          AND cs.scenario_id IN (gs.launched_scenario_id, gs.scenario_id)
      )
      OR EXISTS (
        SELECT 1 FROM npc
        WHERE npc.id = inv.npc_id
          AND npc.scenario_id IN (gs.launched_scenario_id, gs.scenario_id)
      )
    )
  );
$$ LANGUAGE sql STABLE;
"""

# Версия самого контейнера: как bump_object_version, но «идёт ли игра» — и по владельцу.
_BUMP = """
CREATE OR REPLACE FUNCTION bump_inventory_version() RETURNS trigger AS $$
BEGIN
  IF TG_OP = 'INSERT' THEN
    NEW.version := GREATEST(COALESCE(NEW.version, 1), 1);
    NEW.changed_at := COALESCE(NEW.changed_at, now());
    IF NOT inventory_is_live(NEW) THEN
      RETURN NEW;
    END IF;
  ELSE
    IF NOT inventory_is_live(NEW)
       OR (to_jsonb(NEW) - 'version' - 'changed_at')
          IS NOT DISTINCT FROM (to_jsonb(OLD) - 'version' - 'changed_at') THEN
      NEW.version := OLD.version;
      NEW.changed_at := OLD.changed_at;
      RETURN NEW;
    END IF;
    NEW.version := COALESCE(OLD.version, 0) + 1;
    NEW.changed_at := now();
  END IF;
  INSERT INTO object_change(object_type, object_id, version, changed_at, op)
  VALUES ('inventory', NEW.id, NEW.version, NEW.changed_at, 'updated');
  RETURN NEW;
END;
$$ LANGUAGE plpgsql;
"""

_OWNER = """
CREATE OR REPLACE FUNCTION log_inventory_owner_change() RETURNS trigger AS $$
DECLARE
  inv inventory;
BEGIN
  IF TG_OP = 'UPDATE' AND NEW.version IS NOT DISTINCT FROM OLD.version THEN
    RETURN NULL;
  END IF;
  IF TG_OP = 'DELETE' THEN inv := OLD; ELSE inv := NEW; END IF;
  IF NOT inventory_is_live(inv) THEN
    RETURN NULL;
  END IF;
  INSERT INTO object_change(object_type, object_id, version, changed_at, op)
  SELECT 'player_character', pc.id, pc.version, now(), 'updated'
  FROM player_character pc WHERE pc.id = inv.character_id;
  INSERT INTO object_change(object_type, object_id, version, changed_at, op)
  SELECT 'npc', n.id, n.version, now(), 'updated'
  FROM npc n WHERE n.id = inv.npc_id;
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;
"""

# Имя или описание предмета видно и там, где он лежит.
_ITEM = """
CREATE OR REPLACE FUNCTION touch_item_inventories() RETURNS trigger AS $$
BEGIN
  UPDATE inventory SET membership_token = gen_random_uuid()
  WHERE id IN (SELECT inventory_id FROM inventory_item WHERE item_id = NEW.id);
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;
"""

# Полигоны карты и экспозиции — части локации (экспозиции ещё и сюжетного бита).
# Одна транзакция правит их пачкой, в журнал хватит одной строки на локацию.
_PARTS = """
CREATE OR REPLACE FUNCTION log_part_of(kind text, owner uuid) RETURNS void AS $$
DECLARE
  scen uuid;
  ver integer;
BEGIN
  IF owner IS NULL THEN
    RETURN;
  END IF;
  IF kind = 'location' THEN
    SELECT scenario_id, version INTO scen, ver FROM location WHERE id = owner;
  ELSE
    SELECT scenario_id, version INTO scen, ver FROM story_beat WHERE id = owner;
  END IF;
  IF scen IS NULL OR NOT EXISTS (
    SELECT 1 FROM game_session gs
    WHERE gs.is_active AND scen IN (gs.launched_scenario_id, gs.scenario_id)
  ) OR EXISTS (
    SELECT 1 FROM object_change oc
    WHERE oc.object_type = kind AND oc.object_id = owner AND oc.changed_at = now()
  ) THEN
    RETURN;
  END IF;
  INSERT INTO object_change(object_type, object_id, version, changed_at, op)
  VALUES (kind, owner, ver, now(), 'updated');
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION log_polygon_change() RETURNS trigger AS $$
BEGIN
  PERFORM log_part_of('location', COALESCE(NEW.source_location_id, OLD.source_location_id));
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION log_exposure_change() RETURNS trigger AS $$
BEGIN
  PERFORM log_part_of('location', COALESCE(NEW.location_id, OLD.location_id));
  PERFORM log_part_of('story_beat', COALESCE(NEW.story_beat_id, OLD.story_beat_id));
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;

CREATE OR REPLACE FUNCTION log_exposure_link_change() RETURNS trigger AS $$
DECLARE
  se scene_exposure;
BEGIN
  SELECT * INTO se FROM scene_exposure
  WHERE id = COALESCE(NEW.scene_exposure_id, OLD.scene_exposure_id);
  PERFORM log_part_of('location', se.location_id);
  PERFORM log_part_of('story_beat', se.story_beat_id);
  RETURN NULL;
END;
$$ LANGUAGE plpgsql;
"""

_PART_TRIGGERS = (
    ("map_object_polygon", "log_polygon_change"),
    ("scene_exposure", "log_exposure_change"),
    ("scene_exposure_npc", "log_exposure_link_change"),
    ("scene_exposure_item", "log_exposure_link_change"),
    ("scene_exposure_obstacle", "log_exposure_link_change"),
    ("scene_exposure_audio", "log_exposure_link_change"),
    ("scene_exposure_template_npc", "log_exposure_link_change"),
    ("scene_exposure_template_item", "log_exposure_link_change"),
)


def upgrade() -> None:
    for body in (_LIVE, _BUMP, _OWNER, _ITEM):
        op.execute(body)
    op.execute("DROP TRIGGER IF EXISTS inventory_bump_version ON inventory")
    op.execute(
        "CREATE TRIGGER inventory_bump_version BEFORE INSERT OR UPDATE ON inventory "
        "FOR EACH ROW EXECUTE FUNCTION bump_inventory_version()"
    )
    op.execute(
        "CREATE TRIGGER inventory_owner_change AFTER INSERT OR UPDATE OR DELETE ON inventory "
        "FOR EACH ROW EXECUTE FUNCTION log_inventory_owner_change()"
    )
    op.execute(
        "CREATE TRIGGER game_item_touch_inventories AFTER UPDATE ON game_item "
        "FOR EACH ROW WHEN (NEW.version IS DISTINCT FROM OLD.version) "
        "EXECUTE FUNCTION touch_item_inventories()"
    )

    for statement in _PARTS.split("\n\nCREATE"):
        op.execute(statement if statement.lstrip().startswith("CREATE") else "CREATE" + statement)
    for table, function in _PART_TRIGGERS:
        op.execute(
            f"CREATE TRIGGER {table}_part_change AFTER INSERT OR UPDATE OR DELETE ON {table} "
            f"FOR EACH ROW EXECUTE FUNCTION {function}()"
        )


def downgrade() -> None:
    for table, _ in _PART_TRIGGERS:
        op.execute(f"DROP TRIGGER IF EXISTS {table}_part_change ON {table}")
    for function in ("log_polygon_change()", "log_exposure_change()", "log_exposure_link_change()",
                     "log_part_of(text, uuid)"):
        op.execute(f"DROP FUNCTION IF EXISTS {function}")
    op.execute("DROP TRIGGER IF EXISTS game_item_touch_inventories ON game_item")
    op.execute("DROP TRIGGER IF EXISTS inventory_owner_change ON inventory")
    op.execute("DROP TRIGGER IF EXISTS inventory_bump_version ON inventory")
    op.execute(
        "CREATE TRIGGER inventory_bump_version BEFORE INSERT OR UPDATE ON inventory "
        "FOR EACH ROW EXECUTE FUNCTION bump_object_version('inventory')"
    )
    op.execute("DROP FUNCTION IF EXISTS touch_item_inventories()")
    op.execute("DROP FUNCTION IF EXISTS log_inventory_owner_change()")
    op.execute("DROP FUNCTION IF EXISTS bump_inventory_version()")
    op.execute("DROP FUNCTION IF EXISTS inventory_is_live(inventory)")
