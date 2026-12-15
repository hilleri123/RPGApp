"""PDF с итогами игры: скачать и пересобрать."""

from __future__ import annotations

from urllib.parse import quote
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException
from fastapi.responses import FileResponse
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.auth import get_current_user, require_master
from app.infrastructure.database import get_async_session as get_db
from app.services import ai_jobs
from app.services import game_report as svc
from app.services.table_session import MEDIA_ROOT

router = APIRouter(tags=["game-report"])

STATUS_LABELS = {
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


async def _report(db: AsyncSession, session_id: UUID) -> models.GameReport | None:
    return (await db.execute(
        select(models.GameReport).where(models.GameReport.game_session_id == session_id)
    )).scalars().first()


async def _public(report: models.GameReport | None) -> dict:
    worker_seen_at = await ai_jobs.last_seen()
    if report is None:
        return {
            "status": None, "status_label": "Не заказан", "has_pdf": False, "error": None,
            "worker_seen_at": worker_seen_at,
        }
    return {
        "status": report.status,
        "status_label": STATUS_LABELS.get(report.status, report.status),
        "has_pdf": bool(report.file_path),
        "error": report.error,
        "built_at": report.built_at,
        "sent_at": report.sent_at,
        "worker_seen_at": worker_seen_at,
    }


@router.get("/sessions/{session_id}/report")
async def report_status(
    session_id: UUID,
    user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    await _session_for(db, session_id, user, master_only=False)
    return await _public(await _report(db, session_id))


@router.get("/sessions/{session_id}/report.pdf")
async def report_pdf(
    session_id: UUID,
    user: models.User = Depends(get_current_user),
    db: AsyncSession = Depends(get_db),
):
    gs = await _session_for(db, session_id, user, master_only=False)
    report = await _report(db, session_id)
    if report is None or not report.file_path:
        raise HTTPException(status_code=404, detail="PDF ещё не собран")
    path = (MEDIA_ROOT / report.file_path).resolve()
    if MEDIA_ROOT.resolve() not in path.parents or not path.is_file():
        raise HTTPException(status_code=404, detail="PDF не найден")
    name = svc.file_name(svc.ReportData(
        title=gs.name or "игра", scenario="", started_at=svc._aware(gs.created_at), finished_at=None,
        people=[], recap="", entries=[], characters=[], had_speech=False,
    ))
    return FileResponse(
        path,
        media_type="application/pdf",
        headers={"Content-Disposition": f"attachment; filename=\"report.pdf\"; filename*=UTF-8''{quote(name)}"},
    )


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
    report = await svc.request_report(db, gs.id, again=True, skip_ai=now)
    await db.commit()
    await svc.wake_worker(gs.id)
    return await _public(report)
