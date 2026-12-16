"""Итоги игры: ход партии для сервиса transcript и готовый PDF для людей."""

from __future__ import annotations

from dataclasses import asdict
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException
from fastapi.responses import Response
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth import get_current_user, require_master
from app.auth.tokens import service
from app.infrastructure.database import get_async_session as get_db
from app.services.game_course import collect
from app.services.transcript import transcript

router = APIRouter(tags=["game-report"])

internal = APIRouter(
    prefix="/internal/games", tags=["game-internal"], dependencies=[Depends(service("games"))],
)

STATUS_LABELS = {
    "": "Не заказан",
    "waiting": "Ждёт распознавания речи",
    "recap": "Ждёт пересказ",
    "building": "Собирается",
    "ready": "Собран",
    "sent": "Отправлен в Telegram",
    "empty": "В игре ничего не произошло",
    "error": "Ошибка",
}


async def _session_for(db: AsyncSession, session_id: UUID, user: models.User, *, master_only: bool) -> models.GameSession:
    gs = await db.get(models.GameSession, session_id)
    if gs is None:
        raise HTTPException(status_code=404, detail="Сессия не найдена")
    if gs.master_id == user.id or user.is_admin:
        return gs
    if not master_only:
        played = (await db.execute(
            select(models.Player.id).where(models.Player.game_session_id == gs.id, models.Player.user_id == user.id)
        )).first()
        if played:
            return gs
    raise HTTPException(status_code=403, detail="Только мастер и игроки этой сессии")


def _public(report: dict) -> dict:
    status = report["status"]
    return {
        "status": status or None,
        "status_label": STATUS_LABELS.get(status, status),
        "has_pdf": bool(report["file_name"]),
        "error": report["error"] or None,
        "built_at": report["built_at"],
        "sent_at": report["sent_at"],
        "worker_seen_at": report["worker_seen_at"],
    }


@router.get("/sessions/{session_id}/report")
async def report_status(
    session_id: UUID,
    user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    await _session_for(db, session_id, user, master_only=False)
    return _public(await transcript.report(session_id))


@router.get("/sessions/{session_id}/report.pdf")
async def report_pdf(
    session_id: UUID,
    user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    await _session_for(db, session_id, user, master_only=False)
    pdf = await transcript.report_pdf(session_id)
    return Response(
        pdf.content, media_type="application/pdf", headers={"Content-Disposition": pdf.headers["Content-Disposition"]})


@router.post("/sessions/{session_id}/report")
async def rebuild_report(
    session_id: UUID,
    now: bool = False,
    user: models.User = Depends(require_master),
    db: AsyncSession = Depends(get_db),
):
    """Пересобрать PDF и разослать заново. now — не ждать помощника, взять то, что есть."""
    gs = await _session_for(db, session_id, user, master_only=True)
    if gs.finished_at is None:
        raise HTTPException(status_code=409, detail="Сессия ещё идёт")
    return _public(await transcript.order_report(session_id, now=now))


@internal.get("/{session_id}/course")
async def game_course(session_id: UUID, db: AsyncSession = Depends(get_db)) -> dict:
    """Ход игры без речи. 410 — игры больше нет, записи можно стирать."""
    gs = await db.get(models.GameSession, session_id)
    if gs is None:
        raise HTTPException(410, "Игры больше нет")
    return asdict(await collect(db, gs))
