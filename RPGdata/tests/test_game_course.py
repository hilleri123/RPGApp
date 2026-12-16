from __future__ import annotations

from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

import pytest

import app.main  # noqa: F401  (resolves circular imports)
from app.services import game_course as gr

T0 = datetime(2026, 11, 17, 16, 40, tzinfo=timezone.utc)


def at(seconds: float) -> datetime:
    return T0 + timedelta(seconds=seconds)


# ── Лента ───────────────────────────────────────────────────────────────────


def test_timeline_mixes_moves_rolls_and_notes_by_time():
    who = {"u1": ("Жук", "E81111"), "gm": ("Мастер", "4A4A4A")}
    entries = gr.build_timeline(
        log_lines=[
            # Бросок внутри хода — второй раз не показываем, как и подпись к нему.
            {"log_type": "roll", "dt": at(30).isoformat(), "user_id": "u1", "seed": "s1", "dice": [5, 6], "total": 13},
            {"log_type": "action_text", "dt": at(31).isoformat(), "user_id": "u1", "text": "10+ hit: 5+6 = 13", "tags": ["roll"]},
            # Свободный бросок пишется дважды.
            {"log_type": "roll", "dt": at(100).isoformat(), "user_id": "gm", "title": "1d6", "dice": [4], "total": 4},
            {"log_type": "roll", "dt": at(100.4).isoformat(), "user_id": "gm", "title": "Свободный бросок", "dice": [4], "total": 4},
        ],
        actions=[(at(30), "Жук", "E81111", {"title": "Удар в спину", "lines": ["2d6: 5 + 6 = 13"], "roll_seeds": ["s1"]})],
        notes=[(at(150), "Партия входит в лагерь", "вечер")],
        who_of_user=who,
    )
    assert [e.kind for e in entries] == ["action", "roll", "note"]
    assert entries[0].text == "Удар в спину" and entries[0].who == "Жук"
    assert entries[1].lines == ["4 = 4"]
    assert entries[2].game_time == "вечер"


def test_actor_is_the_player_not_the_master():
    body = {"participants": {"gmUserId": "gm", "initiatorUserId": "gm"}, "participantIds": ["gm", "u7"]}
    assert gr.action_actor(body) == "u7"
    assert gr.action_actor({"participants": {"gmUserId": "gm", "initiatorUserId": "gm"}, "participantIds": ["gm"]}) == "gm"


def test_pale_player_colors_are_replaced_for_paper():
    assert gr.color_hex("#ffffff", "1F5F8B") == "1F5F8B"
    assert gr.color_hex("#e81111", "1F5F8B") == "E81111"
    assert gr.color_hex("abc", "000000") == "000000"  # #aabbcc — светлый
    assert gr.color_hex("nonsense", "123456") == "123456"


# ── Получатели ──────────────────────────────────────────────────────────────


class _Rows:
    def __init__(self, rows):
        self._rows = rows

    def scalars(self):
        return self

    def all(self):
        return list(self._rows)


class _Db:
    def __init__(self, players, telegram_ids):
        self.answers = [players, telegram_ids]

    async def execute(self, query):
        return _Rows(self.answers.pop(0))


@pytest.mark.asyncio
async def test_group_chat_wins_over_private_messages():
    gs = SimpleNamespace(id="g", master_id="m", telegram_chat_id=-100500, telegram_thread_id=12)
    assert await gr.recipients(_Db([], []), gs) == {"chat_id": -100500, "thread_id": 12}


@pytest.mark.asyncio
async def test_private_messages_to_master_and_players():
    gs = SimpleNamespace(id="g", master_id="m", telegram_chat_id=None, telegram_thread_id=None)
    assert await gr.recipients(_Db(["p1", None], [222, 111, 111]), gs) == {"telegram_ids": [111, 222]}


# ── Плагин DW ───────────────────────────────────────────────────────────────


def test_dw_move_shows_roll_outcome_text_and_damage():
    from plugins.pbta.dungeon_world.base.backend.plugin import RulesFactory

    factory = RulesFactory()
    action = {
        "actionKey": "perform_move",
        "workflow": {"stageData": {
            "moves": [{"id": "hack_and_slash", "title": "Руби и кромсай", "effect_10_plus": "На 10+: урон и уход.", "effect": "общий"}],
            "stages": {
                "perform_move.declare": {"move_id": "hack_and_slash", "move_ids": ["hack_and_slash"]},
                "perform_move.roll": {"dice": [5, 6], "total": 13, "outcome": "hit_10_plus", "expression": "2d6", "roll_seed": "s1"},
                "perform_move.change_manifest": {"lines": [
                    {"label": "Жук: Урон d8 → [//npc:11111111-1111-1111-1111-111111111111]", "payload": {}},
                    {"label": "Жук: Урон d8 → [//npc:11111111-1111-1111-1111-111111111111]", "payload": {"dice": [6], "total_raw": 6}},
                ]},
            },
        }},
    }
    described = factory.report_action(action, {"11111111-1111-1111-1111-111111111111": "Орк"})
    assert described["title"] == "Руби и кромсай"
    assert described["lines"] == ["2d6: 5 + 6 = 13 — 10+, полный успех", "На 10+: урон и уход.", "Жук: Урон d8 → Орк: 6 = 6"]
    assert described["roll_seeds"] == ["s1"]


def test_grant_xp_resolves_links():
    from plugins.common.report import describe_common_action

    described = describe_common_action(
        {"actionKey": "grant_xp", "workflow": {"stageData": {
            "amount": 3, "characters": [{"id": "a", "name": "Жук"}],
            "comment": "Отравил [//location:22222222-2222-2222-2222-222222222222]",
        }}},
        {"22222222-2222-2222-2222-222222222222": "Лес"},
    )
    assert described == {"title": "Опыт", "lines": ["+3 опыта: Жук", "Отравил Лес"], "roll_seeds": []}
