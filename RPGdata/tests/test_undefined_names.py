"""Пути, где код обращался к имени, которого нет: NameError вместо ответа."""

from __future__ import annotations

import importlib

import app.main  # noqa: F401  (resolves circular imports)


def test_item_reader_and_campaign_route_import_what_they_call():
    items = importlib.import_module("app.services.scenario_entities.items")
    campaigns = importlib.import_module("app.routes.campaigns")
    assert callable(items.selectinload)
    assert callable(campaigns._character_id_from_carryover)
