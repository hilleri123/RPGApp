"""Разговор с сервером игры: взять работу, отдать результат."""

from __future__ import annotations

from pathlib import Path

import httpx


class ServiceAuth(httpx.Auth):
    """Меняет секрет помощника на короткий токен сервера и обновляет его, когда срок вышел."""

    requires_response_body = True

    def __init__(self, token_url: str, secret: str):
        self._url, self._secret, self._token = token_url, secret, ""

    def auth_flow(self, request: httpx.Request):
        for fresh in (False, True):
            if fresh or not self._token:
                answer = yield httpx.Request("POST", self._url, data={
                    "grant_type": "client_credentials", "client_id": "ai-helper", "client_secret": self._secret})
                answer.raise_for_status()
                self._token = answer.json()["access_token"]
            request.headers["Authorization"] = f"Bearer {self._token}"
            response = yield request
            if response.status_code != 401:
                return


class Api:
    def __init__(self, base_url: str, token: str, transport: httpx.BaseTransport | None = None):
        self._http = httpx.Client(
            base_url=f"{base_url.removesuffix('/api')}/transcript/helper",
            auth=ServiceAuth(f"{base_url}/auth/token", token),
            timeout=120,
            transport=transport,
        )

    def _post(self, path: str, body: dict | None = None) -> dict | None:
        response = self._http.post(path, json=body)
        response.raise_for_status()
        return response.json()

    def claim_segment(self) -> dict | None:
        return self._post("/segments/claim")

    def download_audio(self, segment_id: str, target: Path) -> None:
        with self._http.stream("GET", f"/segments/{segment_id}/audio") as response:
            response.raise_for_status()
            with target.open("wb") as file:
                for chunk in response.iter_bytes():
                    file.write(chunk)

    def claim_recap(self) -> dict | None:
        return self._post("/recaps/claim")

    def finish(self, kind: str, job_id: str, result: dict) -> bool:
        """kind: segments | recaps. False — сервер уже не ждёт этот результат."""
        response = self._http.post(f"/{kind}/{job_id}/result", json=result)
        if response.status_code in (404, 409):
            return False
        response.raise_for_status()
        return True
