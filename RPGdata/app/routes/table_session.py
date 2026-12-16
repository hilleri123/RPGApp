"""Записи стола и пропуск к сервису, который управляет комнатой (`go/cmd/table`)."""

from __future__ import annotations

from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException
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
from app.services.transcript import transcript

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


def _public(run: dict, marks, names: dict, recap: models.TableRecap | None) -> dict:
    return {
        "id": run["id"],
        "created_at": run["created_at"],
        "room_url": run["room_url"],
        "status": run["status"],
        "status_label": _status_label(run["status"]),
        "status_detail": run["detail"] or None,
        "stats": svc.recording_stats(run),
        "joined_at": run["joined_at"],
        "left_at": run["left_at"],
        "participants": [{**row, "bind_label": svc.bind_label(row, names)} for row in run["participants"]],
        "utterances": [
            {
                "id": row["id"],
                "participant_id": row["participant_id"],
                "text": row["text"],
                "confidence": row["confidence"],
                "real_started_at": row["started_at"],
                "real_ended_at": row["ended_at"],
                "game_time": svc.game_time_at(marks, svc.moment(row["started_at"])),
            }
            for row in run["utterances"]
        ],
        "music": run["music"],
        "recap": None if recap is None else {
            "id": recap.id,
            "text": recap.text,
            "images": recap.images or [],
            "created_at": recap.created_at,
        },
    }


async def _views(db: AsyncSession, session_ids: list[UUID]) -> dict[UUID, list[dict]]:
    """Записи игр так, как их видит мастер: с именами персонажей и игровым временем."""
    recorded = await transcript.runs(session_ids)
    runs = [run for rows in recorded.values() for run in rows]
    names = await svc.character_names(db, runs)
    recaps: dict[UUID, models.TableRecap] = {}
    for recap in (await db.execute(
        select(models.TableRecap)
        .where(models.TableRecap.run_id.in_([UUID(run["id"]) for run in runs]))
        .order_by(models.TableRecap.created_at.asc())
    )).scalars():
        recaps[recap.run_id] = recap  # остаётся последний
    views = {}
    for session_id, rows in recorded.items():
        marks = await svc.marks_for_session(db, session_id)
        views[session_id] = [_public(run, marks, names, recaps.get(UUID(run["id"]))) for run in rows]
    return views


@router.get("/sessions/{session_id}/table/runs")
async def list_runs(
    session_id: UUID,
    user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    await _owned_session(session_id, user, db)
    return (await _views(db, [session_id])).get(session_id, [])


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
    sessions = await svc.approaches_for(db, scenario_id)
    views = await _views(db, [session.id for session in sessions])
    return {"approaches": [
        {
            "id": session.id,
            "name": session.name,
            "created_at": session.created_at,
            "runs": views.get(session.id, []),
        }
        for session in sessions
    ]}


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
    session = await _owned_session(session_id, user, db)
    runs = (await transcript.runs([session_id])).get(session_id)
    if not runs:
        raise HTTPException(status_code=404, detail="Записи ещё нет")
    recap = await build_recap(db, session, runs[-1])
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
