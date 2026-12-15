"""Настройки из ai-helper/.env; переменные окружения важнее файла."""

from __future__ import annotations

import os
from dataclasses import dataclass
from pathlib import Path

ENV_FILE = Path(__file__).resolve().parents[1] / ".env"


@dataclass(frozen=True)
class Config:
    api_url: str
    token: str
    asr_model: str
    ollama_url: str
    ollama_model: str


def read_env_file(path: Path) -> dict[str, str]:
    values: dict[str, str] = {}
    if not path.is_file():
        return values
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line or line.startswith("#") or "=" not in line:
            continue
        key, value = line.split("=", 1)
        values[key.strip()] = value.strip().strip("\"'")
    return values


def load(path: Path = ENV_FILE) -> Config:
    values = {**read_env_file(path), **{k: v for k, v in os.environ.items() if v}}
    token = values.get("AI_WORKER_TOKEN", "")
    if not token:
        raise SystemExit("Не задан AI_WORKER_TOKEN: впишите его в ai-helper/.env")
    return Config(
        api_url=(values.get("RPG_API_URL") or "https://testapp-shurik.dev/api").rstrip("/"),
        token=token,
        asr_model=values.get("ASR_MODEL") or "v3_e2e_rnnt",
        ollama_url=(values.get("OLLAMA_URL") or "http://localhost:11434").rstrip("/"),
        ollama_model=values.get("OLLAMA_MODEL") or "hf.co/ai-sage/GigaChat3.1-10B-A1.8B-GGUF:Q4_K_M",
    )
