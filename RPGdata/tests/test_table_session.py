import hashlib
from datetime import datetime, timezone

import pytest

import app.routes  # noqa: F401  # первым: дальше круговой импорт
from app.services import table_room
from app.services import table_session as table_svc
from app.services.table_recap import draft_from_sources, paragraphs_of
from app.services.table_room import track_path
from app.services.table_session import game_time_at, tally_recordings


def test_track_path_stays_inside_media():
    assert track_path("http://localhost:6602/api/media/audio/theme.mp3?v=2") == "audio/theme.mp3"
    assert track_path("http://localhost:6602/api/media/../etc/passwd") is None
    assert track_path("https://elsewhere.example/theme.mp3") is None


def test_game_time_uses_last_mark_not_after_speech():
    marks = [
        (datetime(2026, 10, 18, 17, 0, tzinfo=timezone.utc), "1200-01-01T08:00:00"),
        (datetime(2026, 10, 18, 18, 0, tzinfo=timezone.utc), "1200-01-01T09:30:00"),
    ]
    spoken = datetime(2026, 10, 18, 17, 40, tzinfo=timezone.utc)
    assert game_time_at(marks, spoken) == "1200-01-01T08:00:00"
    later = datetime(2026, 10, 18, 18, 5, tzinfo=timezone.utc)
    assert game_time_at(marks, later) == "1200-01-01T09:30:00"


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


async def _pieces(data: bytes):
    for start in range(0, len(data), 1000):
        yield data[start:start + 1000]


@pytest.mark.asyncio
async def test_segment_is_written_in_pieces_and_capped(tmp_path):
    data = bytes(range(256)) * 100
    dest = tmp_path / "seg.ogg"
    assert await table_svc.store_segment(_pieces(data), dest) == hashlib.sha256(data).hexdigest()
    assert dest.read_bytes() == data
    with pytest.raises(table_svc.SegmentTooLarge):
        await table_svc.store_segment(_pieces(data), tmp_path / "big.ogg", limit=2048)
    assert [p.name for p in tmp_path.iterdir()] == ["seg.ogg"], "обрывков не остаётся"


class _Redis:
    def __init__(self):
        self.rows = {}

    async def hexists(self, _, key):
        return key in self.rows

    async def hset(self, _, key, value):
        self.rows[key] = value

    async def hdel(self, _, key):
        self.rows.pop(key, None)

    async def hgetall(self, _):
        return dict(self.rows)


@pytest.mark.asyncio
async def test_music_returns_to_browsers_when_the_service_goes_silent(monkeypatch):
    clock, redis, routed = [1000.0], _Redis(), []

    async def route(session_id, *, to_room):
        routed.append((session_id, to_room))

    monkeypatch.setattr(table_room, "redis_client", redis)
    monkeypatch.setattr(table_room, "route_music", route)
    monkeypatch.setattr(table_room.time, "time", lambda: clock[0])

    for _ in range(3):  # сервис спрашивает каждую секунду, переключаем только раз
        await table_room._note_music("s", True)
        clock[0] += 1
    await table_room.reclaim_music()
    assert routed == [("s", True)]
    clock[0] += 60
    await table_room.reclaim_music()
    await table_room.reclaim_music()
    assert routed == [("s", True), ("s", False)]
