"""Ручки помощника: он забирает записи и игры, возвращает расшифровку и пересказ."""

from __future__ import annotations

import hmac
from uuid import UUID

from fastapi import APIRouter, Depends, Header, HTTPException
from fastapi.responses import FileResponse
from pydantic import BaseModel, Field, model_validator
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.infrastructure.database import get_async_session as get_db
from app.infrastructure.settings import settings
from app.services import ai_jobs
from app.services import game_report as reports
from app.services.table_recap import RECAP_SYSTEM
from app.services.table_session import MEDIA_ROOT

PROVIDER = "gigaam"


async def require_worker(authorization: str | None = Header(default=None)) -> None:
    expected = settings.ai_worker_token
    if not expected:
        raise HTTPException(status_code=503, detail="AI_WORKER_TOKEN не задан")
    scheme, _, token = (authorization or "").partition(" ")
    if scheme.lower() != "bearer" or not hmac.compare_digest(token.strip().encode(), expected.encode()):
        raise HTTPException(status_code=401, detail="Неверный токен помощника")
    await ai_jobs.mark_seen()


router = APIRouter(prefix="/internal/ai", tags=["ai-worker"], dependencies=[Depends(require_worker)])


class PhraseIn(BaseModel):
    start_ms: int = 0
    end_ms: int = 0
    text: str = Field(min_length=1)
    confidence: float | None = None


class _Result(BaseModel):
    error: str | None = None
    release: bool = False


class SegmentResult(_Result):
    phrases: list[PhraseIn] | None = None

    @model_validator(mode="after")
    def _one_outcome(self):
        if (self.phrases is not None) + (self.error is not None) + self.release != 1:
            raise ValueError("нужно ровно одно: phrases, error или release")
        return self


class RecapResult(_Result):
    text: str | None = Field(default=None, min_length=1)

    @model_validator(mode="after")
    def _one_outcome(self):
        if (self.text is not None) + (self.error is not None) + self.release != 1:
            raise ValueError("нужно ровно одно: text, error или release")
        return self


def _gone() -> HTTPException:
    return HTTPException(status_code=409, detail="Эту работу уже не ждут")


@router.post("/segments/claim")
async def claim_segment(db: AsyncSession = Depends(get_db)):
    segment = await ai_jobs.claim_segment(db)
    if segment is None:
        return None
    duration = segment.real_ended_at - segment.real_started_at
    return {"id": str(segment.id), "duration_ms": max(int(duration.total_seconds() * 1000), 0)}


@router.get("/segments/{segment_id}/audio")
async def segment_audio(segment_id: UUID, db: AsyncSession = Depends(get_db)):
    segment = await db.get(models.TableSegment, segment_id)
    if segment is None:
        raise HTTPException(status_code=404, detail="Запись не найдена")
    path = (MEDIA_ROOT / segment.file_path).resolve()
    if MEDIA_ROOT.resolve() not in path.parents or not path.is_file():
        raise HTTPException(status_code=404, detail="Файл записи не найден")
    return FileResponse(path, media_type="audio/ogg")


@router.post("/segments/{segment_id}/result")
async def segment_result(segment_id: UUID, body: SegmentResult, db: AsyncSession = Depends(get_db)):
    try:
        if body.phrases is not None:
            phrases = [ai_jobs.Phrase(p.text, p.start_ms, p.end_ms, p.confidence) for p in body.phrases]
            await ai_jobs.store_phrases(db, segment_id, phrases, PROVIDER)
        elif body.error is not None:
            await ai_jobs.fail_segment(db, segment_id, body.error)
        else:
            await ai_jobs.release_segment(db, segment_id)
    except ai_jobs.JobGone:
        raise _gone()
    return {"ok": True}


@router.post("/recaps/claim")
async def claim_recap(db: AsyncSession = Depends(get_db)):
    report = await ai_jobs.claim_recap(db)
    if report is None:
        return None
    gs = await db.get(models.GameSession, report.game_session_id)
    data = await reports.collect(db, gs)
    return {"report_id": str(report.id), "system": RECAP_SYSTEM, "source": reports.recap_source(data.entries)}


@router.post("/recaps/{report_id}/result")
async def recap_result(report_id: UUID, body: RecapResult, db: AsyncSession = Depends(get_db)):
    try:
        report = await ai_jobs.finish_recap(db, report_id, text=body.text, error=body.error)
    except ai_jobs.JobGone:
        raise _gone()
    if report.recap is not None:
        await reports.wake_worker(report.game_session_id)
    return {"ok": True}
