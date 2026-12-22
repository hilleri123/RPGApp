import os
from fastapi import FastAPI
from fastapi.responses import JSONResponse
from fastapi.staticfiles import StaticFiles
from fastapi.middleware.cors import CORSMiddleware
from pathlib import Path
from contextlib import asynccontextmanager
import asyncio
from logging.config import dictConfig

from app.infrastructure.database import create_tables, AsyncSessionLocal
from app.infrastructure.settings import settings
from app.routes import routers
from app.infrastructure.redis_service import redis_listener
from app.managers.session.locks import SessionLockTimeout
from app.rules.client import RulesUnavailable
from app.services.card_version import StaleCard
from app.logger import LOG_CONFIG, logger
import app.services.scenario_edited  # noqa: F401  отметка последней правки сценария
from app.services.work_tags import WorkTagsMiddleware  # и хук рабочих тегов и фронтов


@asynccontextmanager
async def lifespan(app: FastAPI):
    listener = asyncio.create_task(redis_listener())

    from app.auth.accounts import push_accounts
    from app.infrastructure import rabbitmq

    # Обычно это доли секунды. Если auth лежит, игра поднимается без него, а перенос продолжается.
    moving = asyncio.create_task(push_accounts())
    await asyncio.wait({moving}, timeout=15)
    from app.services import outbox
    from app.services.change_scheduler import scheduler
    from app.services.table_room import watch_music

    from app.managers.lobby_manager import give_lobbies_a_lifetime

    try:
        await give_lobbies_a_lifetime()
    except Exception:
        logger.exception("lobby lifetime backfill failed")
    from app.services.merge_scenes_off import turn_off_merge_scenes_once

    try:
        if count := await turn_off_merge_scenes_once():
            logger.info("merge_scenes_for_players turned off in %s saved games", count)
    except Exception:
        logger.exception("turning off merge_scenes_for_players failed")
    music = asyncio.create_task(watch_music())
    events = asyncio.create_task(outbox.publisher())
    from app.services.session_live_sync import listen_core_changes

    from_go = asyncio.create_task(listen_core_changes())
    scheduler.start()
    try:
        yield
    finally:
        await scheduler.stop()
        listener.cancel()
        moving.cancel()
        music.cancel()
        events.cancel()
        from_go.cancel()
        await rabbitmq.close()


dictConfig(LOG_CONFIG)

app = FastAPI(
    title="RPG Game API",
    redirect_slashes=False,
    lifespan=lifespan,
    root_path=os.environ.get("ROOT_PATH", '/api')
)


@app.exception_handler(SessionLockTimeout)
async def _table_is_busy(_request, _exc):
    """Очередь стола не дошла за отведённое время: ничего не записано, можно повторить."""
    return JSONResponse({"detail": "За столом сейчас много действий. Повторите через пару секунд."}, status_code=503)


@app.exception_handler(RulesUnavailable)
async def _rules_are_down(_request, exc):
    return JSONResponse({"detail": exc.detail}, status_code=503)


@app.exception_handler(StaleCard)
async def _card_is_stale(_request, _exc):
    return JSONResponse(
        {"detail": "Объект изменился, пока вы его правили. Сохраните ещё раз.", "code": "stale_card"}, status_code=409)


# Configure CORS
# Со allow_credentials=True звёздочка запрещена спецификацией: браузер отбросит
# такой ответ, а где не отбросит — любой сайт сможет ходить в API с куками
# пользователя. Аутентификация здесь целиком на куках, поэтому список явный.
app.add_middleware(WorkTagsMiddleware)
app.add_middleware(
    CORSMiddleware,
    allow_origins=settings.cors_origins,
    allow_credentials=True,
    allow_methods=["*"],
    allow_headers=["*"],
)

# Схему БД накатывает alembic (см. migrate.sh), на старте приложения ничего
# не создаём.

# Include routers
for router in routers:
    app.include_router(router)


# Внешний API мастера живёт отдельным приложением: у него свой вход и свой OpenAPI.
from app.api_v1.app import api as master_api

app.mount("/v1", master_api)


@app.get("/health", include_in_schema=False)
async def health():
    """Liveness для healthcheck в compose. Намеренно не трогает БД и Redis:
    задача — отличить живой процесс от повисшего, а не проверить зависимости."""
    return {"status": "ok"}



MEDIA_ROOT = Path("/app/media")
MEDIA_ROOT.mkdir(parents=True, exist_ok=True)

app.mount("/media", StaticFiles(directory=str(MEDIA_ROOT)), name="media")