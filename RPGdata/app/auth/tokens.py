"""Проверка токенов: подпись сервиса auth и входы, сделанные до его появления."""

from __future__ import annotations

import time
from dataclasses import dataclass, field
from typing import Any
from uuid import UUID

import jwt
from fastapi import Header, HTTPException

from app.infrastructure.settings import settings

from .client import auth_client

ISSUER = "rpg-auth"
AUDIENCE = "rpg"
# Не чаще: иначе токен с выдуманным ключом гонял бы нас в auth на каждый запрос.
_KEYS_EVERY = 10.0

_keys: dict[str, Any] = {}
_keys_at = float("-inf")


@dataclass(frozen=True)
class Claims:
    kind: str  # user | service
    subject: str
    scopes: frozenset[str] = field(default_factory=frozenset)


def _refused(why: str = "Не авторизован") -> HTTPException:
    return HTTPException(401, why)


async def _key(kid: str | None) -> Any:
    global _keys, _keys_at
    if kid not in _keys and time.monotonic() - _keys_at >= _KEYS_EVERY:
        done = await auth_client.send("GET", "/.well-known/jwks.json")
        if done.status_code == 200:
            _keys_at = time.monotonic()
            _keys = {k["kid"]: jwt.PyJWK.from_dict(k).key for k in done.json()["keys"]}
    if kid not in _keys:
        raise _refused()
    return _keys[kid]


def _old(token: str, kind: str) -> str | None:
    """Токен, который ядро подписало само до появления auth. Отдаёт id человека."""
    try:
        body = jwt.decode(token, settings.secret_key, algorithms=["HS256"])
        # Срок обязателен: без него токен жил бы вечно.
        if body.get("token_type") == kind and "exp" in body:
            return str(UUID(str(body["user_id"])))
    except (jwt.InvalidTokenError, KeyError, ValueError):
        pass
    return None


async def read_token(token: str) -> Claims:
    """Кто пришёл. Негодный или просроченный токен — 401."""
    try:
        header = jwt.get_unverified_header(token)
    except jwt.InvalidTokenError:
        raise _refused() from None
    # Способ проверки выбирает не токен: у каждого ключа он ровно один.
    if header.get("alg") == "HS256":
        user_id = _old(token, "access")
        if user_id is None:
            raise _refused()
        return Claims("user", user_id)
    try:
        body = jwt.decode(
            token, await _key(header.get("kid")), algorithms=["ES256"], audience=AUDIENCE, issuer=ISSUER,
            options={"require": ["exp", "iat", "sub", "aud", "iss"]})
    except jwt.InvalidTokenError:
        raise _refused() from None
    return Claims(body.get("kind", ""), body["sub"], frozenset((body.get("scope") or "").split()))


async def user_id_of(token: str) -> UUID:
    claims = await read_token(token)
    if claims.kind != "user":
        raise _refused()
    return UUID(claims.subject)


async def renew(refresh_token: str) -> dict[str, Any]:
    """Продлить вход. Старый токен ядра меняется на новый вход в auth."""
    user_id = _old(refresh_token, "refresh")
    if user_id is not None:
        return await auth_client.call("POST", "/sessions", {"account_id": user_id})
    return await auth_client.call("POST", "/sessions/continue", {"refresh_token": refresh_token})


def service(scope: str):
    """Зависимость: пускает только сервис с этим правом."""
    async def require_service(authorization: str | None = Header(default=None)) -> Claims:
        kind, _, token = (authorization or "").partition(" ")
        if kind.lower() != "bearer" or not token.strip():
            raise HTTPException(401, "Нужен токен сервиса")
        claims = await read_token(token.strip())
        if claims.kind != "service" or scope not in claims.scopes:
            raise HTTPException(403, "У этого токена нет нужного права")
        return claims

    return require_service
