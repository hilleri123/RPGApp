"""Клиент сервиса `go/cmd/transcript`: записи стола, речь и PDF с итогами лежат у него."""

from __future__ import annotations

from typing import Any
from uuid import UUID

import httpx
from fastapi import HTTPException

from app.auth.client import auth_client
from app.infrastructure.settings import settings


class TranscriptClient:
    def __init__(self, transport: httpx.AsyncBaseTransport | None = None) -> None:
        self._http = httpx.AsyncClient(base_url=settings.transcript_url, timeout=30, transport=transport)

    async def _call(self, method: str, path: str, **kwargs: Any) -> httpx.Response:
        for attempt in (1, 2):
            token = await auth_client.own_token()
            try:
                done = await self._http.request(method, path, headers={"Authorization": f"Bearer {token}"}, **kwargs)
            except httpx.HTTPError as exc:
                raise HTTPException(503, "Сервис записей не отвечает, попробуйте через минуту") from exc
            if done.status_code != 401:
                break
            auth_client.forget_token()  # у auth сменился ключ
        if done.status_code in (401, 403) or done.status_code >= 500:
            raise HTTPException(503, "Сервис записей не отвечает, попробуйте через минуту")
        if done.status_code >= 400:
            raise HTTPException(done.status_code, done.json().get("detail"))
        return done

    async def runs(self, session_ids: list[UUID]) -> dict[UUID, list[dict]]:
        """Заходы бота по играм: кто был, что записано, что распознано. Старые — первыми."""
        if not session_ids:
            return {}
        done = await self._call("GET", "/runs", params={"session": [str(row) for row in session_ids]})
        return {UUID(session): runs for session, runs in done.json().items()}

    async def audio(self, segment_id: str) -> bytes | None:
        try:
            return (await self._call("GET", f"/segments/{segment_id}/audio")).content
        except HTTPException as exc:
            if exc.status_code == 404:  # распознано, а сам файл не сохранился
                return None
            raise

    async def report(self, session_id: UUID) -> dict:
        return (await self._call("GET", f"/games/{session_id}/report")).json()

    async def order_report(self, session_id: UUID, *, now: bool) -> dict:
        return (await self._call("POST", f"/games/{session_id}/report", params={"now": "1"} if now else {})).json()

    async def report_pdf(self, session_id: UUID) -> httpx.Response:
        return await self._call("GET", f"/games/{session_id}/report.pdf")


transcript = TranscriptClient()
