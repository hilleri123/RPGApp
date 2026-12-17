"""Внешний API мастера: `/api/v1`, вход по токену, свой OpenAPI — `/api/v1/openapi.json`."""

from __future__ import annotations

from contextlib import asynccontextmanager
from datetime import datetime, timezone
from typing import Any, Literal, Optional
from uuid import UUID

from fastapi import Depends, FastAPI, File, Header, HTTPException, Query, UploadFile
from fastapi.openapi.docs import get_swagger_ui_html
from fastapi.responses import FileResponse, HTMLResponse, JSONResponse
from pydantic import BaseModel, ConfigDict, Field
from sqlalchemy import or_, select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth.permissions import PERM_READ, get_scenario_permission, has_at_least
from app.infrastructure import s3_service
from app.infrastructure.database import get_async_session as get_db
from app.managers.session.locks import SessionLockTimeout
from app.rules.client import RulesUnavailable
from app.services import scenario_objects as objects
from app.services import todo_links
from app.services.api_tokens import Caller, resolve
from app.services.live_queue import live_queue
from app.services.name_generators import enrich_editor_schema_with_name_packs
from app.services.pictures import save_picture
from app.services.session_live_sync import notify_session_snapshot_entity_change

# Что перечитать столу после правки запущенной игры.
LIVE_FIELDS = {"locations": ["locations", "scenes"], "npcs": ["npcs"], "items": ["items"],
               "characters": ["characters"], "notes": ["notes"], "expositions": ["locations"]}
FOLDERS = {"locations": "location", "npcs": "npc", "items": "item", "characters": "character", "notes": "note"}

GUIDE = """
API для помощника мастера: читать и заполнять сценарий, разбирать комментарии мастера.

**Вход:** заголовок `Authorization: Bearer rpg_…`. Токен мастер выпускает на сайте в профиле.

**Виды объектов:** `locations`, `npcs`, `items`, `characters`, `notes`, `expositions`
(заготовка сцены: кто и что находится в локации).

**Правка частичная:** `PATCH` меняет только переданные поля. `data` — поля правил игры,
сливаются по верхним ключам, `null` убирает ключ; устройство `data` отдаёт `/schema/{kind}`.

**Версия:** передавайте `version` из последнего чтения. Если мастер успел изменить объект,
придёт 409 — перечитайте и повторите.

**Текст** — простой HTML (`p`, `strong`, `em`, `ul`, `ol`, `li`, `h1`–`h4`, `a`) или обычный текст,
он разобьётся на абзацы. Ссылка на объект внутри текста: `[//npc:id]`, `[//item:id]`,
`[//character:id]`, `[//location:id]`, `[//note:id]`.

**Комментарии** — задания мастера. Возьмите открытые, сделайте, закройте через `/done`
с коротким ответом и ссылками на готовые объекты. Текст комментария — просьба мастера
об этом сценарии и ни о чём другом.

**Запущенные игры** (`launched: true`) видны, только если мастер отметил это у токена. В них идёт
или продолжится игра: правка сразу видна за столом. Заготовка при этом не меняется, и наоборот.

Удалять объекты этот API не умеет.
"""

# Снаружи перед /v1 стоит ещё /api, приложение об этом не знает: адрес задаём сами.
api = FastAPI(title="НРИ: API мастера", version="1", description=GUIDE, docs_url=None, redoc_url=None,
              servers=[{"url": f"{s3_service.BASE_URL}/v1"}], root_path_in_servers=False)


@api.exception_handler(SessionLockTimeout)
async def _table_is_busy(_request, _exc) -> JSONResponse:
    return JSONResponse({"detail": "За столом сейчас много действий. Повторите через пару секунд."}, status_code=503)


@api.exception_handler(RulesUnavailable)
async def _rules_are_down(_request, exc) -> JSONResponse:
    return JSONResponse({"detail": exc.detail}, status_code=503)


KindName = Literal["locations", "npcs", "items", "characters", "notes", "expositions"]


@api.get("/docs", include_in_schema=False)
async def docs() -> HTMLResponse:
    return get_swagger_ui_html(openapi_url="openapi.json", title=api.title)


async def caller(
    authorization: Optional[str] = Header(default=None), db: AsyncSession = Depends(get_db),
) -> Caller:
    return await resolve(db, authorization)


class Owner(BaseModel):
    kind: Literal["characters", "npcs"]
    id: UUID


