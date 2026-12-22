"""Вход через сервис auth: люди, старые входы, сервисы и бот."""

from __future__ import annotations

import time
import uuid

import asyncpg
import httpx
import jwt
import pytest
import websockets

import stand
from stand import PASSWORD, Person

from app.infrastructure.settings import settings

pytestmark = pytest.mark.asyncio


@pytest.fixture
def name():
    return f"Человек {uuid.uuid4().hex[:8]}"


async def sign_up(server, name) -> Person:
    return await Person(server, name).sign_up()


def old_token(user_id: str, kind: str, *, left: int = 3600, key: str | None = None) -> str:
    """Такой токен ядро подписывало само."""
    body = {"user_id": user_id, "token_type": kind, "exp": int(time.time()) + left}
    return jwt.encode(body, key or settings.secret_key, algorithm="HS256")


async def service_token(server, client: str, secret: str) -> dict[str, str]:
    async with httpx.AsyncClient(base_url=server.http) as http:
        done = await http.post("/auth/token", data={"grant_type": "client_credentials"}, auth=(client, secret))
    assert done.status_code == 200, done.text
    return {"Authorization": f"Bearer {done.json()['access_token']}"}


async def me(server, **cookies: str) -> httpx.Response:
    async with httpx.AsyncClient(base_url=server.http, cookies=cookies) as http:
        return await http.get("/auth/me")


# ── Люди ────────────────────────────────────────────────────────────────────


async def test_wrong_password_and_taken_name_or_email(server, name):
    person = await sign_up(server, name)
    async with httpx.AsyncClient(base_url=server.http) as http:
        assert (await http.post("/auth/login", data={"username": name, "password": "не тот"})).status_code == 401
        assert (await http.post("/auth/login", data={"username": "нет такого", "password": "x"})).status_code == 401
        for who, mail in ((name, "free@example.com"), (f"{name} Другой", person.email)):
            taken = await http.post("/auth/register", json={"full_name": who, "email": mail, "password": PASSWORD})
            assert taken.status_code == 409, who
    await person.close()


async def test_old_sign_in_survives_and_is_exchanged(server, name):
    person = await sign_up(server, name)
    access = old_token(person.id, "access")
    assert (await me(server, access_token=access)).json()["id"] == person.id

    done = await me(server, access_token=old_token(person.id, "access", left=-5),
                    refresh_token=old_token(person.id, "refresh"))
    assert done.status_code == 200 and done.json()["id"] == person.id
    assert jwt.get_unverified_header(done.cookies["access_token"])["alg"] == "ES256"
    assert (await me(server, refresh_token=done.cookies["refresh_token"])).status_code == 200
    await person.close()


async def test_forged_tokens_are_refused(server, name):
    person = await sign_up(server, name)
    alive = {"exp": int(time.time()) + 3600, "iat": int(time.time()), "sub": person.id, "kind": "user",
             "iss": "rpg-auth", "aud": "rpg", "user_id": person.id, "token_type": "access"}
    async with httpx.AsyncClient() as http:
        public = (await http.get(f"{stand.AUTH_URL}/.well-known/jwks.json")).json()["keys"][0]
    forged = [
        old_token(person.id, "access", key="чужой ключ"),
        old_token(person.id, "refresh"),  # им можно только продлить вход
        old_token(person.id, "access", left=-5),
        jwt.encode(alive, "", algorithm="none"),
        # Открытый ключ знают все: подписать им нельзя.
        jwt.encode(alive, public["x"], algorithm="HS256", headers={"kid": public["kid"]}),
        "not-a-token",
    ]
    for token in forged:
        assert (await me(server, access_token=token)).status_code == 401, token
    await person.close()


async def test_expired_access_is_renewed_for_http_and_socket(server, name):
    person = await sign_up(server, name)
    refresh = person.http.cookies["refresh_token"]
    done = await me(server, refresh_token=refresh)
    assert done.status_code == 200 and done.cookies["access_token"]

    lobby = await person.http.get("/lobby")
    assert lobby.status_code < 500
    url = f"{server.ws}/session/ws/{uuid.uuid4()}"
    async with websockets.connect(url, additional_headers={"Cookie": f"refresh_token={refresh}"}) as socket:
        assert "session_not_found" in await socket.recv()  # человека узнали, сессии такой нет
    async with websockets.connect(url, additional_headers={"Cookie": "refresh_token=made-up"}) as socket:
        with pytest.raises(websockets.ConnectionClosedError) as closed:
            await socket.recv()
        assert closed.value.rcvd.code == 1008
    await person.close()


async def test_logout_closes_the_sign_in(server, name):
    person = await sign_up(server, name)
    refresh = person.http.cookies["refresh_token"]
    assert (await person.http.post("/auth/logout")).status_code == 200
    assert (await me(server, refresh_token=refresh)).status_code == 401
    await person.close()


