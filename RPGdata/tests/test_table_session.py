import uuid
from datetime import datetime, timezone

import pytest

from app.services.table_recap import draft_from_sources, paragraphs_of
from app.services.table_session import (
    bridge_audio_path,
    game_time_at,
    looks_like_endpoint,
    parse_room_url,
    tally_recordings,
)


def test_peregovorka_room_link():
    host, code = parse_room_url("https://peregovorka.mos.ru/room/xtsdcwngzn5n")
    assert host == "peregovorka.mos.ru"
    assert code == "xtsdcwngzn5n"


def test_bridge_reads_track_from_shared_media():
    assert bridge_audio_path("http://localhost:6602/api/media/audio/theme.mp3") == "audio/theme.mp3"
    assert bridge_audio_path("http://localhost:6602/api/media/../etc/passwd") is None


def test_other_jitsi_is_rejected():
    with pytest.raises(ValueError):
        parse_room_url("https://meet.jit.si/example")


def test_game_time_uses_last_mark_not_after_speech():
    marks = [
        (datetime(2026, 10, 18, 17, 0, tzinfo=timezone.utc), "1200-01-01T08:00:00"),
        (datetime(2026, 10, 18, 18, 0, tzinfo=timezone.utc), "1200-01-01T09:30:00"),
    ]
    spoken = datetime(2026, 10, 18, 17, 40, tzinfo=timezone.utc)
    assert game_time_at(marks, spoken) == "1200-01-01T08:00:00"
    later = datetime(2026, 10, 18, 18, 5, tzinfo=timezone.utc)
    assert game_time_at(marks, later) == "1200-01-01T09:30:00"


def test_jitsi_display_name_is_not_an_endpoint_id():
    assert looks_like_endpoint("7e5fff80")
    assert looks_like_endpoint("ssrc-400")
    assert not looks_like_endpoint("Александр")


def test_recording_tally_sums_weight_and_time():
    stats = tally_recordings([
        ("anya", "Аня", 1_500_000, 90),
        ("anya", "Аня", 500_000, 30),
        ("boris", "Борис", 0, 0),
    ])
    assert stats["bytes"] == 2_000_000
    by_name = {row["display_name"]: row for row in stats["participants"]}
    assert by_name["Аня"]["bytes"] == 2_000_000
    assert by_name["Аня"]["seconds"] == 120
    assert by_name["Борис"]["seconds"] == 0


def test_recap_keeps_utterances_chronicle_and_moves():
    text = draft_from_sources(
        utterances=[("Аня", "открываю дверь", "1200-01-01T08:00:00")],
        chronicle=["мастер записал дождь"],
        moves=["Аня: Discern Realities"],
    )
    assert "открываю дверь" in text
    assert "1200-01-01T08:00:00" in text
    assert "дождь" in text
    assert "Discern Realities" in text
    assert paragraphs_of(text)


# ── Память и зависшие столы ─────────────────────────────────────────────────

import io
from datetime import timedelta
from types import SimpleNamespace

import pytest

from app.services import table_session as table_svc


class _Rows:
    def __init__(self, rows):
        self._rows = rows

    def scalars(self):
        return self

    def all(self):
        return list(self._rows)

    def first(self):
        return self._rows[0] if self._rows else None


class _FakeDb:
    """Отдаёт столы на запрос столов и куски — на запрос кусков."""

    def __init__(self, tables, pending_for=()):
        self.tables = tables
        self.pending_for = set(pending_for)
        self.asked_segments_for = []

    async def execute(self, query):
        text = str(query)
        if "table_segment" in text:
            table_id = query.whereclause.clauses[0].right.value
            self.asked_segments_for.append(table_id)
            return _Rows([(1,)] if table_id in self.pending_for else [])
        return _Rows(self.tables)


def test_segment_is_written_in_pieces_and_capped(tmp_path):
    dest = tmp_path / "seg.ogg"
    data = b"x" * (3 * 1024 * 1024 + 5)
    assert table_svc.store_segment(io.BytesIO(data), dest) == len(data)
    assert dest.read_bytes() == data

    with pytest.raises(table_svc.SegmentTooLarge):
        table_svc.store_segment(io.BytesIO(b"y" * 2048), tmp_path / "big.ogg", limit=1024)
    assert not (tmp_path / "big.ogg").exists()


@pytest.mark.asyncio
async def test_stale_stopping_tables_close_themselves():
    now = datetime(2026, 12, 14, 20, 0, tzinfo=timezone.utc)
    old_quiet = SimpleNamespace(id="a", status="stopping", left_at=now - timedelta(minutes=5), joined_at=None, created_at=now)
    old_with_speech = SimpleNamespace(id="b", status="stopping", left_at=None, joined_at=None, created_at=now - timedelta(hours=3))
    fresh = SimpleNamespace(id="c", status="stopping", left_at=now - timedelta(seconds=30), joined_at=None, created_at=now)
    db = _FakeDb([old_quiet, old_with_speech, fresh], pending_for={"b"})

    assert await table_svc.close_stale_stopping(db, now) == 2
    assert old_quiet.status == "ready"
    assert old_with_speech.status == "transcribing" and old_with_speech.left_at == now
    assert fresh.status == "stopping"


@pytest.mark.asyncio
async def test_new_table_stops_the_previous_one():
    keep = SimpleNamespace(id="new")
    old = SimpleNamespace(id="old", status="joining", left_at=None)
    db = _FakeDb([old])
    await table_svc.retire_other_tables(db, keep, game_session_id=uuid.uuid4())
    assert old.status == "stopping" and old.left_at is not None