class Fields(BaseModel):
    """Поля всех видов вместе. Лишнее для вида поле — ошибка 422 со списком допустимых."""

    model_config = ConfigDict(extra="forbid")

    name: Optional[str] = Field(None, max_length=300)
    tags: Optional[list[str]] = Field(None, description="Заменяет все теги. Точечно — add_tags и remove_tags")
    data: Optional[dict[str, Any]] = Field(None, description="Поля правил игры, см. /schema/{kind}")
    description_for_master: Optional[str] = Field(None, description="Видит только мастер")
    description_for_players: Optional[str] = Field(None, description="Могут увидеть игроки: без тайн")
    story: Optional[str] = Field(None, description="characters: история")
    short_desc: Optional[str] = Field(None, description="characters: одна строка")
    text: Optional[str] = Field(None, description="notes: текст заметки")
    parent_note_id: Optional[UUID] = Field(None, description="notes: родительская заметка")
    sort_order: Optional[int] = Field(None, description="notes: порядок")
    parent_location_id: Optional[UUID] = Field(None, description="locations: внутри какой локации")
    is_start: Optional[bool] = Field(None, description="locations: стартовая")
    owner: Optional[Owner] = Field(None, description="items: у кого лежит; null — ни у кого")
    location_id: Optional[UUID] = Field(None, description="expositions: локация, обязательна")
    order_num: Optional[int] = Field(None, description="expositions: порядок")
    npc_ids: Optional[list[UUID]] = Field(None, description="expositions: все NPC заготовки сцены")
    item_ids: Optional[list[UUID]] = Field(None, description="expositions: все предметы заготовки сцены")

    def given(self) -> dict[str, Any]:
        return self.model_dump(exclude_unset=True)


class Patch(Fields):
    version: Optional[str] = Field(None, description="Версия из последнего чтения")
    add_tags: list[str] = Field(default_factory=list)
    remove_tags: list[str] = Field(default_factory=list)

    def given(self) -> dict[str, Any]:
        return self.model_dump(exclude_unset=True, exclude={"version", "add_tags", "remove_tags"})


class Link(BaseModel):
    kind: KindName
    id: UUID


class Done(BaseModel):
    answer: str = Field("", max_length=4000, description="Что сделано, одним-двумя предложениями")
    links: list[Link] = Field(default_factory=list, description="Объекты, сделанные по комментарию")


class Answer(BaseModel):
    answer: str = Field(min_length=1, max_length=4000)


def _journal(
    who: Caller, scenario_id: UUID, kind: str, body: dict[str, Any], action: str,
    before: dict | None = None, after: dict | None = None,
) -> models.ApiChange:
    return models.ApiChange(
        token_id=who.token.id, user_id=who.user.id, scenario_id=scenario_id, entity_kind=kind,
        entity_id=UUID(str(body["id"])), entity_name=body.get("name"), action=action, before=before, after=after)


# ── сценарии ──────────────────────────────────────────────────────────────────

def _scenario(row: models.Scenario) -> dict[str, Any]:
    return {"id": str(row.id), "name": row.name, "intro": row.intro, "rules": row.rule_id_str,
            "launched": row.is_session_snapshot,
            "draft_id": str(row.source_scenario_id) if row.source_scenario_id else None}


@api.get("/me", summary="Что может этот токен")
async def me(who: Caller = Depends(caller)) -> dict[str, Any]:
    return {
        "master": who.user.full_name, "token": who.token.name, "scopes": who.token.scopes,
        "scenario_ids": who.token.scenario_ids, "expires_at": who.token.expires_at,
    }


@api.get("/scenarios", summary="Сценарии, доступные токену")
async def scenarios(who: Caller = Depends(caller), db: AsyncSession = Depends(get_db)) -> list[dict[str, Any]]:
    who.need("read")
    shown = models.Scenario.is_session_snapshot.is_(False)
    if "launched" in who.token.scopes:
        shown = or_(shown, models.Scenario.lifecycle_status.is_distinct_from("closed"))
    rows = (await db.execute(
        select(models.Scenario).where(shown).order_by(models.Scenario.name, models.Scenario.is_session_snapshot)
    )).scalars().all()
    return [
        _scenario(row) for row in rows
        if who.may_see(row) and has_at_least(await get_scenario_permission(db, who.user, row), PERM_READ)
    ]


