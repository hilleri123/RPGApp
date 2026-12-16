"""HTTP-клиент бота: создать лобби, привязать к нему тему, взять ссылку входа, разослать итоги игры."""

from __future__ import annotations

import time
from typing import Any

import aiohttp

from bot.config import bot_settings


class ApiError(RuntimeError):
    """Отказ сервера. Текст можно показать человеку."""

    def __init__(self, text: str, status: int = 0) -> None:
        super().__init__(text)
        self.status = status  # 0 — до сервера не достучались


class Api:
    def __init__(self) -> None:
        self._http: aiohttp.ClientSession | None = None
        self._token = ""
        self._token_until = 0.0

    async def close(self) -> None:
        if self._http:
            await self._http.close()

    async def _send(self, method: str, url: str, **kwargs: Any) -> tuple[int, Any]:
        if self._http is None:
            self._http = aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=15))
        try:
            async with self._http.request(method, url, **kwargs) as answer:
                if answer.content_type == "application/pdf":
                    return answer.status, await answer.read()
                try:
                    return answer.status, await answer.json()
                except (aiohttp.ContentTypeError, ValueError):
                    return answer.status, {}
        except (aiohttp.ClientError, TimeoutError) as exc:
            raise ApiError("сервер не отвечает, попробуйте через минуту") from exc

    async def _service_token(self, *, fresh: bool = False) -> str:
        if fresh or time.monotonic() >= self._token_until:
            status, body = await self._send(
                "POST", f"{bot_settings.auth_url}/oauth/token", data={"grant_type": "client_credentials"},
                auth=aiohttp.BasicAuth("telegram-bot", bot_settings.auth_secret))
            if status != 200:
                raise ApiError("сервис входа не узнал бота")
            self._token = body["access_token"]
            # Минута запаса: токен не должен закончиться в пути.
            self._token_until = time.monotonic() + body["expires_in"] - 60
        return self._token

    async def _call(self, method: str, url: str, body: dict[str, Any] | None = None) -> Any:
        for fresh in (False, True):
            token = await self._service_token(fresh=fresh)
            status, answer = await self._send(
                method, url, json=body, headers={"Authorization": f"Bearer {token}"})
            if status != 401:
                break
        if status >= 400:
            detail = answer.get("detail")
            raise ApiError(detail if isinstance(detail, str) else f"сервер ответил {status}", status)
        return answer

    async def create_lobby(self, **lobby: Any) -> dict[str, Any]:
        return await self._call("POST", f"{bot_settings.api_url}/bot/lobbies", lobby)

    async def set_lobby_topic(self, lobby_id: str, topic_id: int) -> None:
        await self._call("PUT", f"{bot_settings.api_url}/bot/lobbies/{lobby_id}/topic", {"topic_id": topic_id})

    async def link_token(
        self, *, telegram_id: int, first_name: str, last_name: str | None, username: str | None,
    ) -> str:
        answer = await self._call("POST", f"{bot_settings.auth_url}/links", {
            "id": telegram_id, "first_name": first_name, "last_name": last_name or "", "username": username or ""})
        return answer["token"]

    async def report_pdf(self, build: str) -> bytes | None:
        """PDF этой сборки. None — её уже сменила новая, рассылать нечего."""
        try:
            return await self._call("GET", f"{bot_settings.transcript_url}/builds/{build}/report.pdf")
        except ApiError as exc:
            if exc.status == 404:
                return None
            raise

    async def take_delivery(self, build: str, chat_id: int) -> bool:
        """Занять чат под отправку. Нет — туда PDF уже ушёл."""
        answer = await self._call("PUT", f"{bot_settings.transcript_url}/builds/{build}/deliveries/{chat_id}")
        return answer["send"]

    async def return_delivery(self, build: str, chat_id: int) -> None:
        await self._call("DELETE", f"{bot_settings.transcript_url}/builds/{build}/deliveries/{chat_id}")

    async def report_sent(self, build: str) -> None:
        await self._call("POST", f"{bot_settings.transcript_url}/builds/{build}/sent")


api = Api()