async def test_password_change_closes_other_sign_ins(server, name):
    person = await sign_up(server, name)
    other = httpx.AsyncClient(base_url=server.http)
    assert (await other.post("/auth/login", data={"username": name, "password": PASSWORD})).status_code == 200

    wrong = await person.http.put("/users/me", json={"old_password": "мимо", "new_password": "новый"})
    assert wrong.status_code == 400
    done = await person.http.put("/users/me", json={"old_password": PASSWORD, "new_password": "новый"})
    assert done.status_code == 200, done.text

    assert (await other.post("/auth/refresh/token")).status_code == 401
    assert (await person.http.post("/auth/refresh/token")).status_code == 200
    assert (await other.post("/auth/login", data={"username": name, "password": PASSWORD})).status_code == 401
    assert (await other.post("/auth/login", data={"username": name, "password": "новый"})).status_code == 200
    await other.aclose()
    await person.close()


async def test_profile_rename_changes_the_login(server, name):
    person = await sign_up(server, name)
    renamed = f"{name} Второй"
    assert (await person.http.put("/users/me", json={"full_name": renamed})).json()["full_name"] == renamed
    async with httpx.AsyncClient(base_url=server.http) as http:
        assert (await http.post("/auth/login", data={"username": renamed, "password": PASSWORD})).status_code == 200
        assert (await http.post("/auth/login", data={"username": name, "password": PASSWORD})).status_code == 401
    await person.close()


# ── Сервисы и бот ───────────────────────────────────────────────────────────


async def test_each_service_can_do_only_its_job(server, name):
    person = await sign_up(server, name)
    bot = await service_token(server, "telegram-bot", "dev-auth-bot")
    bridge = await service_token(server, "table-bridge", "dev-table-bridge")
    records = await service_token(server, "transcript", "dev-auth-transcript")
    as_person = {"Authorization": f"Bearer {person.http.cookies['access_token']}"}
    doors = {
        "lobbies": ("PUT", f"/bot/lobbies/{uuid.uuid4()}/topic", {"topic_id": 1}, bot),
        "table": ("POST", "/internal/tables/state", {"rooms": {}}, bridge),
        "games": ("GET", f"/internal/games/{uuid.uuid4()}/course", None, records),
    }
    async with httpx.AsyncClient(base_url=server.http) as http:
        assert (await http.post("/auth/token", data={"grant_type": "client_credentials"},
                                auth=("telegram-bot", "не тот"))).status_code == 401
        for method, path, body, own in doors.values():
            assert (await http.request(method, path, json=body)).status_code == 401
            for who in (bot, bridge, records, as_person):
                status = (await http.request(method, path, json=body, headers=who)).status_code
                assert (status == 403) is (who is not own), (path, status)
    # Токен сервиса — не человек.
    raw = bot["Authorization"].removeprefix("Bearer ")
    assert (await me(server, access_token=raw)).status_code == 401
    # А человек и бот не хозяйничают в учётных записях.
    async with httpx.AsyncClient(base_url=stand.AUTH_URL) as auth:
        for who, status in ((bot, 403), (bridge, 403), (as_person, 401)):
            assert (await auth.post("/sessions", json={"account_id": person.id}, headers=who)).status_code == status
        assert (await auth.post("/links", json={"id": 5}, headers=bridge)).status_code == 403
    await person.close()


async def test_bot_link_then_lobby_with_players(server):
    tail = uuid.uuid4().int % 10**9
    bot = await service_token(server, "telegram-bot", "dev-auth-bot")

    async def enter(tg_id: int, username: str) -> httpx.AsyncClient:
        async with httpx.AsyncClient() as http:
            link = await http.post(f"{stand.AUTH_URL}/links", headers=bot, json={
                "id": tg_id, "first_name": username, "last_name": "", "username": username})
        person = httpx.AsyncClient(base_url=server.http)
        token = link.json()["token"]
        assert (await person.post("/auth/link", json={"token": token})).status_code == 200
        assert (await person.post("/auth/link", json={"token": token})).status_code == 401, "ссылка одноразовая"
        return person

    gm, player = await enter(tail, f"gm{tail}"), await enter(tail + 1, f"pl{tail}")
    body = {"master_telegram_id": tail, "lobby_name": "Вечер", "tg_usernames": [f"@PL{tail}", "nobody_here"]}
    async with httpx.AsyncClient(base_url=server.http, headers=bot) as http:
        refused = (await http.post("/bot/lobbies", json=body)).json()
        assert "роли мастера" in refused["error"]

        gm_id = (await gm.get("/auth/me")).json()["id"]
        conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
        await conn.execute('UPDATE "user" SET can_be_master = true WHERE id = $1', uuid.UUID(gm_id))
        await conn.close()

        made = (await http.post("/bot/lobbies", json=body)).json()
        assert made["error"] is None and made["lobby"]["name"] == "Вечер"
        assert [u["tg"] for u in made["invited"]] == [f"pl{tail}"] and made["not_found"] == ["nobody_here"]
        topic = f"/bot/lobbies/{made['lobby']['id']}/topic"
        assert (await http.put(topic, json={"topic_id": 7})).status_code == 200
    await gm.aclose()
    await player.aclose()


