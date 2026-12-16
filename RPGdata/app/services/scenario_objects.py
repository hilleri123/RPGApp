"""Точечная правка объектов заготовки: меняются только переданные поля.

Обычный PUT редактора шлёт объект целиком и стирает то, чего в запросе нет
(картинки, вещи, карту). Внешнему API так нельзя: он присылает одно поле.
Версия — отпечаток содержимого: если мастер успел поправить объект, чужая правка
по старой версии отклоняется, а не затирает его.
"""

from __future__ import annotations

import hashlib
import json
from dataclasses import dataclass
from typing import Any
from uuid import UUID

from fastapi import HTTPException
from sqlalchemy import delete, func, insert, select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.plugins.contracts import EntityPayload
from app.services import inventory_service
from app.services.character_membership import ORIGIN_NATIVE, link_character, scope_clause
from app.services.safe_html import safe_html


@dataclass(frozen=True)
class Kind:
    model: Any
    rule_entity: str | None  # имя для проверки правилами; None — правила не участвуют
    texts: tuple[str, ...]  # HTML-поля
    plain: tuple[str, ...]  # прочие поля, которые можно менять
    images: tuple[str, ...]
    todo_type: str

    @property
    def writable(self) -> set[str]:
        out = {"name", "tags", *self.texts, *self.plain}
        if self.rule_entity:
            out.add("data")
        return out


KINDS: dict[str, Kind] = {
    "locations": Kind(models.Location, "location", ("description_for_master", "description_for_players"),
                      ("parent_location_id", "is_start"), ("icon", "map"), "location"),
    "npcs": Kind(models.NPC, "npc", ("description_for_master", "description_for_players"),
                 (), ("icon", "img"), "npc"),
    "items": Kind(models.GameItem, "item", ("description_for_master", "description_for_players"),
                  ("owner",), ("icon", "img"), "item"),
    "characters": Kind(models.PlayerCharacter, "character", ("story",), ("short_desc",), ("icon", "img"), "character"),
    "notes": Kind(models.Note, None, ("text",), ("parent_note_id", "sort_order"), ("icon", "img"), "note"),
    "expositions": Kind(models.SceneExposure, None, (), ("location_id", "order_num", "npc_ids", "item_ids"),
                        (), "scene_exposure"),
}
REQUIRED = {"expositions": ("name", "location_id")}
_REFERENCES = {"parent_location_id": models.Location, "location_id": models.Location, "parent_note_id": models.Note}
_LINKS = {
    "npc_ids": (models.scene_exposure_npc, "npc_id", models.NPC),
    "item_ids": (models.scene_exposure_item, "item_id", models.GameItem),
}


def kind_of(kind: str) -> Kind:
    if kind not in KINDS:
        raise HTTPException(404, f"Нет такого вида объектов: {kind}. Есть: {', '.join(KINDS)}")
    return KINDS[kind]


def version_of(body: dict[str, Any]) -> str:
    raw = json.dumps(body, sort_keys=True, ensure_ascii=False, default=str)
    return hashlib.sha256(raw.encode("utf-8")).hexdigest()[:16]


# ── чтение ────────────────────────────────────────────────────────────────────

async def _owners(db: AsyncSession, item_ids: list[UUID]) -> dict[UUID, dict[str, str]]:
    if not item_ids:
        return {}
    rows = (await db.execute(
        select(models.InventoryItem.item_id, models.Inventory.character_id, models.Inventory.npc_id)
        .join(models.Inventory, models.Inventory.id == models.InventoryItem.inventory_id)
        .where(models.InventoryItem.item_id.in_(item_ids))
    )).all()
    out = {}
    for item_id, character_id, npc_id in rows:
        if character_id or npc_id:
            out[item_id] = {"kind": "characters" if character_id else "npcs", "id": str(character_id or npc_id)}
    return out


async def _links(db: AsyncSession, ids: list[UUID]) -> dict[UUID, dict[str, list[str]]]:
    out: dict[UUID, dict[str, list[str]]] = {i: {"npc_ids": [], "item_ids": []} for i in ids}
    for field, (table, column, _) in _LINKS.items():
        rows = (await db.execute(
            select(table.c.scene_exposure_id, table.c[column]).where(table.c.scene_exposure_id.in_(ids))
        )).all() if ids else []
        for owner, linked in rows:
            out[owner][field].append(str(linked))
    for body in out.values():
        for values in body.values():
            values.sort()
    return out


async def bodies(db: AsyncSession, kind: str, rows: list[Any]) -> list[dict[str, Any]]:
    spec = kind_of(kind)
    ids = [row.id for row in rows]
    owners = await _owners(db, ids) if kind == "items" else {}
    links = await _links(db, ids) if kind == "expositions" else {}
    out = []
    for row in rows:
        body: dict[str, Any] = {"id": str(row.id), "kind": kind, "name": row.name, "tags": list(row.tags or [])}
        for field in spec.texts:
            body[field] = getattr(row, field)
        for field in spec.plain:
            if field == "owner":
                body[field] = owners.get(row.id)
            elif field in _LINKS:
                body[field] = links[row.id][field]
            else:
                value = getattr(row, field)
                body[field] = str(value) if isinstance(value, UUID) else value
        if spec.rule_entity:
            body["data"] = row.data or {}
        for slot in spec.images:
            value = getattr(row, f"{slot}_url")
            body[f"{slot}_url"] = str(value) if value else None
        out.append({**body, "version": version_of(body)})
    return out


