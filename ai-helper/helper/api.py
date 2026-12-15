"""Разговор с сервером игры: взять работу, отдать результат."""

from __future__ import annotations

from pathlib import Path

import httpx


class Api:
    def __init__(self, base_url: str, token: str, transport: httpx.BaseTransport | None = None):
        self._http = httpx.Client(
            base_url=f"{base_url}/internal/ai",
            headers={"Authorization": f"Bearer {token}"},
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
