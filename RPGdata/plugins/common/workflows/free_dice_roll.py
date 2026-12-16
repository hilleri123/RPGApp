"""«Свободный бросок» считает сервис правил (go/internal/rules/common). Здесь — только место в списке действий."""

from __future__ import annotations

from typing import Any

from plugins.common.types import ActionInfo, ActionRole, SceneContext


class FreeDiceRollWorkflow:
    key = "common.free_dice_roll"

    def __init__(self, full_codex: Any) -> None:
        pass

    def actions_for(self, scene: SceneContext, role: ActionRole) -> list[ActionInfo]:
        if role not in ("player", "gm"):
            return []
        return [
            ActionInfo(
                key=self.key,
                title="Свободный бросок",
                roles=["player", "gm"],
                description="Бросок произвольных кубов с описанием заявки и seed-рисунком",
            ),
        ]