async def listing(
    db: AsyncSession, scenario_id: UUID, kind: str, *, query: str = "", tag: str = "", limit: int, offset: int,
) -> tuple[list[dict[str, Any]], int]:
    spec = kind_of(kind)
    stmt = select(spec.model).where(scope_clause(spec.model, scenario_id))
    if query.strip():
        safe = query.strip().replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")
        stmt = stmt.where(spec.model.name.ilike(f"%{safe}%", escape="\\"))
    rows = (await db.execute(stmt.order_by(spec.model.name.asc(), spec.model.id))).scalars().all()
    if tag:  # теги лежат в JSON, объектов в сценарии сотни — отбираем здесь
        rows = [row for row in rows if tag in (row.tags or [])]
    return await bodies(db, kind, list(rows[offset:offset + limit])), len(rows)


async def _row(db: AsyncSession, scenario_id: UUID, kind: str, object_id: UUID, *, lock: bool = False) -> Any:
    spec = kind_of(kind)
    stmt = select(spec.model).where(spec.model.id == object_id, scope_clause(spec.model, scenario_id))
    if lock:
        stmt = stmt.with_for_update(of=spec.model).execution_options(populate_existing=True)
    row = (await db.execute(stmt)).scalars().first()
    if row is None:
        raise HTTPException(404, "Объект не найден в этом сценарии")
    return row


async def get(db: AsyncSession, scenario_id: UUID, kind: str, object_id: UUID) -> dict[str, Any]:
    return (await bodies(db, kind, [await _row(db, scenario_id, kind, object_id)]))[0]


async def counts(db: AsyncSession, scenario_id: UUID) -> dict[str, int]:
    return {
        kind: (await db.execute(
            select(func.count()).select_from(spec.model).where(scope_clause(spec.model, scenario_id))
        )).scalar_one()
        for kind, spec in KINDS.items()
    }


# ── запись ────────────────────────────────────────────────────────────────────

def _check_fields(kind: str, fields: dict[str, Any]) -> None:
    spec = kind_of(kind)
    extra = sorted(set(fields) - spec.writable)
    if extra:
        raise HTTPException(422, f"Нельзя менять: {', '.join(extra)}. Можно: {', '.join(sorted(spec.writable))}")
    if "name" in fields and not str(fields["name"] or "").strip():
        raise HTTPException(422, "Имя не может быть пустым")
    if fields.get("tags") is None and "tags" in fields:
        fields["tags"] = []


async def _checked(
    db: AsyncSession, scenario_id: UUID, kind: str, data: dict, tags: list[str], old: dict | None = None,
) -> tuple[dict, list]:
    """Поля правил проверяет та же проверка, что и в редакторе.

    Мастер может сохранить объект и с замечаниями. Править такой объект можно:
    отклоняются только замечания, которых до правки (`old`) не было.
    """
    from app.routes._helpers import validate_entity_data

    async def check(body: dict) -> Any:
        return await validate_entity_data(
            db=db, entity=kind_of(kind).rule_entity, payload=EntityPayload(data=body, tags=tags),
            scenario_id=scenario_id)

    result = await check(data)
    if not result.ok:
        known = [] if old is None else [(i.get("path"), i.get("message")) for i in (await check(old)).issues]
        issues = [{"path": i.get("path"), "message": i.get("message")} for i in result.issues
                  if (i.get("path"), i.get("message")) not in known]
        if issues or not known:
            raise HTTPException(422, {"message": "Правила игры не приняли data", "issues": issues})
    out = dict(result.result.data)
    # Локации Dungeon World возвращаются завёрнутыми: {"data": …, "tags": …}. Без разворота
    # обёртка росла бы с каждой правкой.
    if isinstance(out.get("data"), dict) and set(out) <= {"data", "tags", "rule_id_str"}:
        out = {**out["data"], **({"rule_id_str": out["rule_id_str"]} if "rule_id_str" in out else {})}
    if "map_grid" in data:  # сетка карты — не поле правил, правила её выбрасывают
        out["map_grid"] = data["map_grid"]
    return out, list(result.result.tags or [])


async def _in_scenario(db: AsyncSession, scenario_id: UUID, model: Any, ids: set[UUID], what: str) -> None:
    if not ids:
        return
    found = set((await db.execute(
        select(model.id).where(model.id.in_(ids), scope_clause(model, scenario_id)))).scalars().all())
    missing = ids - found
    if missing:
        raise HTTPException(422, f"{what}: нет в этом сценарии: {', '.join(sorted(map(str, missing)))}")


