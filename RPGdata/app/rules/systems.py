"""Правила систем для остального ядра: карточки, кнопки ходов в сцене, итоги игры.

Считает их сервис `go/cmd/rules`, здесь — единственное место, которое об этом знает.
"""

from __future__ import annotations

from typing import Any

from app.rules.client import RulesUnavailable, rules

# id хранятся в сценариях, менять их нельзя.
SYSTEMS = {
    "dungeon_world": "Dungeon World",
    "gumshoe": "GUMSHOE",
    "gumshoe_with_tasks": "GUMSHOE_WITH_TASKS",
    "ezoterrorists": "Ezoterrorists",
    "trail_of_cthulhu": "Trail of Cthulhu",
    "blades_in_the_dark": "Blades in the Dark",
    "everyone_is_john": "Everyone is John",
}
ROLES = ("gm", "player", "initiator")


def known(system: str | None) -> bool:
    return system in SYSTEMS


def listing() -> list[dict[str, Any]]:
    rows = [{"id": key, "name": name, "version": "1", "parent_id": None} for key, name in SYSTEMS.items()]
    return sorted(rows, key=lambda row: row["name"])


async def card(system: str, kind: str, entity: str, payload: dict | None = None, context: dict | None = None) -> Any:
    """Карточка сущности: kind — schema, init, config, options или validate."""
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
    if not known(system):
        return {role: [] for role in ROLES}
    return await rules.glance("/scene", {"system": system, "scene": payload["scene"]})


async def printed(system: str | None, cards: list[tuple[str, dict]]) -> list[str]:
    """Блоки карточек для PDF сценария, в порядке вопросов. Пусто — показать нечего.

    Без блоков PDF тоже годится, поэтому молчание сервиса его не срывает.
    """
    if not known(system) or not cards:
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
    told = await rules.ask("/report", {
        "system": system, "names": names,
        "actions": [{"actionKey": a.get("actionKey"), "workflow": a.get("workflow")} for a in actions],
        "characters": [{"name": c.get("name") or "", "data": c.get("data") or {}} for c in characters],
    })
    return told["actions"], [[(str(label), str(value)) for label, value in rows] for rows in told["characters"]]
