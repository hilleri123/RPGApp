"""Вход людей. Сами учётные записи и токены — в сервисе auth, здесь только куки и копия в ядре."""

from __future__ import annotations

from typing import Any

from fastapi import APIRouter, Cookie, Depends, HTTPException, Request, Response
from fastapi.responses import JSONResponse
from fastapi.security import OAuth2PasswordRequestForm
from sqlalchemy.ext.asyncio import AsyncSession

from app import models, scheme
from app.auth import get_current_user
from app.auth.accounts import mirror, set_cookies
from app.auth.client import TOKEN_PATH, auth_client
from app.auth.tokens import renew
from app.infrastructure.database import get_async_session as get_db
from app.scheme.auth import LinkAuthIn, SignedIn, WebAppData

router = APIRouter(prefix="/auth", tags=["auth"])


async def _sign_in(db: AsyncSession, response: Response, how: dict[str, Any]) -> SignedIn:
    session = await auth_client.call("POST", "/sessions", how)
    user = await mirror(db, session["account"], photo_url=session.get("photo_url"))
    set_cookies(response, session)
    return SignedIn(user=user)


@router.post("/telegram", response_model=SignedIn)
async def telegram(data: WebAppData, response: Response, db: AsyncSession = Depends(get_db)):
    return await _sign_in(db, response, {"init_data": data.initData or "-"})


@router.post("/link", response_model=SignedIn)
async def link(data: LinkAuthIn, response: Response, db: AsyncSession = Depends(get_db)):
    return await _sign_in(db, response, {"link": data.token or "-"})


@router.post("/login", response_model=SignedIn)
async def login(
    response: Response, form: OAuth2PasswordRequestForm = Depends(), db: AsyncSession = Depends(get_db),
):
    return await _sign_in(db, response, {"name": form.username, "password": form.password})


@router.post("/refresh/token")
async def refresh(
    response: Response, refresh_token: str | None = Cookie(None), db: AsyncSession = Depends(get_db),
):
    if not refresh_token:
        raise HTTPException(401, "Не авторизован")
    session = await renew(refresh_token)
    await mirror(db, session["account"])
    set_cookies(response, session)
    return {"ok": True}


@router.post("/register", response_model=scheme.User)
async def register(user: scheme.UserCreate, db: AsyncSession = Depends(get_db)):
    if not user.full_name:
        raise HTTPException(422, "Нужно имя")
    account = await auth_client.call(
        "POST", "/accounts", {"name": user.full_name, "email": user.email, "password": user.password})
    return await mirror(db, account)


@router.get("/me", response_model=scheme.User)
async def me(current_user: models.User = Depends(get_current_user)):
    return current_user


@router.post("/logout")
async def logout(response: Response, refresh_token: str | None = Cookie(None)):
    response.delete_cookie("access_token", path="/")
    response.delete_cookie("refresh_token", path="/")
    if refresh_token:
        try:
            await auth_client.call("POST", "/sessions/end", {"refresh_token": refresh_token})
        except HTTPException:
            pass  # куки стёрты в любом случае, а вход закончится по сроку
    return {"ok": True}


@router.get("/keys")
async def public_keys() -> Response:
    """Открытый ключ auth: им проверяет пропуска сервис стола, который живёт на другом сервере."""
    done = await auth_client.send("GET", "/.well-known/jwks.json")
    return JSONResponse(done.json(), status_code=done.status_code)


@router.post("/token")
async def service_token(request: Request) -> Response:
    """Токен для сервиса (client_credentials). Отсюда его берут и те, кто живёт вне сервера."""
    done = await auth_client.send(
        "POST", TOKEN_PATH, content=await request.body(),
        headers={k: v for k in ("authorization", "content-type") if (v := request.headers.get(k))})
    return JSONResponse(done.json(), status_code=done.status_code, headers={"Cache-Control": "no-store"})