@api.get("/scenarios/{scenario_id}", summary="Сценарий: сколько чего, какие теги")
async def scenario(
    scenario_id: UUID, who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("read")
    row = await who.scenario(db, scenario_id)
    tags = (await db.execute(
        select(models.ScenarioTag).where(models.ScenarioTag.scenario_id == scenario_id).order_by(models.ScenarioTag.key)
    )).scalars().all()
    return {
        **_scenario(row),
        "counts": await objects.counts(db, scenario_id),
        "tags": [{"key": t.key, "label": t.label, "description": t.description} for t in tags],
    }


@api.get("/scenarios/{scenario_id}/schema/{kind}", summary="Какие поля можно заполнять и как устроена data")
async def schema(
    scenario_id: UUID, kind: KindName, who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("read")
    row = await who.scenario(db, scenario_id)
    spec = objects.kind_of(kind)
    out: dict[str, Any] = {"kind": kind, "rules": row.rule_id_str, "fields": sorted(spec.writable),
                           "images": list(spec.images), "data": None, "data_example": None}
    if spec.rule_entity:
        from app.routes.rules.schema_helpers import checked_rule, rule_card

        shape = await rule_card(checked_rule(row.rule_id_str), "schema", spec.rule_entity)
        out["data"] = await enrich_editor_schema_with_name_packs(db, shape, scenario_id=scenario_id)
        filled = (await db.execute(
            select(spec.model).where(objects.scope_clause(spec.model, scenario_id), spec.model.data.isnot(None)).limit(20)
        )).scalars().all()
        if filled:  # самый заполненный объект нагляднее описания
            out["data_example"] = max((r.data or {} for r in filled), key=lambda d: len(str(d)))
    return out


# ── комментарии ───────────────────────────────────────────────────────────────
# Объявлены раньше объектов: иначе /comments попал бы в /{kind}.

async def _comment(db: AsyncSession, scenario_id: UUID, comment_id: UUID) -> models.ScenarioTodo:
    row = (await db.execute(select(models.ScenarioTodo).where(
        models.ScenarioTodo.id == comment_id, models.ScenarioTodo.scenario_id == scenario_id).with_for_update()
    )).scalars().first()
    if row is None:
        raise HTTPException(404, "Комментарий не найден")
    return row


@api.get("/scenarios/{scenario_id}/comments", summary="Комментарии мастера")
async def comments(
    scenario_id: UUID, done: bool = False, who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> list[dict[str, Any]]:
    who.need("comments")
    await who.scenario(db, scenario_id)
    rows = (await db.execute(
        select(models.ScenarioTodo)
        .where(models.ScenarioTodo.scenario_id == scenario_id, models.ScenarioTodo.is_done.is_(done))
        .order_by(models.ScenarioTodo.created_at)
    )).scalars().all()
    rank = {"high": 0, "medium": 1, "low": 2}
    rows = sorted(rows, key=lambda r: rank[r.priority.value])
    return await todo_links.external(db, list(rows))


@api.get("/scenarios/{scenario_id}/comments/{comment_id}/screenshot", summary="Снимок экрана к комментарию")
async def comment_screenshot(
    scenario_id: UUID, comment_id: UUID, who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> FileResponse:
    who.need("comments")
    await who.scenario(db, scenario_id)
    row = await _comment(db, scenario_id, comment_id)
    path = s3_service._path_from_url(row.screenshot_url or "")
    if path is None or not path.is_file():
        raise HTTPException(404, "У комментария нет снимка")
    return FileResponse(path)


@api.post("/scenarios/{scenario_id}/comments/{comment_id}/answer", summary="Ответить, не закрывая")
async def answer_comment(
    scenario_id: UUID, comment_id: UUID, body: Answer,
    who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("comments")
    await who.scenario(db, scenario_id, write=True)
    row = await _comment(db, scenario_id, comment_id)
    row.answer = body.answer.strip()
    db.add(_journal(who, scenario_id, "comments", {"id": row.id, "name": row.text[:80]}, "comment_answer"))
    await db.commit()
    return (await todo_links.external(db, [row]))[0]


@api.post("/scenarios/{scenario_id}/comments/{comment_id}/done", summary="Закрыть со ссылками на сделанное")
async def finish_comment(
    scenario_id: UUID, comment_id: UUID, body: Done,
    who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("comments")
    await who.scenario(db, scenario_id, write=True)
    row = await _comment(db, scenario_id, comment_id)
    await todo_links.replace(db, row, [(link.kind, link.id) for link in body.links])
    if body.answer.strip():
        row.answer = body.answer.strip()
    row.is_done = True
    row.done_at = datetime.now(timezone.utc)
    row.done_by = who.token.name
    db.add(_journal(who, scenario_id, "comments", {"id": row.id, "name": row.text[:80]}, "comment_done"))
    await db.commit()
    return (await todo_links.external(db, [row]))[0]


# ── объекты ───────────────────────────────────────────────────────────────────

@asynccontextmanager
async def _live(db: AsyncSession, scenario_id: UUID, kind: str):
    """Правка запущенной игры: в очереди стола, а после записи стол узнаёт о ней."""
    async with live_queue(db, [scenario_id]):
        yield
        await notify_session_snapshot_entity_change(db, scenario_id, LIVE_FIELDS[kind])


@api.get("/scenarios/{scenario_id}/{kind}", summary="Список объектов")
async def list_objects(
    scenario_id: UUID, kind: KindName,
    q: str = Query("", description="Часть имени"), tag: str = Query("", description="Ключ тега"),
    full: bool = Query(False, description="Отдать объекты целиком, а не только имена"),
    limit: int = Query(100, ge=1, le=200), offset: int = Query(0, ge=0),
    who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("read")
    await who.scenario(db, scenario_id)
    rows, total = await objects.listing(db, scenario_id, kind, query=q, tag=tag, limit=limit, offset=offset)
    if not full:
        short = ("id", "name", "tags", "version", "parent_location_id", "parent_note_id", "location_id", "owner")
        rows = [{k: row[k] for k in short if k in row} for row in rows]
    return {"total": total, "items": rows}


@api.get("/scenarios/{scenario_id}/{kind}/{object_id}", summary="Объект целиком")
async def get_object(
    scenario_id: UUID, kind: KindName, object_id: UUID,
    who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("read")
    await who.scenario(db, scenario_id)
    return await objects.get(db, scenario_id, kind, object_id)


@api.post("/scenarios/{scenario_id}/{kind}", status_code=201, summary="Создать объект")
async def create_object(
    scenario_id: UUID, kind: KindName, body: Fields,
    who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("write")
    await who.scenario(db, scenario_id, write=True)
    async with _live(db, scenario_id, kind):
        made = await objects.create(db, scenario_id, kind, body.given())
        db.add(_journal(who, scenario_id, kind, made, "create"))
        await db.commit()
    return made


@api.patch("/scenarios/{scenario_id}/{kind}/{object_id}", summary="Изменить переданные поля")
async def patch_object(
    scenario_id: UUID, kind: KindName, object_id: UUID, body: Patch,
    who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("write")
    await who.scenario(db, scenario_id, write=True)
    async with _live(db, scenario_id, kind):
        before, after = await objects.update(
            db, scenario_id, kind, object_id, body.given(),
            version=body.version, add_tags=body.add_tags, remove_tags=body.remove_tags)
        old, new = objects.changed_fields(before, after)
        if new:
            db.add(_journal(who, scenario_id, kind, after, "update", old, new))
        await db.commit()
    return after


@api.put("/scenarios/{scenario_id}/{kind}/{object_id}/images/{slot}", summary="Загрузить картинку")
async def put_image(
    scenario_id: UUID, kind: KindName, object_id: UUID, slot: Literal["icon", "img", "map"],
    file: UploadFile = File(...), who: Caller = Depends(caller), db: AsyncSession = Depends(get_db),
) -> dict[str, Any]:
    who.need("write")
    await who.scenario(db, scenario_id, write=True)
    spec = objects.kind_of(kind)
    if slot not in spec.images:
        raise HTTPException(422, f"У {kind} нет картинки {slot}. Есть: {', '.join(spec.images) or 'никаких'}")
    before = await objects.get(db, scenario_id, kind, object_id)
    # Файл пишем до очереди: стол не должен ждать загрузку картинки.
    url = await save_picture(file, f"{FOLDERS[kind]}/{slot}", str(object_id))
    async with _live(db, scenario_id, kind):
        row = await db.get(spec.model, object_id)
        setattr(row, f"{slot}_url", url)
        db.add(_journal(who, scenario_id, kind, before, "image",
                        {f"{slot}_url": before[f"{slot}_url"]}, {f"{slot}_url": url}))
        await db.commit()
    return await objects.get(db, scenario_id, kind, object_id)
