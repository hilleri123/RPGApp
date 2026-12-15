"""Распознавание речи: GigaAM-v3 на видеокарте, без неё — на процессоре."""

from __future__ import annotations

import gc
import logging
import subprocess
import wave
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


class Recognizer:
    """Модель грузится, когда появилась первая запись, и выгружается перед пересказом."""

    def __init__(self, model_name: str):
        self.model_name = model_name
        self._model = None

    def load(self) -> None:
        if self._model is None:
            import gigaam

            logger.info("Загружаю модель речи %s", self.model_name)
            self._model = gigaam.load_model(self.model_name)

    def transcribe(self, path: Path) -> list[dict]:
        sound = path.with_suffix(".wav")
        if not decode(path, sound):
            return []
        self.load()
        return phrases_of(self._model.transcribe_longform(str(sound)).segments)

    def unload(self) -> None:
        if self._model is None:
            return
        import torch
        from gigaam.vad_utils import get_vad_model

        self._model = None
        get_vad_model.cache_clear()
        gc.collect()
        if torch.cuda.is_available():
            torch.cuda.empty_cache()