# ── Переезд и сбои ──────────────────────────────────────────────────────────


async def test_accounts_move_once_and_keep_their_passwords(server, name):
    import bcrypt

    user_id = str(uuid.uuid4())
    core = await service_token(server, "core", "dev-auth-core")
    person = {"id": user_id, "name": name, "email": None, "telegram_id": None, "username": None,
              "password_hash": bcrypt.hashpw(b"old", bcrypt.gensalt(4)).decode()}
    async with httpx.AsyncClient(base_url=stand.AUTH_URL, headers=core) as auth:
        assert (await auth.post("/accounts/import", json={"accounts": [person]})).json()["added"] == 1
        assert (await auth.patch(f"/accounts/{user_id}", json={"password": "new", "reset": True})).status_code == 200
        assert (await auth.post("/accounts/import", json={"accounts": [person]})).json()["added"] == 0
    async with httpx.AsyncClient(base_url=server.http) as http:
        assert (await http.post("/auth/login", data={"username": name, "password": "old"})).status_code == 401
        done = await http.post("/auth/login", data={"username": name, "password": "new"})
    assert done.json()["user"]["id"] == user_id, "id человека не меняется"


async def test_game_goes_on_while_auth_is_down(monkeypatch):
    """Открытый ключ уже в памяти: без auth нельзя только войти."""
    from fastapi import HTTPException

    from app.auth import tokens
    from app.auth.client import AuthClient

    async with httpx.AsyncClient() as http:
        answer = await http.post(f"{stand.AUTH_URL}/oauth/token", data={"grant_type": "client_credentials"},
                                 auth=("table-bridge", "dev-table-bridge"))
    token = answer.json()["access_token"]
    monkeypatch.setattr(tokens, "_keys", {})
    monkeypatch.setattr(tokens, "_keys_at", float("-inf"))
    alive = AuthClient()
    alive._http = httpx.AsyncClient(base_url=stand.AUTH_URL)
    monkeypatch.setattr(tokens, "auth_client", alive)
    await tokens.read_token(token)

    def dead(_request):
        raise httpx.ConnectError("auth лежит")

    down = AuthClient(httpx.MockTransport(dead))
    monkeypatch.setattr(tokens, "auth_client", down)
    assert (await tokens.read_token(token)).scopes == {"table"}
    with pytest.raises(HTTPException) as refused:
        await tokens.renew("любой")
    assert refused.value.status_code == 503


# ── Ядро на Go ──────────────────────────────────────────────────────────────


@pytest.mark.skipif(not stand.CORE_BIN.exists(), reason="ядро на Go не собрано")
async def test_go_core_answers_me_like_python(server, name):
    """/auth/me переехал в Go: ответ, отказ и продление входа — такие же, как у Python."""
    person = await sign_up(server, name)
    python = f"http://127.0.0.1:{server.python_port}"

    async def both(**cookies: str) -> tuple[httpx.Response, httpx.Response]:
        async with httpx.AsyncClient(base_url=server.http, cookies=cookies) as go, \
                httpx.AsyncClient(base_url=python, cookies=cookies) as py:
            return await go.get("/auth/me"), await py.get("/auth/me")

    cases = {
        "живой вход": {"access_token": person.http.cookies.get("access_token")},
        "старый вход": {"access_token": old_token(person.id, "access")},
        "без входа": {},
        "чужая подпись": {"access_token": old_token(person.id, "access", key="не тот ключ")},
    }
    for what, cookies in cases.items():
        go, py = await both(**cookies)
        assert (go.status_code, go.json()) == (py.status_code, py.json()), what

    # Короткий токен кончился: оба продлевают вход по второй куке и отдают новые куки.
    go, py = await both(access_token=old_token(person.id, "access", left=-5),
                        refresh_token=old_token(person.id, "refresh"))
    assert (go.status_code, go.json()) == (py.status_code, py.json())
    for done in (go, py):
        assert jwt.get_unverified_header(done.cookies["access_token"])["alg"] == "ES256"
        flags = [h.lower() for h in done.headers.get_list("set-cookie")]
        assert any(h.startswith("access_token=") and "httponly" in h and "samesite=lax" in h for h in flags)
        assert any(h.startswith("refresh_token=") and "max-age=1209600" in h for h in flags)
    await person.close()
