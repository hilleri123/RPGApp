from __future__ import annotations

from plugins.common.protocols import BasePlugin
from plugins.pbta.base.backend.plugin import BaseRulesFactory, PbtaBasePlugin

from .codex import FullCodex
from .managers import (
    ActionsManager,
    CharactersManager,
    ItemsManager,
    LocationManager,
    NpcsManager,
    ObstaclesManager,
    ScenesManager,
)
from .workflows import workflows as default_workflows


class RulesFactory(BaseRulesFactory):
    system_id = "dungeon_world"

    codex_cls = FullCodex

    actions_manager_cls = ActionsManager
    items_manager_cls = ItemsManager
    characters_manager_cls = CharactersManager
    npcs_manager_cls = NpcsManager
    locations_manager_cls = LocationManager
    obstacles_manager_cls = ObstaclesManager
    scenes_manager_cls = ScenesManager

    workflows = default_workflows

    # ── Итоги игры (PDF) ────────────────────────────────────────────────────
    def report_character(self, character: dict) -> list[tuple[str, str]]:
        from .debilities import DEBILITY_TITLE

        data = (character or {}).get("data") or {}
        playbook = self.codex.playbooks.playbooks_map().get(str(data.get("playbook_id") or ""))
        rows: list[tuple[str, str]] = []
        if playbook is not None:
            race = next((r.title for r in playbook.races or [] if r.id == data.get("race_id")), None)
            rows.append(("Класс", playbook.title + (f", {race}" if race else "")))
        if data.get("level") is not None:
            rows.append(("Уровень", f"{data.get('level')}, опыт {data.get('xp') or 0}"))
        if data.get("hp") is not None:
            rows.append(("Здоровье", f"{data.get('hp')} из {data.get('max_hp') or '?'}"))
        if data.get("armor_cache"):
            rows.append(("Броня", str(data.get("armor_cache"))))
        debilities = [DEBILITY_TITLE.get(str(d), str(d)) for d in data.get("debilities") or []]
        if debilities:
            rows.append(("Травмы", ", ".join(debilities)))
        if playbook is not None and data.get("alignment_id"):
            alignment = next((a.title for a in playbook.alignments or [] if a.id == data.get("alignment_id")), None)
            if alignment:
                rows.append(("Мировоззрение", alignment))
        return rows

    def report_action(self, action: dict, names: dict[str, str]) -> dict | None:
        from plugins.common.report import clean_text, describe_common_action, manifest_lines, roll_line

        if action.get("actionKey") != "perform_move":
            return describe_common_action(action, names)
        data = ((action.get("workflow") or {}).get("stageData") or {})
        stages = data.get("stages") or {}
        declare = stages.get("perform_move.declare") or data.get("draft") or {}
        moves = {m.get("id"): m for m in data.get("moves") or [] if isinstance(m, dict)}
        move_ids = declare.get("move_ids") or [declare.get("move_id")]
        titles = [moves.get(mid, {}).get("title") or mid for mid in move_ids if mid]
        title = " + ".join(t for t in titles if t) or "Ход"
        if declare.get("cast_spell_title"):
            title += f": {declare.get('cast_spell_title')}"
        lines: list[str] = []
        seeds: list[str] = []
        roll = stages.get("perform_move.roll") or {}
        if roll.get("total") is not None:
            lines.append(roll_line(roll))
            if roll.get("roll_seed"):
                seeds.append(str(roll["roll_seed"]))
            first = moves.get(move_ids[0]) if move_ids else None
            effect = _move_effect(first, roll.get("outcome")) if first else ""
            if effect:
                lines.append(clean_text(effect, names))
        for roll_row in ((stages.get("perform_move.damage_roll") or {}).get("rollsById") or {}).values():
            if roll_row.get("roll_seed"):
                seeds.append(str(roll_row["roll_seed"]))
        lines.extend(manifest_lines(data, names))
        return {"title": title, "lines": [line for line in lines if line], "roll_seeds": seeds}


def _move_effect(move: dict, outcome: str | None) -> str:
    """Текст исхода хода для выпавшего результата, иначе общий эффект."""
    band = {"hit_10_plus": "effect_10_plus", "hit_7_9": "effect_7_9", "miss": "effect_6_minus"}.get(str(outcome or ""))
    if band and (move.get(band) or "").strip():
        return move[band]
    if outcome == "miss":
        return ""
    return move.get("effect") or ""


class DungeonWorldPlugin(BasePlugin):
    plugin_id = "dungeon_world"
    plugin_name = "Dungeon World"
    plugin_version = "0.1.0"
    parent_id = PbtaBasePlugin.plugin_id
    factory_cls = RulesFactory


def create_plugin():
    return DungeonWorldPlugin()