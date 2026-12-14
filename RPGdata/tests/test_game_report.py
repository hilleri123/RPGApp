from __future__ import annotations

from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

import pytest

import app.main  # noqa: F401  (resolves circular imports)
from app.services import gigachat, table_asr
from app.services import game_report as gr

T0 = datetime(2026, 11, 17, 16, 40, tzinfo=timezone.utc)


def at(seconds: float) -> datetime:
    return T0 + timedelta(seconds=seconds)


# ── GigaChat ────────────────────────────────────────────────────────────────


def test_phrases_from_clean_json():
    answer = '[{"start": 1.5, "end": 3, "text": "Я бью орка"}, {"start": 4, "end": 6.2, "text": "  "}]'
    phrases = gigachat.parse_phrases(answer, 180_000)
    assert [(p.text, p.start_ms, p.end_ms) for p in phrases] == [("Я бью орка", 1500, 3000)]


def test_phrases_survive_text_around_json_and_clamp_time():
    answer = 'Вот расшифровка:\n```json\n[{"start": 170, "end": 999, "text": "Бегите!"}]\n```'
    (phrase,) = gigachat.parse_phrases(answer, 180_000)
    assert phrase.text == "Бегите!" and phrase.start_ms == 170_000 and phrase.end_ms == 180_000


def test_plain_text_answer_becomes_one_phrase_for_the_chunk():
    (phrase,) = gigachat.parse_phrases("Я открываю дверь.", 90_000)
    assert (phrase.text, phrase.start_ms, phrase.end_ms) == ("Я открываю дверь.", 0, 90_000)
    assert gigachat.parse_phrases("[]", 90_000) == []
    assert gigachat.parse_phrases("", 90_000) == []


def test_asr_provider_choice(monkeypatch):
    monkeypatch.delenv("TABLE_ASR_PROVIDER", raising=False)
    monkeypatch.delenv("GIGACHAT_AUTH_KEY", raising=False)
    assert table_asr.provider() == "speechkit"
    monkeypatch.setenv("GIGACHAT_AUTH_KEY", "key")
    assert table_asr.provider() == "gigachat"
    monkeypatch.setenv("TABLE_ASR_PROVIDER", "speechkit")
    assert table_asr.provider() == "speechkit"


def test_without_key_nothing_is_invented(monkeypatch, tmp_path):
    monkeypatch.delenv("GIGACHAT_AUTH_KEY", raising=False)
    path = tmp_path / "a.ogg"
    path.write_bytes(b"OggS")
    with pytest.raises(gigachat.GigaChatError):
        gigachat.transcribe_file(path, 1000)


# ── Лента ───────────────────────────────────────────────────────────────────


def test_timeline_mixes_speech_moves_and_rolls_by_time():
    who = {"u1": ("Жук", "E81111"), "gm": ("Мастер", "4A4A4A")}
    entries = gr.build_timeline(
        utterances=[
            (at(0), "Жук", "Я крадусь за спину орку.", None, "E81111"),
            (at(20), "Жук", "И бью.", None, "E81111"),
            (at(200), "Жук", "Получилось?", None, "E81111"),
        ],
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
    assert [e.kind for e in entries] == ["speech", "action", "roll", "note", "speech"]
    assert entries[0].text == "Я крадусь за спину орку. И бью."
    assert entries[1].text == "Удар в спину" and entries[1].who == "Жук"
    assert entries[2].lines == ["4 = 4"]
    assert entries[3].game_time == "вечер"


def test_speech_is_not_glued_across_a_move():
    entries = gr.build_timeline(
        utterances=[(at(0), "Жук", "Раз.", None, ""), (at(10), "Жук", "Два.", None, "")],
        log_lines=[],
        actions=[(at(5), "Жук", "", {"title": "Ход", "lines": [], "roll_seeds": []})],
        notes=[],
        who_of_user={},
    )
    assert [e.kind for e in entries] == ["speech", "action", "speech"]


def test_actor_is_the_player_not_the_master():
    body = {"participants": {"gmUserId": "gm", "initiatorUserId": "gm"}, "participantIds": ["gm", "u7"]}
    assert gr.action_actor(body) == "u7"
    assert gr.action_actor({"participants": {"gmUserId": "gm", "initiatorUserId": "gm"}, "participantIds": ["gm"]}) == "gm"


def test_pale_player_colors_are_replaced_for_paper():
    assert gr.color_hex("#ffffff", "1F5F8B") == "1F5F8B"
    assert gr.color_hex("#e81111", "1F5F8B") == "E81111"
    assert gr.color_hex("abc", "000000") == "000000"  # #aabbcc — светлый
    assert gr.color_hex("nonsense", "123456") == "123456"


# ── LaTeX ───────────────────────────────────────────────────────────────────


def test_tex_escapes_specials_and_drops_emoji():
    assert gr.tex("50% & $5 #1 a_b {x} ~ ^ \\") == r"50\% \& \$5 \#1 a\_b \{x\} \textasciitilde{} \textasciicircum{} \textbackslash{}"
    assert gr.tex("Удар 🎲 [d6]") == "Удар  {[}d6{]}"


def test_template_renders_every_entry_kind():
    data = gr.ReportData(
        title="Игра & друзья",
        scenario="Тёмный лес",
        started_at=T0,
        finished_at=T0 + timedelta(hours=3, minutes=5),
        people=[gr.Person("Мастер Ми", "Мастер", color="4A4A4A"), gr.Person("Аня", "Игрок", "Жук", "E81111")],
        recap="Первый абзац.\n\nВторой абзац.",
        entries=[
            gr.Entry(at=T0, kind="speech", who="Жук", text="Привет_всем", color="E81111"),
            gr.Entry(at=T0, kind="action", who="Жук", text="Удар в спину", lines=["2d6: 5 + 6 = 13"], color="E81111"),
            gr.Entry(at=T0, kind="roll", who="", text="1d6", lines=["4 = 4"]),
            gr.Entry(at=T0, kind="note", text="Лагерь", game_time="вечер"),
        ],
        characters=[gr.CharacterCard("Жук", "Аня", "E81111", rows=[("Уровень", "4")], containers=[("Сумка", ["Верёвка", "Факел ×2"])], wallet="5 Монеты")],
        had_speech=True,
    )
    source = gr.render_tex(data)
    assert r"Игра \& друзья" in source and r"Привет\_всем" in source
    assert "3 ч 05 мин" in source and "Удар в спину" in source and "Факел ×2" in source
    assert source.count(r"\begin{actionbox}") == 2
    assert r"\definecolor{who" in source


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
