"""Распознавание речи: GigaAM-v3.

Модель живёт в отдельном процессе и уходит вместе с ним: иначе её библиотеки держали бы
память и между играми.
"""

from __future__ import annotations

import logging
import subprocess
import time
import wave
from concurrent.futures import ProcessPoolExecutor
from concurrent.futures.process import BrokenProcessPool
from multiprocessing import get_context
from pathlib import Path

logger = logging.getLogger(__name__)

SAMPLE_RATE = 16_000


def phrases_of(segments) -> list[dict]:
    """Фразы модели (секунды) → то, что ждёт сервер (миллисекунды от начала куска)."""
    return [
        {"start_ms": int(s.start * 1000), "end_ms": int(s.end * 1000), "text": s.text.strip()}
        for s in segments
        if s.text.strip()
    ]


def decode(source: Path, target: Path) -> bool:
    """Запись стола → wav для модели. False — звука нет: участник сидел с выключенным микрофоном.

    Пока человек молчит, в запись ничего не пишется, остаётся только скачок времени. Его надо
    превратить обратно в тишину, иначе реплики съедут. Скачки длиннее 10 секунд ffmpeg по
    умолчанию вырезает — отсюда dts_delta_threshold.
    """
    done = subprocess.run([
        "ffmpeg", "-nostdin", "-y", "-v", "error",
        "-dts_delta_threshold", "1000000", "-dts_error_threshold", "1000000",
        "-i", str(source), "-af", "aresample=async=1:first_pts=0", "-ac", "1", "-ar", str(SAMPLE_RATE), str(target),
    ], capture_output=True)
    if done.returncode:
        raise RuntimeError(f"ffmpeg не прочитал запись: {done.stderr.decode(errors='replace')[-500:]}")
    with wave.open(str(target)) as sound:
        return sound.getnframes() > SAMPLE_RATE // 10


_model = None  # заполнена только в процессе модели


def _load(name: str) -> None:
    global _model
    import gigaam

    _model = gigaam.load_model(name)


def _transcribe(sound: str) -> list[dict]:
    return phrases_of(_model.transcribe_longform(sound).segments)


class Recognizer:
    def __init__(self, model_name: str):
        self.model_name = model_name
        self.used_at = 0.0
        self._process: ProcessPoolExecutor | None = None

    @property
    def loaded(self) -> bool:
        return self._process is not None

    def load(self) -> None:
        if self._process is not None:
            return
        logger.info("Загружаю модель речи %s", self.model_name)
        self._process = ProcessPoolExecutor(1, mp_context=get_context("spawn"))
        try:
            self._process.submit(_load, self.model_name).result()
        except BaseException:
            self.unload()
            raise

    def transcribe(self, path: Path) -> list[dict]:
        sound = path.with_suffix(".wav")
        if not decode(path, sound):
            return []
        self.load()
        self.used_at = time.monotonic()
        try:
            return self._process.submit(_transcribe, str(sound)).result()
        except BrokenProcessPool:
            self.unload()
            raise RuntimeError("Распознавание прервано: скорее всего, не хватило памяти") from None

    def unload(self) -> None:
        if self._process is not None:
            self._process.shutdown()
            self._process = None
