"""Разовое выключение «Объединять сцены для игроков» в сохранённых играх."""

from __future__ import annotations

import asyncio
import copy
import fnmatch
import importlib


class _Json:
    def __init__(self, store):
        self.store = store

    async def get(self, key, path):
        settings = self.store[key].get("settings")
        if not isinstance(settings, dict) or "merge_scenes_for_players" not in settings:
            return []
        return [settings["merge_scenes_for_players"]]

    async def set(self, key, path, value):
        self.store[key]["settings"]["merge_scenes_for_players"] = value


class _Redis:
    def __init__(self, store, plain):
        self.store, self.plain = store, plain

    def json(self):
        return _Json(self.store)

    async def exists(self, key):
        return int(key in self.store or key in self.plain)

    async def type(self, key):
        return b"ReJSON-RL" if key in self.store else b"string"

    async def set(self, key, value):
        self.plain[key] = value

    async def scan_iter(self, pattern):
        for key in list(self.store) + list(self.plain):
            if fnmatch.fnmatch(key, pattern):
                yield key


def _run(monkeypatch, store, plain):
    importlib.import_module("app.main")
    mod = importlib.import_module("app.services.merge_scenes_off")
    monkeypatch.setattr(mod, "redis_client", _Redis(store, plain))
    return asyncio.run(mod.turn_off_merge_scenes_once())


def test_saved_games_lose_the_setting_once(monkeypatch):
    store = {
        "launched:a": {"settings": {"merge_scenes_for_players": True, "audio_mode": "local"}},
        "session:b": {"settings": {"merge_scenes_for_players": False}},
        "lobby:c": {"settings": {"merge_scenes_for_players": True}},
        "launched:d": {"name": "без настроек"},
    }
    plain = {"session:lock": "x"}
    before = copy.deepcopy(store)

    assert _run(monkeypatch, store, plain) == 1
    assert store["launched:a"]["settings"] == {"merge_scenes_for_players": False, "audio_mode": "local"}
    assert store["session:b"] == before["session:b"]
    assert store["lobby:c"] == before["lobby:c"], "лобби не трогаем"
    assert store["launched:d"] == before["launched:d"]

    store["launched:a"]["settings"]["merge_scenes_for_players"] = True
    assert _run(monkeypatch, store, plain) == 0, "мастер включил сам — второй раз не снимаем"
    assert store["launched:a"]["settings"]["merge_scenes_for_players"] is True
