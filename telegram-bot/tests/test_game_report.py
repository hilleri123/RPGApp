from bot.config import bot_settings
from bot.events import report_file, report_targets


def test_group_first_then_private_messages():
    assert report_targets({"chat_id": -100123, "thread_id": 7, "telegram_ids": [1, 2]}) == [(-100123, 7)]
    assert report_targets({"chat_id": -100123}) == [(-100123, None)]
    assert report_targets({"telegram_ids": [11, 22]}) == [(11, None), (22, None)]
    assert report_targets({}) == []


def test_report_file_stays_inside_media(tmp_path, monkeypatch):
    monkeypatch.setattr(bot_settings, "media_root", str(tmp_path))
    (tmp_path / "reports").mkdir()
    (tmp_path / "reports" / "a.pdf").write_bytes(b"%PDF")
    (tmp_path.parent / "secret.pdf").write_bytes(b"x")
    assert report_file({"pdf_path": "reports/a.pdf"}) == (tmp_path / "reports" / "a.pdf").resolve()
    assert report_file({"pdf_path": "../secret.pdf"}) is None
    assert report_file({"pdf_path": "reports/missing.pdf"}) is None
    assert report_file({}) is None
