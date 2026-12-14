"""Комментарии с дев-стенда: папка с текстом, состоянием и снимком; на проде ручки нет."""

from __future__ import annotations

import importlib
import json

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

import app.main  # noqa: F401  (resolves circular imports)
from app.routes import dev_feedback


@pytest.fixture
def client(tmp_path, monkeypatch):
    monkeypatch.setattr(dev_feedback, "FEEDBACK_ROOT", tmp_path)
    api = FastAPI()
    api.include_router(dev_feedback.router)
    return TestClient(api), tmp_path


def test_feedback_saves_folder_with_comment_meta_and_screenshot(client):
    http, root = client
    meta = {"context": {"session_id": "s1", "role": "master"}, "errors": [{"at": "t", "kind": "console.error", "message": "boom"}]}
    r = http.post(
        "/dev/feedback",
        data={"title": "Сцена не грузится", "text": "Жду 10 секунд", "url": "http://localhost:6602/session/s1", "meta": json.dumps(meta)},
        files={"screenshot": ("s.png", b"\x89PNG fake", "image/png")},
    )
    assert r.status_code == 200, r.text
    folder = root / r.json()["folder"]
    assert (folder / "screenshot.png").read_bytes() == b"\x89PNG fake"
    md = (folder / "comment.md").read_text(encoding="utf-8")
    assert "Сцена не грузится" in md and "boom" in md and "Сессия: s1" in md
    assert json.loads((folder / "meta.json").read_text(encoding="utf-8"))["context"]["role"] == "master"
    listed = http.get("/dev/feedback").json()
    assert listed[0]["title"] == "Сцена не грузится" and listed[0]["has_screenshot"]


def test_feedback_rejects_huge_screenshot(client, monkeypatch):
    http, _ = client
    monkeypatch.setattr(dev_feedback, "MAX_SCREENSHOT", 10)
    r = http.post("/dev/feedback", data={"title": "x"}, files={"screenshot": ("s.png", b"0" * 11, "image/png")})
    assert r.status_code == 413


def test_no_feedback_route_in_production(monkeypatch):
    from app.infrastructure import settings as settings_mod

    monkeypatch.setattr(settings_mod.settings, "env", "production")
    routes_pkg = importlib.reload(importlib.import_module("app.routes"))
    try:
        assert all(getattr(r, "prefix", "") != "/dev/feedback" for r in routes_pkg.routers)
    finally:
        monkeypatch.undo()
        importlib.reload(importlib.import_module("app.routes"))
