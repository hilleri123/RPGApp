from __future__ import annotations

import os


def _resolve_web_client_url() -> str:
    """Публичный URL фронта для magic-link (не API, не localhost по умолчанию в prod)."""
    raw = os.getenv("WEB_CLIENT_URL", "").strip().rstrip("/")
    if raw:
        return raw
    api = os.getenv("NEXT_PUBLIC_API_URL", "").strip().rstrip("/")
    if api.endswith("/api"):
        base = api[:-4].rstrip("/")
        if base:
            return base
    return "http://localhost:6602"


class BotSettings:
    token: str = os.getenv("BOT_TOKEN", "")
    web_client_url: str = _resolve_web_client_url()
    rabbit_url: str = os.getenv("RABBIT_URL", "amqp://rpg:rpg@rabbitmq:5672/")
    # Сервер игры и сервис входа внутри compose. Секретом бот получает свой короткий токен.
    api_url: str = os.getenv("API_URL", "http://app:8000").rstrip("/")
    auth_url: str = os.getenv("AUTH_URL", "http://auth:8091").rstrip("/")
    # Отсюда бот берёт PDF с итогами игры.
    transcript_url: str = os.getenv("TRANSCRIPT_URL", "http://transcript:8094").rstrip("/")
    auth_secret: str = os.getenv("AUTH_SECRET_BOT", "dev-auth-bot")
    forum_chat_id: str = os.getenv("TELEGRAM_FORUM_CHAT_ID", "").strip()

    @property
    def enabled(self) -> bool:
        return bool(self.token.strip())


bot_settings = BotSettings()
