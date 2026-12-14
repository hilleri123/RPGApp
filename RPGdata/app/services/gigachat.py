"""GigaChat: распознавание речи за столом (GigaChat Audio) и пересказ игры.

Один клиент на всё. Токен OAuth живёт 30 минут, держим его 25. TLS у Сбера выдан
корнем Минцифры, поэтому к обычным корням добавляется certs/russian_trusted_ca.pem.

Настройки:
    GIGACHAT_AUTH_KEY     ключ авторизации из кабинета (Base64 «client_id:secret»)
    GIGACHAT_SCOPE        GIGACHAT_API_PERS | GIGACHAT_API_B2B | GIGACHAT_API_CORP
    GIGACHAT_AUDIO_MODEL  модель, которая слушает звук (по умолчанию GigaChat-2-Max)
    GIGACHAT_TEXT_MODEL   модель пересказа (по умолчанию GigaChat-2-Max)
    GIGACHAT_BASE_URL     https://api.giga.chat/v1
"""

from __future__ import annotations

import json
import os
import re
import ssl
import threading
import time
import uuid
from dataclasses import dataclass
from pathlib import Path

import certifi
import httpx

OAUTH_URL = "https://ngw.devices.sberbank.ru:9443/api/v2/oauth"
DEFAULT_BASE_URL = "https://api.giga.chat/v1"
CA_FILE = Path(__file__).resolve().parents[2] / "certs" / "russian_trusted_ca.pem"
# GigaChat принимает до 35 МБ аудио в одном запросе.
MAX_AUDIO_BYTES = 35 * 1024 * 1024

TRANSCRIBE_PROMPT = (
    "Это запись одного игрока за столом настольной ролевой игры, на русском языке. "
    "Расшифруй речь дословно, ничего не добавляя и не пересказывая. "
    "Ответь только JSON-массивом без пояснений: "
    '[{"start": секунды от начала записи, "end": секунды, "text": "фраза"}]. '
    "Если речи нет, ответь []."
)


class GigaChatError(RuntimeError):
    pass


@dataclass
class Phrase:
    text: str
    start_ms: int
    end_ms: int
    confidence: float | None = None


def configured() -> bool:
    return bool(os.getenv("GIGACHAT_AUTH_KEY"))


def base_url() -> str:
    return (os.getenv("GIGACHAT_BASE_URL") or DEFAULT_BASE_URL).rstrip("/")


def audio_model() -> str:
    return os.getenv("GIGACHAT_AUDIO_MODEL") or "GigaChat-2-Max"


def text_model() -> str:
    return os.getenv("GIGACHAT_TEXT_MODEL") or "GigaChat-2-Max"


def _ssl_context() -> ssl.SSLContext:
    context = ssl.create_default_context(cafile=certifi.where())
    if CA_FILE.is_file():
        context.load_verify_locations(cafile=str(CA_FILE))
    return context


_token_lock = threading.Lock()
_token: tuple[str, float] | None = None


def _client(timeout: float = 120) -> httpx.Client:
    return httpx.Client(verify=_ssl_context(), timeout=timeout)


def access_token(force: bool = False) -> str:
    global _token
    key = os.getenv("GIGACHAT_AUTH_KEY")
    if not key:
        raise GigaChatError("GIGACHAT_AUTH_KEY не задан")
    with _token_lock:
        if not force and _token and _token[1] > time.monotonic():
            return _token[0]
        with _client(30) as client:
            response = client.post(
                OAUTH_URL,
                headers={
                    "Authorization": f"Basic {key}",
                    "RqUID": str(uuid.uuid4()),
                    "Accept": "application/json",
                    "Content-Type": "application/x-www-form-urlencoded",
                },
                data={"scope": os.getenv("GIGACHAT_SCOPE") or "GIGACHAT_API_PERS"},
            )
        if response.status_code >= 300:
            raise GigaChatError(f"GigaChat OAuth {response.status_code}: {response.text[:300]}")
        token = response.json().get("access_token")
        if not token:
            raise GigaChatError("GigaChat не выдал токен")
        _token = (token, time.monotonic() + 25 * 60)
        return token


