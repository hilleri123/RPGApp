"""Очистка части сцены снимает объекты со сцены, но не трогает другую часть и сами сущности."""

from __future__ import annotations

import uuid
from types import SimpleNamespace

import pytest

import app.main  # noqa: F401  (resolves circular imports)
from app import scheme
from app.managers.session.scene_manager import SessionSceneManager


def _scene():
    loc, child = uuid.uuid4(), uuid.uuid4()
    pub_npc, priv_npc, priv_item, child_npc = (uuid.uuid4() for _ in range(4))
    scene = scheme.SceneInner(
        id=uuid.uuid4(), name="s", data={}, location_id=loc, character_ids=[],
        public=scheme.SceneElementsInner(npc_ids=[pub_npc]),
        private=scheme.SceneElementsInner(npc_ids=[priv_npc], item_ids=[priv_item]),
    )
    scheme.sync_scene_projection(scene)
    scheme.switch_scene_root(scene, child, private=scheme.SceneElementsInner(npc_ids=[child_npc]))
    return scene, pub_npc, priv_npc, child_npc


@pytest.mark.asyncio
async def test_clear_private_keeps_public_and_entities(monkeypatch):
    scene, pub_npc, priv_npc, child_npc = _scene()
    inner = SimpleNamespace(scenes=[scene], npcs=["kept"], items=["kept"])
    saved: list = []

    manager = SessionSceneManager(uuid.uuid4())

    async def get_inner():
        return inner

    async def recompute(_inner, _scene):
        return None

    async def save(scenes):
        saved.append(scenes)

    monkeypatch.setattr(manager, "get_inner", get_inner)
    monkeypatch.setattr(manager, "_recompute_available_actions_for_scene", recompute)
    monkeypatch.setattr(manager, "_save_scenes", save)

    ok, fields = await manager.clear_scene_side(scene.id, "private")
    assert ok and fields == ["scenes"]
    for bucket in scene.containers:
        assert bucket.private.npc_ids == [] and bucket.private.item_ids == []
    assert any(pub_npc in bucket.public.npc_ids for bucket in scene.containers)
    assert inner.npcs == ["kept"] and inner.items == ["kept"]

    ok, _ = await manager.clear_scene_side(scene.id, "private")
    assert ok is False  # повтор — нечего снимать
