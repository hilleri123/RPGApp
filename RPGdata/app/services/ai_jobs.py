"""Работа для помощника: речь и пересказы считает машина мастера, сервер только хранит.

Помощник сам приходит за работой. Взятое закрепляется за ним на срок аренды: если он
упал или его выключили, работа вернётся в очередь. После MAX_ATTEMPTS неудач она больше
не предлагается, и отчёт собирается без неё.
"""

from __future__ import annotations

import logging
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from uuid import UUID

from sqlalchemy import and_, or_, select, update
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.infrastructure.settings import settings
from app.services.table_session import game_time_at, marks_for_session

logger = logging.getLogger(__name__)

SEGMENT_LEASE = timedelta(minutes=20)
RECAP_LEASE = timedelta(minutes=30)
MAX_ATTEMPTS = 3
SEEN_KEY = "ai_worker:seen"


@dataclass
class Phrase:
    text: str
    start_ms: int
    end_ms: int
    confidence: float | None = None


class JobGone(Exception):
    """Работу уже сдали, вернули в очередь или удалили: этот результат не ждут."""


def enabled() -> bool:
    """Помощник вообще заведён на этом сервере. Нет — ждать нечего."""
    return bool(settings.ai_worker_token)


def _now() -> datetime:
    return datetime.now(timezone.utc)


# ── Помощник в сети ─────────────────────────────────────────────────────────


async def mark_seen() -> None:
    # Импорт здесь: redis_service тянет менеджеры, а сборщик PDF живёт без них.
    from app.infrastructure.redis_service import redis_client

    try:
        await redis_client.set(SEEN_KEY, _now().isoformat())
    except Exception:
        logger.exception("ai worker: could not store the last visit")


async def last_seen() -> str | None:
    from app.infrastructure.redis_service import redis_client

    try:
        return await redis_client.get(SEEN_KEY)
    except Exception:
        return None


# ── Речь ────────────────────────────────────────────────────────────────────


async def claim_segment(db: AsyncSession) -> models.TableSegment | None:
    segment, lease_over = models.TableSegment, _now() - SEGMENT_LEASE
    abandoned = and_(
        segment.status == "transcribing",
        or_(segment.claimed_at.is_(None), segment.claimed_at < lease_over),
    )
    # Помощник трижды взял кусок и не вернул ничего: дело в куске.
    given_up = (await db.execute(
        select(segment).where(abandoned, segment.attempts >= MAX_ATTEMPTS).with_for_update(skip_locked=True)
    )).scalars().all()
    for row in given_up:
        row.status = "error"
        row.error = row.error or "Помощник не справился с записью"
        await _settle_table(db, row)

    row = (await db.execute(
        select(segment)
        .where(or_(segment.status == "pending", abandoned), segment.attempts < MAX_ATTEMPTS)
        .order_by(segment.attempts, segment.real_started_at)
        .limit(1)
        .with_for_update(skip_locked=True)
    )).scalars().first()
    if row is not None:
        row.status = "transcribing"
        row.claimed_at = _now()
        row.attempts += 1
    await db.commit()
    return row


async def _claimed_segment(db: AsyncSession, segment_id: UUID) -> models.TableSegment:
    row = (await db.execute(
        select(models.TableSegment).where(models.TableSegment.id == segment_id).with_for_update()
    )).scalars().first()
    if row is None or row.status != "transcribing":
        raise JobGone
    return row


async def store_phrases(db: AsyncSession, segment_id: UUID, phrases: list[Phrase], provider: str) -> None:
    segment = await _claimed_segment(db, segment_id)
    table = await db.get(models.TableSession, segment.table_session_id)
    marks = await marks_for_session(db, table.game_session_id)
    for phrase in phrases:
        start = segment.real_started_at + timedelta(milliseconds=max(phrase.start_ms, 0))
        end = segment.real_started_at + timedelta(milliseconds=max(phrase.end_ms, phrase.start_ms, 0))
        db.add(models.TableUtterance(
            table_session_id=segment.table_session_id,
            segment_id=segment.id,
            participant_id=segment.participant_id,
            text=phrase.text,
            confidence=phrase.confidence,
            real_started_at=start,
            real_ended_at=end,
            game_time=game_time_at(marks, start),
            provider=provider,
        ))
    segment.status = "ready"
    segment.error = None
    await _settle_table(db, segment)
    await db.commit()


async def fail_segment(db: AsyncSession, segment_id: UUID, error: str) -> None:
    segment = await _claimed_segment(db, segment_id)
    segment.status = "error" if segment.attempts >= MAX_ATTEMPTS else "pending"
    segment.error = error[:2000]
    await _settle_table(db, segment)
    await db.commit()


async def release_segment(db: AsyncSession, segment_id: UUID) -> None:
    """Помощник остановлен посреди работы: попытка не считается."""
    segment = await _claimed_segment(db, segment_id)
    segment.status = "pending"
    segment.claimed_at = None
    segment.attempts = max(segment.attempts - 1, 0)
    await db.commit()


async def _settle_table(db: AsyncSession, segment: models.TableSegment) -> None:
    table = await db.get(models.TableSession, segment.table_session_id)
    # Пока запись едет, заход закрывает только сервис стола: распознанного сейчас может быть ещё не всё.
    if table is None or table.status != "transcribing":
        return
    await db.flush()
    pending = (await db.execute(
        select(models.TableSegment.id).where(
            models.TableSegment.table_session_id == table.id,
            models.TableSegment.status.in_(("pending", "transcribing")),
        ).limit(1)
    )).first()
    table.status = "transcribing" if pending else "ready"


# ── Пересказ ────────────────────────────────────────────────────────────────


def recap_settled(report: models.GameReport, now: datetime) -> bool:
    """Пересказ есть, либо его уже не будет."""
    if report.recap is not None:
        return True
    claimed = report.recap_claimed_at
    return report.recap_attempts >= MAX_ATTEMPTS and (claimed is None or claimed < now - RECAP_LEASE)


async def claim_recap(db: AsyncSession) -> models.GameReport | None:
    report = models.GameReport
    row = (await db.execute(
        select(report)
        .where(
            report.status == "recap",
            report.recap.is_(None),
            report.recap_attempts < MAX_ATTEMPTS,
            or_(report.recap_claimed_at.is_(None), report.recap_claimed_at < _now() - RECAP_LEASE),
        )
        .order_by(report.recap_attempts, report.requested_at)
        .limit(1)
        .with_for_update(skip_locked=True)
    )).scalars().first()
    if row is not None:
        row.recap_claimed_at = _now()
        row.recap_attempts += 1
    await db.commit()
    return row


async def finish_recap(
    db: AsyncSession, report_id: UUID, *, text: str | None = None, error: str | None = None
) -> models.GameReport:
    """Текст — готово; ошибка — ещё попытка; ни того ни другого — помощник вернул работу."""
    report = (await db.execute(
        select(models.GameReport).where(models.GameReport.id == report_id).with_for_update()
    )).scalars().first()
    if report is None or report.status != "recap" or report.recap is not None or report.recap_claimed_at is None:
        raise JobGone
    report.recap_claimed_at = None
    if text is not None:
        report.recap = text.strip()
    elif error is not None:
        logger.warning("recap of report %s failed, attempt %s: %s", report.id, report.recap_attempts, error[:500])
    else:
        report.recap_attempts = max(report.recap_attempts - 1, 0)
    await db.commit()
    return report
