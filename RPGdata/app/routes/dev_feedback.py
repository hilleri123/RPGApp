"""Комментарии тестировщика с дев-стенда: текст, снимок экрана и состояние приложения.

Только для дева: на проде роутер не подключается. Комментарий ложится папкой в
/app/dev_feedback (с хоста — RPGdata/dev_feedback), чтобы его можно было прочитать
и взять в работу: comment.md — главное, meta.json — состояние, screenshot.png — экран.
"""

from __future__ import annotations

import json
import re
from datetime import datetime
from pathlib import Path
from typing import Any, Optional

from fastapi import APIRouter, Cookie, File, Form, HTTPException, UploadFile
from sqlalchemy import select

from app.auth.auth_utils import verify_jwt
from app.infrastructure.database import AsyncSessionLocal
from app.models.user import User

FEEDBACK_ROOT = Path("/app/dev_feedback")
MAX_SCREENSHOT = 15 * 1024 * 1024
MAX_META = 4 * 1024 * 1024

router = APIRouter(prefix="/dev/feedback", tags=["dev-feedback"])


def _slug(text: str) -> str:
    slug = re.sub(r"[^\w\-]+", "-", (text or "").strip().lower(), flags=re.UNICODE).strip("-")
    return (slug or "comment")[:48]


async def _who(access_token: Optional[str]) -> dict[str, Any] | None:
    """Пользователь по cookie, если вошёл. Комментарий можно оставить и без входа."""
    if not access_token:
        return None
    try:
        user_id = verify_jwt(access_token).user_id
    except Exception:
        return None
    async with AsyncSessionLocal() as db:
        user = (await db.execute(select(User).where(User.id == user_id))).scalars().first()
    if user is None:
        return None
    return {"id": str(user.id), "name": user.full_name, "is_admin": bool(user.is_admin)}


def _errors_md(errors: list[dict]) -> str:
    if not errors:
        return "_нет_\n"
    lines = []
    for e in errors[-30:]:
        when = e.get("at", "")
        kind = e.get("kind", "")
        text = str(e.get("message", ""))[:500].replace("\n", " ")
        lines.append(f"- `{when}` **{kind}** {text}")
    return "\n".join(lines) + "\n"


def _comment_md(*, title: str, text: str, url: str, who: dict | None, meta: dict, created: datetime, folder: str) -> str:
    ctx = meta.get("context") or {}
    lines = [
        f"# {title or 'Без заголовка'}",
        "",
        text.strip() or "_без текста_",
        "",
        "## Где",
        f"- Когда: {created.strftime('%Y-%m-%d %H:%M:%S')}",
        f"- URL: {url}",
        f"- Кто: {who['name'] + ' (' + who['id'] + ')' if who else 'не вошёл'}",
    ]
    for key, label in (
        ("role", "Роль"),
        ("session_id", "Сессия"),
        ("lobby_id", "Лобби"),
        ("scenario_id", "Сценарий"),
        ("viewport", "Окно"),
    ):
        if ctx.get(key):
            lines.append(f"- {label}: {ctx[key]}")
    lines += [
        f"- Папка: dev_feedback/{folder}",
        "",
        "## Ошибки консоли и запросов",
        _errors_md(meta.get("errors") or []),
        "Полное состояние — meta.json, экран — screenshot.png.",
        "",
    ]
    return "\n".join(lines)


@router.post("")
async def create_feedback(
    title: str = Form(""),
    text: str = Form(""),
    url: str = Form(""),
    meta: str = Form("{}"),
    screenshot: Optional[UploadFile] = File(None),
    access_token: Optional[str] = Cookie(None),
):
    if not title.strip() and not text.strip():
        raise HTTPException(status_code=400, detail="Нужен заголовок или текст")
    if len(meta.encode("utf-8")) > MAX_META:
        raise HTTPException(status_code=413, detail="Состояние слишком большое")
    try:
        meta_obj = json.loads(meta or "{}")
    except json.JSONDecodeError:
        meta_obj = {"raw": meta[:10000]}

    shot: bytes | None = None
    if screenshot is not None:
        shot = await screenshot.read(MAX_SCREENSHOT + 1)
        if len(shot) > MAX_SCREENSHOT:
            raise HTTPException(status_code=413, detail="Снимок больше 15 МБ")

    who = await _who(access_token)
    created = datetime.now()
    folder = f"{created.strftime('%Y-%m-%d_%H-%M-%S')}_{_slug(title)}"
    target = FEEDBACK_ROOT / folder
    suffix = 1
    while target.exists():
        suffix += 1
        target = FEEDBACK_ROOT / f"{folder}-{suffix}"
    target.mkdir(parents=True)

    meta_obj = {**meta_obj, "title": title, "text": text, "url": url, "user": who, "created_at": created.isoformat()}
    (target / "meta.json").write_text(json.dumps(meta_obj, ensure_ascii=False, indent=2), encoding="utf-8")
    (target / "comment.md").write_text(
        _comment_md(title=title, text=text, url=url, who=who, meta=meta_obj, created=created, folder=target.name),
        encoding="utf-8",
    )
    if shot:
        (target / "screenshot.png").write_bytes(shot)
    return {"ok": True, "folder": target.name}


@router.get("")
async def list_feedback(limit: int = 20):
    """Последние комментарии: чтобы форма показала, что всё сохранилось."""
    if not FEEDBACK_ROOT.exists():
        return []
    out = []
    for folder in sorted(FEEDBACK_ROOT.iterdir(), reverse=True)[: max(1, min(limit, 200))]:
        meta_path = folder / "meta.json"
        if not meta_path.exists():
            continue
        try:
            meta = json.loads(meta_path.read_text(encoding="utf-8"))
        except Exception:
            continue
        out.append({
            "folder": folder.name,
            "title": meta.get("title") or "",
            "url": meta.get("url") or "",
            "created_at": meta.get("created_at"),
            "has_screenshot": (folder / "screenshot.png").exists(),
        })
    return out
