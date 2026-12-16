"""Записи стола и пропуск к сервису, который управляет комнатой (`go/cmd/table`)."""

from __future__ import annotations

from datetime import datetime
from typing import Literal
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, Request
from fastapi.responses import Response
from pydantic import BaseModel, Field
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth import require_master
from app.auth.client import auth_client
from app.auth.tokens import service
from app.infrastructure.database import get_async_session as get_db
from app.infrastructure.settings import settings
from app.logger import logger
from app.services import table_room
from app.services import table_session as svc
from app.services.table_recap import build_recap

router = APIRouter(tags=["table"])

internal = APIRouter(
    prefix="/internal/tables",
    tags=["table-internal"],
    dependencies=[Depends(service("table"))],
)


class Ticket(BaseModel):
    """Адрес сервиса стола и пропуск в одну комнату."""
    url: str
    token: str
    expires_in: int


class RoomIn(BaseModel):
    music: bool = False
    room_url: str = ""
    password: str = ""


class StateIn(BaseModel):
    rooms: dict[str, RoomIn] = Field(max_length=200)


class ParticipantIn(BaseModel):
    id: UUID
    jitsi_id: str
    display_name: str = ""
    # «master», «character:<id>», «observer:<код>» или пусто.
    bind: str = Field("", pattern=r"^$|^master$|^observer:.+$|^character:[0-9a-fA-F-]{36}$")


class MusicSpanIn(BaseModel):
    id: UUID
    path: str
    started_at: datetime
    ended_at: datetime
    position_start: float = 0
    position_end: float = 0


class RunIn(BaseModel):
    label: str = Field(pattern=r"^session:[0-9a-fA-F-]{36}$")
    room_url: str
    status: Literal["joining", "lobby", "live", "stopping", "ready", "error"]
    detail: str = ""
    created_at: datetime
    joined_at: datetime | None = None
    left_at: datetime | None = None
    segments_waiting: int = 0
    participants: list[ParticipantIn] = []
    music: list[MusicSpanIn] = []


def _status_label(status: str) -> str:
    return {
        "joining": "подключается",
        "live": "в комнате",
        "lobby": "ждёт в лобби",
        "stopping": "выходит",
        "idle": "не подключён",
        "transcribing": "распознавание",
        "ready": "готово",
        "error": "ошибка",
    }.get(status, status)


async def _owned_session(
    session_id: UUID,
    user: models.User,
    db: AsyncSession,
) -> models.GameSession:
    row = await db.get(models.GameSession, session_id)
    if row is None:
        raise HTTPException(status_code=404, detail="Сессия не найдена")
    if row.master_id != user.id and not user.is_admin:
        raise HTTPException(status_code=403, detail="Только мастер этой сессии")
    return row


def _bind(row) -> str:
    """Кто это в игре — той же строкой, какой это хранит сервис стола."""
    value = {"character": row.character_id, "observer": row.observer_code}.get(row.bind_kind)
    return f"{row.bind_kind}:{value}" if value else (row.bind_kind if row.bind_kind == "master" else "")


def _bind_label(row, names: dict) -> str:
    kind = getattr(row, "bind_kind", "") or ""
    if kind == "master":
        return "Мастер"
    if kind == "observer" and row.observer_code:
        return f"Наблюдатель {row.observer_code}"
    if row.character_id and names.get(row.character_id):
        return names[row.character_id]
    return ""


def _public(table: models.TableSession, participants, utterances, recap, stats=None, names=None, music=None) -> dict:
    labels = names or {}
    return {
        "id": table.id,
        "created_at": table.created_at,
        "room_url": table.room_url,
        "status": table.status,
        "status_label": _status_label(table.status),
        "status_detail": table.status_detail,
        "stats": stats or {"bytes": 0, "participants": []},
        "joined_at": table.joined_at,
        "left_at": table.left_at,
        "participants": [
            {
                "id": row.id,
                "jitsi_id": row.jitsi_id,
                "display_name": row.display_name,
                "bind": _bind(row),
                "bind_label": _bind_label(row, labels),
            }
            for row in participants
        ],
        "utterances": [
            {
                "id": row.id,
                "participant_id": row.participant_id,
                "text": row.text,
                "confidence": row.confidence,
                "real_started_at": row.real_started_at,
                "real_ended_at": row.real_ended_at,
                "game_time": row.game_time,
                "provider": row.provider,
            }
            for row in utterances
        ],
        "music": [
            {
                "path": row.path,
                "started_at": row.started_at,
                "ended_at": row.ended_at,
                "position_start": row.position_start,
                "position_end": row.position_end,
            }
            for row in (music or [])
        ],
        "recap": None if recap is None else {
            "id": recap.id,
            "text": recap.text,
            "images": recap.images or [],
            "created_at": recap.created_at,
        },
    }


async def _character_names(db: AsyncSession, participants) -> dict:
    ids = [row.character_id for row in participants if row.character_id]
    if not ids:
        return {}
    rows = (await db.execute(
        select(models.PlayerCharacter).where(models.PlayerCharacter.id.in_(ids))
    )).scalars().all()
    return {row.id: row.name for row in rows}


async def _run_view(db: AsyncSession, table: models.TableSession) -> dict:
    participants = await svc.participants_of(db, table.id)
    return _public(
        table,
        participants,
        await svc.utterances_of(db, table.id),
        await _latest_recap(db, table.id),
        await svc.recording_stats(db, table.id, participants),
        await _character_names(db, participants),
        await _music_of(db, table.id),
    )


async def _music_of(db: AsyncSession, table_id: UUID) -> list[models.TableMusicSpan]:
    return list((await db.execute(
        select(models.TableMusicSpan)
        .where(models.TableMusicSpan.table_session_id == table_id)
        .order_by(models.TableMusicSpan.started_at.asc())
    )).scalars().all())


