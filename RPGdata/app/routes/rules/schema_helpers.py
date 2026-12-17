from __future__ import annotations

import hashlib
import json
from typing import Any
from uuid import UUID

from fastapi import HTTPException
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.plugins.resolver import checked_rule
from app.rules import systems
from app.services.entity_data_rule import stamp_entity_data


def compute_schema_etag(schema: dict[str, Any]) -> str:
    blob = json.dumps(schema, sort_keys=True, default=str, ensure_ascii=False)
    digest = hashlib.sha256(blob.encode("utf-8")).hexdigest()[:32]
    return f'"{digest}"'


async def rule_of_pack(db: AsyncSession, pack_id: UUID) -> str:
    """Правила набора шаблонов. Их уже нет — берутся правила сценария, где он подключён."""
    pack = await db.get(models.EntityPack, pack_id)
    if pack is None:
        raise HTTPException(status_code=404, detail="Набор шаблонов не найден")
    if pack.rule_id_str and not systems.known(pack.rule_id_str):
        scenario = (await db.execute(
            select(models.Scenario)
            .join(models.ScenarioEntityPackLink, models.ScenarioEntityPackLink.scenario_id == models.Scenario.id)
            .where(models.ScenarioEntityPackLink.pack_id == pack_id)
            .order_by(models.ScenarioEntityPackLink.order_num.asc())
            .limit(1)
        )).scalars().first()
        if scenario is not None and systems.known(scenario.rule_id_str):
            pack.rule_id_str = scenario.rule_id_str
            await db.commit()
    return checked_rule(pack.rule_id_str)


async def rule_card(rule_id: str, kind: str, entity: str, context: dict[str, Any] | None = None) -> Any:
    result = await systems.card(rule_id, kind, entity, context=context)
    if isinstance(result, dict) and result.get("data") is not None:
        result = {**result, "data": stamp_entity_data(result["data"], rule_id)}
    return result