def _request(method: str, path: str, **kwargs) -> httpx.Response:
    extra = kwargs.pop("headers", {})
    for attempt in range(2):
        headers = {"Authorization": f"Bearer {access_token(force=attempt > 0)}", "Accept": "application/json", **extra}
        if attempt > 0:
            # Повтор с новым токеном: файл читается заново с начала.
            for item in (kwargs.get("files") or {}).values():
                item[1].seek(0)
        with _client() as client:
            response = client.request(method, base_url() + path, headers=headers, **kwargs)
        if response.status_code == 401 and attempt == 0:
            continue
        if response.status_code >= 300:
            raise GigaChatError(f"GigaChat {path} {response.status_code}: {response.text[:300]}")
        return response
    raise GigaChatError("GigaChat отклонил токен")


def upload_file(path: Path, mime: str = "audio/x-ogg") -> str:
    """Положить файл в хранилище GigaChat. Файл отдаётся потоком, не читается в память."""
    with path.open("rb") as handle:
        response = _request(
            "POST",
            "/files",
            files={"file": (path.name, handle, mime)},
            data={"purpose": "general"},
        )
    file_id = response.json().get("id")
    if not file_id:
        raise GigaChatError("GigaChat не вернул id файла")
    return file_id


def delete_file(file_id: str) -> None:
    try:
        _request("POST", f"/files/{file_id}/delete")
    except Exception:
        pass


def chat(messages: list[dict], model: str | None = None, temperature: float = 0.2) -> str:
    response = _request(
        "POST",
        "/chat/completions",
        json={"model": model or text_model(), "messages": messages, "temperature": temperature},
    )
    choices = response.json().get("choices") or []
    if not choices:
        raise GigaChatError("GigaChat не вернул ответ")
    return ((choices[0].get("message") or {}).get("content") or "").strip()


_JSON_ARRAY = re.compile(r"\[.*\]", re.S)


def parse_phrases(answer: str, duration_ms: int) -> list[Phrase]:
    """Ответ модели → фразы. Время зажимается в границы куска.

    Если модель ответила не JSON, весь ответ — одна фраза на весь кусок: текст
    важнее точного времени, а выдумывать время мы не будем.
    """
    answer = (answer or "").strip()
    if not answer:
        return []
    match = _JSON_ARRAY.search(answer)
    rows = None
    if match:
        try:
            rows = json.loads(match.group(0))
        except ValueError:
            rows = None
    if not isinstance(rows, list):
        text = answer.strip("` \n")
        return [Phrase(text=text, start_ms=0, end_ms=duration_ms)] if text else []
    phrases: list[Phrase] = []
    for row in rows:
        if not isinstance(row, dict):
            continue
        text = str(row.get("text") or "").strip()
        if not text:
            continue
        start = _seconds_to_ms(row.get("start"), 0, duration_ms)
        end = _seconds_to_ms(row.get("end"), start, duration_ms)
        phrases.append(Phrase(text=text, start_ms=start, end_ms=max(end, start)))
    return phrases


def _seconds_to_ms(value, fallback: int, limit: int) -> int:
    try:
        ms = int(float(value) * 1000)
    except (TypeError, ValueError):
        return fallback
    if limit > 0:
        return max(0, min(ms, limit))
    return max(0, ms)


def transcribe_file(path: Path, duration_ms: int) -> list[Phrase]:
    if not configured():
        raise GigaChatError("GIGACHAT_AUTH_KEY не задан")
    size = path.stat().st_size
    if size == 0:
        return []
    if size > MAX_AUDIO_BYTES:
        raise GigaChatError("Кусок записи больше 35 МБ, GigaChat его не примет")
    file_id = upload_file(path)
    try:
        answer = chat(
            [{"role": "user", "content": TRANSCRIBE_PROMPT, "attachments": [file_id]}],
            model=audio_model(),
            temperature=0.0,
        )
    finally:
        delete_file(file_id)
    return parse_phrases(answer, duration_ms)
