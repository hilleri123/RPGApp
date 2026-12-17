"""До броска строку урона видят мастер, тот, кто её объявил, и тот, кому бросать. После — все."""

from __future__ import annotations

from typing import Any


def hide_unrolled_damage(action: dict[str, Any], user_id: Any) -> None:
    """Убрать из хода Dungeon World, который уходит игроку, чужие строки урона без броска."""
    if action.get("actionKey") not in ("perform_move", "issue_changes"):
        return
    stages = ((action.get("workflow") or {}).get("stageData") or {}).get("stages") or {}
    manifest = stages.get("perform_move.change_manifest")
    if not manifest:
        return

    def visible(line: dict[str, Any]) -> bool:
        payload = line.get("payload") or {}
        return (
            line.get("kind") != "damage"
            or bool(payload.get("rolled"))
            or str(user_id) in (payload.get("roller_user_id"), payload.get("declared_by"))
        )

    manifest["lines"] = [line for line in manifest.get("lines") or [] if visible(line)]
