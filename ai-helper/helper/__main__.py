"""Цикл помощника: сначала все записи, потом все пересказы, потом пауза.

Записи приходят кусками прямо во время игры. Пока они идут, модель остаётся в памяти и
помощник спрашивает чаще; когда игра кончилась, от него остаётся один лёгкий процесс.
"""

from __future__ import annotations

import argparse
import logging
import signal
import sys
import tempfile
import time
from pathlib import Path

import httpx

from . import config
from .api import Api
from .asr import Recognizer
from .recap import Ollama, write_recap

logger = logging.getLogger("helper")

IDLE_SECONDS = 60
GAME_SECONDS = 10
KEEP_MODEL_SECONDS = 5 * 60
OFFLINE_SECONDS = 60


def do_segments(api: Api, recognizer: Recognizer) -> int:
    done = 0
    while job := api.claim_segment():
        job_id = job["id"]
        try:
            # Модель не загрузилась — виновата эта машина, а не запись: вернуть без штрафа.
            recognizer.load()
        except BaseException:
            api.finish("segments", job_id, {"release": True})
            raise
        started = time.monotonic()
        try:
            with tempfile.TemporaryDirectory(prefix="ai-helper-") as folder:
                path = Path(folder) / "segment.ogg"
                api.download_audio(job_id, path)
                phrases = recognizer.transcribe(path)
        except (KeyboardInterrupt, SystemExit, httpx.TransportError):
            _release(api, "segments", job_id)
            raise
        except Exception as exc:
            logger.exception("Запись %s не распознана", job_id)
            api.finish("segments", job_id, {"error": str(exc)[:1000] or type(exc).__name__})
            continue
        api.finish("segments", job_id, {"phrases": phrases})
        done += 1
        logger.info(
            "Запись %s: %.0f с звука, фраз %d, заняло %.1f с",
            job_id, job["duration_ms"] / 1000, len(phrases), time.monotonic() - started,
        )
    return done


def do_recaps(api: Api, ollama: Ollama) -> int:
    done = 0
    while True:
        if problem := ollama.problem():
            if problem != ollama.reported:
                logger.warning("Пересказы пропускаю: %s", problem)
            ollama.reported = problem
            return done
        ollama.reported = None
        job = api.claim_recap()
        if not job:
            return done
        job_id = job["id"]
        started = time.monotonic()
        try:
            text = write_recap(ollama.chat, job["system"], job["source"])
        except (KeyboardInterrupt, SystemExit, httpx.TransportError):
            _release(api, "recaps", job_id)
            raise
        except Exception as exc:
            logger.exception("Игра %s не пересказана", job_id)
            api.finish("recaps", job_id, {"error": str(exc)[:1000] or type(exc).__name__})
            continue
        api.finish("recaps", job_id, {"text": text})
        done += 1
        logger.info(
            "Игра %s: %d символов на входе, %d в пересказе, заняло %.0f с",
            job_id, len(job["source"]), len(text), time.monotonic() - started,
        )


def _release(api: Api, kind: str, job_id: str) -> None:
    try:
        api.finish(kind, job_id, {"release": True})
    except httpx.HTTPError:
        pass  # сервер сам вернёт работу в очередь, когда выйдет срок


def pause_after(recognizer: Recognizer, now: float) -> int:
    """Работы нет: сколько ждать до следующего вопроса. Модель, которая давно молчит, выгружается."""
    if not recognizer.loaded:
        return IDLE_SECONDS
    if now - recognizer.used_at < KEEP_MODEL_SECONDS:
        return GAME_SECONDS
    logger.info("Записей больше нет, выгружаю модель речи")
    recognizer.unload()
    return IDLE_SECONDS


def main() -> None:
    parser = argparse.ArgumentParser(prog="helper", description="Распознавание и пересказ игр на этой машине")
    parser.add_argument("--once", action="store_true", help="разобрать накопившееся и выйти")
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(message)s", datefmt="%H:%M:%S")
    logging.getLogger("httpx").setLevel(logging.WARNING)

    # Docker останавливает контейнер этим сигналом: взятую работу надо успеть вернуть.
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))

    cfg = config.load()
    api = Api(cfg.api_url, cfg.token)
    recognizer = Recognizer(cfg.asr_model)
    ollama = Ollama(cfg.ollama_url, cfg.ollama_model)
    logger.info("Сервер: %s", cfg.api_url)
    while True:
        try:
            if do_segments(api, recognizer) + do_recaps(api, ollama):
                continue
            if args.once:
                logger.info("Работы нет")
                recognizer.unload()
                return
            pause = pause_after(recognizer, time.monotonic())
        except httpx.HTTPStatusError as exc:
            code = exc.response.status_code
            if code == 401:
                raise SystemExit("Сервер не принял токен: сверьте AI_WORKER_TOKEN с .env сервера")
            if args.once:
                raise
            logger.warning("Сервер ответил %s, повторю через минуту", code)
            pause = OFFLINE_SECONDS
        except httpx.TransportError as exc:
            if args.once:
                raise SystemExit(f"Нет связи: {exc}")
            logger.warning("Нет связи (%s), повторю через минуту", exc)
            pause = OFFLINE_SECONDS
        except KeyboardInterrupt:
            logger.info("Остановлен")
            return
        except Exception:
            if args.once:
                raise
            logger.exception("Сбой, повторю через минуту")
            pause = OFFLINE_SECONDS
        try:
            time.sleep(pause)
        except KeyboardInterrupt:
            return


if __name__ == "__main__":
    main()
