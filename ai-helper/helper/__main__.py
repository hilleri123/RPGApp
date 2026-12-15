"""Цикл помощника: сначала все записи, потом все пересказы, потом пауза."""

from __future__ import annotations

import argparse
import logging
import tempfile
import time
from pathlib import Path

import httpx

from . import config
from .api import Api
from .asr import Recognizer
from .recap import Ollama, write_recap

logger = logging.getLogger("helper")

IDLE_SECONDS = 15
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
            logger.warning("Пересказы пропускаю: %s", problem)
            return done
        job = api.claim_recap()
        if not job:
            return done
        job_id = job["report_id"]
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


def run_round(api: Api, recognizer: Recognizer, ollama: Ollama) -> int:
    try:
        segments = do_segments(api, recognizer)
    finally:
        recognizer.unload()
    return segments + do_recaps(api, ollama)


def main() -> None:
    parser = argparse.ArgumentParser(prog="helper", description="Распознавание и пересказ игр на этой машине")
    parser.add_argument("--once", action="store_true", help="разобрать накопившееся и выйти")
    args = parser.parse_args()
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(message)s", datefmt="%H:%M:%S")
    logging.getLogger("httpx").setLevel(logging.WARNING)

    cfg = config.load()
    api = Api(cfg.api_url, cfg.token)
    recognizer = Recognizer(cfg.asr_model)
    ollama = Ollama(cfg.ollama_url, cfg.ollama_model)
    logger.info("Сервер: %s", cfg.api_url)
    while True:
        pause = IDLE_SECONDS
        try:
            if run_round(api, recognizer, ollama):
                continue
            if args.once:
                logger.info("Работы нет")
                return
        except httpx.HTTPStatusError as exc:
            code = exc.response.status_code
            if code == 401:
                raise SystemExit("Сервер не принял токен: сверьте AI_WORKER_TOKEN с .env сервера")
            if code == 503 and exc.request.url.path.endswith("/claim"):
                raise SystemExit("На сервере не задан AI_WORKER_TOKEN")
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
