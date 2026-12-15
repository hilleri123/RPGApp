"""Push live session WS updates after REST edits to session scenario snapshots."""

from __future__ import annotations

from uuid import UUID

from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.logger import logger


async def notify_session_snapshot_entity_change(
    db: AsyncSession,
    scenario_id: UUID,
    fields: list[str],
) -> None:
    """Invalidate entity cache and broadcast session_update for active sessions on this snapshot."""
    if not fields:
        return

    scenario = await db.get(models.Scenario, scenario_id)
    if not scenario or not scenario.is_session_snapshot:
        return

    sessions = (
        await db.execute(
            select(models.GameSession).where(
                models.GameSession.scenario_id == scenario_id,
                models.GameSession.is_active == True,
            )
        )
    ).scalars().all()
    if not sessions:
        return

    from app.managers.connection_manager import session_sockets
    from app.managers.session import JOURNAL_FIELDS
    from app.managers.session_manager import session_manager


    for gs in sessions:
        sid = str(gs.id)
        try:
            sm = await session_manager.ensure_manager(sid)
            if not await sm.session_exists():
                continue
            await sm.invalidate_entity_cache()
            extra: list[str] = []
            async with sm.writing():
                if "locations" in fields and hasattr(sm, "sync_subscenes_from_locations"):
                    if await sm.sync_subscenes_from_locations():
                        extra.append("scenes")
                if "notes" in fields and hasattr(sm, "sync_dispatches_after_notes_change"):
                    extra.extend(await sm.sync_dispatches_after_notes_change())
            # Сами объекты уходят журналом. Раньше правка одного НПС слала
            # каждому за столом полные списки НПС и сцен.
            rest = [name for name in dict.fromkeys([*fields, *extra]) if name not in JOURNAL_FIELDS]
            if rest:
                await sm.push_entity_updates(session_sockets(sid), rest)
        except Exception:
            logger.exception("notify_session_snapshot_entity_change failed session=%s", sid)