async def _no_cycle(db: AsyncSession, model: Any, column: str, row_id: UUID | None, parent: UUID | None) -> None:
    seen = {row_id} if row_id else set()
    while parent is not None:
        if parent in seen:
            raise HTTPException(422, f"{column}: объект не может лежать внутри самого себя")
        seen.add(parent)
        parent = (await db.execute(select(getattr(model, column)).where(model.id == parent))).scalar_one_or_none()


async def _apply(db: AsyncSession, scenario_id: UUID, kind: str, row: Any, fields: dict[str, Any]) -> None:
    spec = kind_of(kind)
    for field, value in fields.items():
        if field in ("data", "owner") or field in _LINKS:
            continue
        if field in _REFERENCES and value is not None:
            await _in_scenario(db, scenario_id, _REFERENCES[field], {value}, field)
            if field.startswith("parent_"):
                await _no_cycle(db, spec.model, field, row.id, value)
        if field == "location_id" and value is None:
            raise HTTPException(422, "location_id обязателен")
        if field in spec.texts:
            value = safe_html(value)
        elif field == "name":
            value = str(value).strip()
        setattr(row, field, value)
    await db.flush()

    for field, (table, column, model) in _LINKS.items():
        if field not in fields:
            continue
        ids = set(fields[field] or [])
        await _in_scenario(db, scenario_id, model, ids, field)
        await db.execute(delete(table).where(table.c.scene_exposure_id == row.id))
        if ids:
            await db.execute(insert(table), [{"scene_exposure_id": row.id, column: i} for i in ids])
        db.expire(row, [field.removesuffix("_ids") + "s"])

    if "owner" in fields:
        owner = fields["owner"]
        if owner is None:
            await inventory_service.release_item(db, row.id)
        else:
            holder = "characters" if owner["kind"] == "characters" else "npcs"
            await _in_scenario(db, scenario_id, kind_of(holder).model, {owner["id"]}, "owner")
            await inventory_service.release_item(db, row.id)
            await inventory_service.put_in_default(
                db, item_id=row.id, scenario_id=scenario_id,
                **{"character_id" if holder == "characters" else "npc_id": owner["id"]})


async def create(db: AsyncSession, scenario_id: UUID, kind: str, fields: dict[str, Any]) -> dict[str, Any]:
    """Без коммита: журнал пишется той же транзакцией."""
    spec = kind_of(kind)
    _check_fields(kind, fields)
    for field in REQUIRED.get(kind, ("name",)):
        if fields.get(field) is None:
            raise HTTPException(422, f"Нужно поле {field}")
    fields = dict(fields)
    row = spec.model(name=str(fields["name"]).strip())
    if kind == "expositions":
        await _in_scenario(db, scenario_id, models.Location, {fields["location_id"]}, "location_id")
        row.location_id = fields["location_id"]
    if hasattr(spec.model, "scenario_id"):
        row.scenario_id = scenario_id
    for field in ("description_for_master", "description_for_players"):
        if field in spec.texts:
            setattr(row, field, "")
    tags = list(fields.pop("tags", None) or [])
    if spec.rule_entity:
        row.data, row.tags = await _checked(db, scenario_id, kind, fields.pop("data", None) or {}, tags)
    else:
        row.tags = tags
    db.add(row)
    await db.flush()
    if spec.model is models.PlayerCharacter:
        await link_character(db, row.id, scenario_id, ORIGIN_NATIVE)
    await _apply(db, scenario_id, kind, row, fields)
    await db.flush()
    return await get(db, scenario_id, kind, row.id)


async def update(
    db: AsyncSession, scenario_id: UUID, kind: str, object_id: UUID, fields: dict[str, Any],
    *, version: str | None, add_tags: list[str] | None = None, remove_tags: list[str] | None = None,
) -> tuple[dict[str, Any], dict[str, Any]]:
    """Возвращает (было, стало). Без коммита. `data` сливается по верхним ключам, null убирает ключ."""
    _check_fields(kind, fields)
    row = await _row(db, scenario_id, kind, object_id, lock=True)
    before = (await bodies(db, kind, [row]))[0]
    if version is not None and version != before["version"]:
        raise HTTPException(409, {
            "message": "Объект изменился после того, как его прочитали. Перечитайте и повторите",
            "version": before["version"],
        })
    fields = dict(fields)
    tags = list(fields.pop("tags", before["tags"]))
    tags = [t for t in tags if t not in set(remove_tags or [])]
    tags += [t for t in dict.fromkeys(add_tags or []) if t not in tags]
    changes = fields.pop("data", None) or {}
    if changes:
        data = {k: v for k, v in {**before["data"], **changes}.items() if changes.get(k, v) is not None}
        row.data, row.tags = await _checked(db, scenario_id, kind, data, tags, before["data"])
    elif tags != before["tags"]:
        row.tags = tags
    await _apply(db, scenario_id, kind, row, fields)
    await db.flush()
    return before, (await bodies(db, kind, [await _row(db, scenario_id, kind, object_id)]))[0]


def changed_fields(before: dict[str, Any], after: dict[str, Any]) -> tuple[dict[str, Any], dict[str, Any]]:
    keys = [k for k in after if k != "version" and before.get(k) != after[k]]
    return {k: before.get(k) for k in keys}, {k: after[k] for k in keys}
