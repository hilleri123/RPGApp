"""Контейнеры предметов: обход для плагинов, права игрока, правило стопки."""

from __future__ import annotations

import uuid
from types import SimpleNamespace

import app.main  # noqa: F401  (resolves circular imports)
from app.managers.session.container_manager import SessionContainerManager
from app.services.inventory_service import _same_stack
from plugins.common.types import CharacterContext, container_items


def test_plugins_read_items_through_containers():
    sword, rope = uuid.uuid4(), uuid.uuid4()
    ch = CharacterContext(
        id=uuid.uuid4(),
        name="Герой",
        containers=[
            {"id": uuid.uuid4(), "name": "Снаряжение", "items": [{"id": sword, "name": "Меч", "qty": 1}]},
            {"id": uuid.uuid4(), "name": "Мешок", "items": [{"id": rope, "name": "Верёвка", "qty": 3}]},
        ],
    )
    items = container_items(ch)
    assert [i.id for i in items] == [sword, rope]
    assert items[1].qty == 3
    assert not hasattr(ch, "items") or "items" not in CharacterContext.model_fields


def _inner(char_id, user_id, scenario_id):
    player = SimpleNamespace(user=SimpleNamespace(id=user_id), character_id=char_id)
    return SimpleNamespace(players=[player], scenario_id=scenario_id, launched_scenario_id=None,
                           master=SimpleNamespace(id=uuid.uuid4()))


def test_player_container_access():
    m = SessionContainerManager(uuid.uuid4())
    user_id, char_id, scenario_id = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
    inner = _inner(char_id, user_id, scenario_id)
    user = SimpleNamespace(id=user_id)

    own = SimpleNamespace(character_id=char_id, npc_id=None, open_to_players=False, scenario_id=None)
    other = SimpleNamespace(character_id=uuid.uuid4(), npc_id=None, open_to_players=False, scenario_id=scenario_id)
    npc = SimpleNamespace(character_id=None, npc_id=uuid.uuid4(), open_to_players=True, scenario_id=scenario_id)
    shared_open = SimpleNamespace(character_id=None, npc_id=None, open_to_players=True, scenario_id=scenario_id)
    shared_closed = SimpleNamespace(character_id=None, npc_id=None, open_to_players=False, scenario_id=scenario_id)
    foreign_open = SimpleNamespace(character_id=None, npc_id=None, open_to_players=True, scenario_id=uuid.uuid4())

    assert m._player_can_use(inner, user, own)
    assert not m._player_can_use(inner, user, other)
    assert not m._player_can_use(inner, user, npc)
    assert m._player_can_use(inner, user, shared_open)
    assert not m._player_can_use(inner, user, shared_closed)
    assert not m._player_can_use(inner, user, foreign_open)


def test_stack_needs_same_template_and_same_data():
    tpl = uuid.uuid4()
    a = SimpleNamespace(copied_from=tpl, name="Стрела", data={"x": 1}, tags=[])
    b = SimpleNamespace(copied_from=tpl, name="Стрела", data={"x": 1}, tags=[])
    changed = SimpleNamespace(copied_from=tpl, name="Стрела", data={"x": 2}, tags=[])
    hand_made = SimpleNamespace(copied_from=None, name="Стрела", data={"x": 1}, tags=[])
    assert _same_stack(a, b)
    assert not _same_stack(a, changed)
    assert not _same_stack(hand_made, hand_made)