async def _latest_recap(db: AsyncSession, table_id: UUID) -> models.TableRecap | None:
    return (await db.execute(
        select(models.TableRecap)
        .where(models.TableRecap.table_session_id == table_id)
        .order_by(models.TableRecap.created_at.desc())
    )).scalars().first()


@router.get("/sessions/{session_id}/table/runs")
async def list_runs(
    session_id: UUID,
    user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    await _owned_session(session_id, user, db)
    return [await _run_view(db, table) for table in await svc.tables_of(db, session_id)]


@router.get("/scenarios/{scenario_id}/table-archive")
async def table_archive(
    scenario_id: UUID,
    user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    from app.routes.scenarios.access import require_scenario_access
    from app.auth.permissions import PERM_READ

    scenario = await db.get(models.Scenario, scenario_id)
    if scenario is None:
        raise HTTPException(status_code=404, detail="Сценарий не найден")
    await require_scenario_access(db, user, scenario, PERM_READ)
    approaches = []
    for session in await svc.approaches_for(db, scenario_id):
        approaches.append({
            "id": session.id,
            "name": session.name,
            "created_at": session.created_at,
            "runs": [await _run_view(db, table) for table in await svc.tables_of(db, session.id)],
        })
    return {"approaches": approaches}


@router.get("/scenarios/{scenario_id}/approaches/{session_id}/pack")
async def approach_pack(
    scenario_id: UUID,
    session_id: UUID,
    user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    from urllib.parse import quote

    from app.auth.permissions import PERM_READ
    from app.routes.scenarios.access import require_scenario_access
    from app.services.approach_pack import build_approach_zip

    scenario = await db.get(models.Scenario, scenario_id)
    if scenario is None:
        raise HTTPException(status_code=404, detail="Сценарий не найден")
    await require_scenario_access(db, user, scenario, PERM_READ)
    session = await db.get(models.GameSession, session_id)
    if session is None or scenario_id not in {session.scenario_id, session.launched_scenario_id}:
        raise HTTPException(status_code=404, detail="Подход не найден")
    payload, filename = await build_approach_zip(db, session)
    disposition = f"attachment; filename=\"approach.zip\"; filename*=UTF-8''{quote(filename)}"
    return Response(content=payload, media_type="application/zip", headers={"Content-Disposition": disposition})


@router.post("/sessions/{session_id}/table/recap")
async def create_recap(
    session_id: UUID,
    user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    await _owned_session(session_id, user, db)
    table = await svc.latest_table(db, session_id)
    if table is None:
        raise HTTPException(status_code=404, detail="Записи ещё нет")
    recap = await build_recap(db, table)
    await db.commit()
    return {"id": recap.id, "text": recap.text, "images": recap.images or []}


async def _lobby_master(lobby_id: UUID, user: models.User):
    from app.managers import lobby_manager

    manager = lobby_manager[str(lobby_id)]
    if not await manager.lobby_exists():
        raise HTTPException(status_code=404, detail="Лобби не найдено")
    if not await manager.is_master(user):
        raise HTTPException(status_code=403, detail="Только мастер лобби")
    return manager


async def _ticket(user: models.User, room: str, *, keep: bool) -> Ticket:
    done = await auth_client.call("POST", "/tickets", {"account_id": str(user.id), "room": room, "keep": keep})
    return Ticket(url=settings.table_public_url, **done)


@router.post("/sessions/{session_id}/table/ticket", response_model=Ticket)
async def session_ticket(
    session_id: UUID, user: models.User = Depends(require_master), db: AsyncSession = Depends(get_db),
):
    session = await _owned_session(session_id, user, db)
    if not session.is_active:
        raise HTTPException(409, "Игра закончена")
    return await _ticket(user, f"session:{session_id}", keep=True)


@router.post("/lobbies/{lobby_id}/table/ticket", response_model=Ticket)
async def lobby_ticket(lobby_id: UUID, user: models.User = Depends(require_master)):
    await _lobby_master(lobby_id, user)
    return await _ticket(user, f"lobby:{lobby_id}", keep=False)


# ── Ручки сервиса стола ─────────────────────────────────────────────────────


@internal.post("/state")
async def rooms_state(body: StateIn) -> dict[str, dict]:
    states = {}
    for label, room in body.rooms.items():
        try:
            states[label] = await table_room.room_state(label, **room.model_dump())
        except Exception:
            # Одна сломанная игра не оставляет без ответа остальные столы.
            logger.exception("не узнать, что с комнатой %s", label)
    return states


@internal.put("/runs/{run_id}")
async def receive_run(run_id: UUID, body: RunIn, db: AsyncSession = Depends(get_db)) -> dict[str, bool]:
    try:
        await svc.receive_run(db, run_id, body)
    except svc.Gone:
        raise HTTPException(410, "Запись больше не нужна") from None
    await db.commit()
    return {"ok": True}


@internal.put("/runs/{run_id}/segments/{segment_id}")
async def receive_segment(
    run_id: UUID, segment_id: UUID, participant_id: UUID, started_at: datetime, ended_at: datetime,
    request: Request, db: AsyncSession = Depends(get_db),
) -> dict[str, str]:
    try:
        digest = await svc.receive_segment(
            db, run_id, segment_id, participant_id, started_at, ended_at, request.stream())
    except svc.Gone:
        raise HTTPException(410, "Запись больше не нужна") from None
    except LookupError:
        raise HTTPException(409, "Сначала пришлите участника") from None
    except svc.SegmentTooLarge:
        raise HTTPException(413, "Кусок записи больше 40 МБ") from None
    await db.commit()
    return {"sha256": digest}
