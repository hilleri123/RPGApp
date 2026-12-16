"""«Выдать опыт» считает сервис правил (go/internal/rules/dungeonworld). Здесь — только место в списке действий."""

from __future__ import annotations

from typing import Any

from plugins.common.types import ActionInfo, ActionRole


class GrantXpWorkflow:
    key = "grant_xp"

    def __init__(self, full_codex: Any) -> None:
        pass

    def actions_for(self, scene, role: ActionRole) -> list[ActionInfo]:
        if role != "gm":
            return []
        return [
            ActionInfo(
                key=self.key,
                title="Выдать опыт",
                roles=["gm"],
                description="Мастер отмечает, кому и за что выдать опыт",
            )
        ]
