"""Клиент сервиса auth (`go/cmd/auth`): учётные записи, входы людей, токены сервисов."""

from __future__ import annotations

import time
from typing import Any

import httpx
from fastapi import HTTPException

from app.infrastructure.settings import settings

TOKEN_PATH = "/oauth/token"


class AuthClient:
    def __init__(self, transport: httpx.AsyncBaseTransport | None = None) -> None:
        self._http = httpx.AsyncClient(base_url=settings.auth_url, timeout=10, transport=transport)
        self._token = ""
        self._token_until = 0.0

    async def send(self, method: str, path: str, **kwargs: Any) -> httpx.Response:
        try:
            return await self._http.request(method, path, **kwargs)
        except httpx.HTTPError as exc:
            raise HTTPException(503, "Вход временно не работает, попробуйте через минуту") from exc

    async def own_token(self) -> str:
        if time.monotonic() >= self._token_until:
            done = await self.send(
                "POST", TOKEN_PATH, data={"grant_type": "client_credentials"},
                auth=("core", settings.auth_secret_core))
            if done.status_code != 200:
                raise HTTPException(503, "Сервис входа не узнал ядро: проверьте AUTH_SECRET_CORE")
            body = done.json()
            self._token = body["access_token"]
            self._token_until = time.monotonic() + body["expires_in"] - 60
        return self._token

    def forget_token(self) -> None:
        self._token_until = 0.0

    async def call(self, method: str, path: str, body: dict[str, Any]) -> dict[str, Any]:
        """Запрос от имени ядра. Отказ auth становится таким же ответом ядра."""
        for attempt in (1, 2):
            done = await self.send(
                method, path, json=body, headers={"Authorization": f"Bearer {await self.own_token()}"})
            # 401 бывает и про пароль человека, и про наш токен: у auth сменился ключ.
            if attempt == 1 and done.status_code == 401 and done.json().get("detail") == "Нужен токен сервиса":
                self.forget_token()
                continue
            break
        if done.status_code >= 500:
            raise HTTPException(503, "Вход временно не работает, попробуйте через минуту")
        answer = done.json()
        if done.status_code >= 400:
            raise HTTPException(done.status_code, answer.get("detail"))
        return answer


auth_client = AuthClient()
