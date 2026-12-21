"""Галерея выбора картинки собирает файлы из папок всех владельцев."""
import os

from app.infrastructure import s3_service


def _touch(root, rel, mtime):
    p = root / rel
    p.parent.mkdir(parents=True, exist_ok=True)
    p.write_bytes(b"x")
    os.utime(p, (mtime, mtime))


def test_icons_come_from_every_owner_folder_newest_first(tmp_path, monkeypatch):
    monkeypatch.setattr(s3_service, "MEDIA_ROOT", tmp_path)
    _touch(tmp_path, "character/icon/a.png", 100)
    _touch(tmp_path, "npc/icon/b.png", 300)
    _touch(tmp_path, "application/icon/c.webp", 200)
    _touch(tmp_path, "npc/img/photo.png", 400)
    _touch(tmp_path, "npc/icon/notes.txt", 500)

    icons = s3_service.list_gallery("icon")
    assert [u.rsplit("/media/", 1)[1] for u in icons] == [
        "npc/icon/b.png", "application/icon/c.webp", "character/icon/a.png",
    ]
    assert [u.rsplit("/media/", 1)[1] for u in s3_service.list_gallery("image")] == ["npc/img/photo.png"]


def test_unknown_kind_lists_nothing(tmp_path, monkeypatch):
    monkeypatch.setattr(s3_service, "MEDIA_ROOT", tmp_path)
    _touch(tmp_path, "secret/x.png", 1)
    _touch(tmp_path, "x.png", 1)
    assert s3_service.list_gallery("..") == []
    assert s3_service.list_gallery("secret") == []
