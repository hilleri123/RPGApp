"""По каким правилам идёт сценарий или набор шаблонов."""

from __future__ import annotations

from uuid import UUID

from fastapi import HTTPException
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.rules import systems


def checked_rule(rule_id: str | None) -> str:
    if not rule_id:
        raise HTTPException(status_code=400, detail="У сценария не выбраны правила")
    if not systems.known(rule_id):
        raise HTTPException(status_code=404, detail=f"Правила не найдены: {rule_id}")
    return rule_id


async def rule_of(
    db: AsyncSession, *, scenario_id: UUID | None = None, template_set_id: UUID | None = None,
) -> str:
    if scenario_id:
        owner = await db.get(models.Scenario, scenario_id)
    elif template_set_id:
        owner = await db.get(models.EntityPack, template_set_id)
    else:
        owner = None
    if owner is None:
        raise HTTPException(status_code=404, detail="Сценарий не найден")
    return checked_rule(owner.rule_id_str)
