"""Правила систем для остального ядра: карточки, кнопки ходов в сцене, итоги игры.

Dungeon World и Gumshoe считает сервис правил, остальные системы пока живут в `plugins/`.
"""

from __future__ import annotations

from typing import Any

from app.logger import logger
from app.plugins.registry_singleton import registry
from app.rules.client import RulesUnavailable, rules

# Системы, целиком переехавшие в сервис.
MOVED = {
    "dungeon_world": "Dungeon World",
    "gumshoe": "GUMSHOE",
    "gumshoe_with_tasks": "GUMSHOE_WITH_TASKS",
    "ezoterrorists": "Ezoterrorists",
    "trail_of_cthulhu": "Trail of Cthulhu",
    "blades_in_the_dark": "Blades in the Dark",
    "everyone_is_john": "Everyone is John",
}
# Ходы, которые сервис считает и для остальных систем.
MOVED_ACTIONS = frozenset({"common.free_dice_roll"})
ROLES = ("gm", "player", "initiator")


def known(system: str | None) -> bool:
    return system in MOVED or system in {row["id"] for row in registry.list()}


def is_moved(system: str, action_key: str) -> bool:
    return system in MOVED or action_key in MOVED_ACTIONS


def listing() -> list[dict[str, Any]]:
    moved = [{"id": key, "name": name, "version": "1", "parent_id": None} for key, name in MOVED.items()]
    return sorted(moved + registry.list(), key=lambda row: str(row["name"]))


async def card(system: str, kind: str, entity: str, payload: dict | None = None, context: dict | None = None) -> Any:
    """Карточка сущности: kind — schema, init, config, options или validate."""
    if system not in MOVED:
        return registry.get(system).get_factory().handle(
            kind=kind, entity=entity, payload=payload or {}, context=context or {})
    if kind == "config":
        return {**await card(system, "schema", entity), "initialData": await card(system, "init", entity)}
    ask = {"system": system, "kind": kind, "entity": entity}
    if kind in ("schema", "init"):
        return await rules.remembered("/card", ask)
    if kind == "options":
        return await rules.ask("/card", {**ask, "context": context or {}})
    sent = payload or {}
    return await rules.ask("/card", {**ask, "data": sent.get("data") or {}, "tags": sent.get("tags") or []})


async def scene_actions(system: str, payload: dict[str, Any]) -> dict[str, list[dict[str, Any]]]:
    """Какие ходы предложить в сцене, по ролям."""
    if system in MOVED:
        return await rules.glance("/scene", {"system": system, "scene": payload["scene"]})
    factory = registry.get(system).get_factory()
    return {
        role: factory.handle(kind="actions.list", entity="action", payload={**payload, "role": role}, context={})
        for role in ROLES
    }


async def printed(system: str | None, cards: list[tuple[str, dict]]) -> list[str]:
    """Блоки карточек для PDF сценария, в порядке вопросов. Пусто — показать нечего.

    Без блоков PDF тоже годится, поэтому молчание сервиса его не срывает.
    """
    if system not in MOVED or not cards:
        return [""] * len(cards)
    try:
        return await rules.ask("/print", {
            "system": system, "cards": [{"entity": entity, "data": data} for entity, data in cards]})
    except RulesUnavailable:
        return [""] * len(cards)


async def report(
    system: str, *, actions: list[dict], characters: list[dict], names: dict[str, str],
) -> tuple[list[dict | None], list[list[tuple[str, str]]]]:
    """Что рассказать в итогах о сыгранных ходах и о персонажах. None — ход в итоги не идёт."""
    if system in MOVED:
        told = await rules.ask("/report", {
            "system": system, "names": names,
            "actions": [{"actionKey": a.get("actionKey"), "workflow": a.get("workflow")} for a in actions],
            "characters": [{"name": c.get("name") or "", "data": c.get("data") or {}} for c in characters],
        })
        return told["actions"], [[(str(label), str(value)) for label, value in rows] for rows in told["characters"]]

    factory = registry.get(system).get_factory()

    def safe(describe, *args):
        try:
            return describe(*args)
        except Exception:
            logger.exception("итоги: правила не описали ход или персонажа")
            return None

    return (
        [safe(factory.report_action, action, names) for action in actions],
        [[(str(k), str(v)) for k, v in safe(factory.report_character, c) or []] for c in characters],
    )

