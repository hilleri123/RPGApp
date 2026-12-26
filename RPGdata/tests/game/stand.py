"""Стенд живой игры: настоящий сервер на своей базе и клиенты, которые ведут себя как браузер.

Дев-данные не трогаются: Postgres — база rpg_test, Redis — отдельный номер базы,
RabbitMQ — свой vhost, чтобы не перехватывать чужие события.
"""

from __future__ import annotations

import asyncio
import base64
import json
import os
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, Callable

import asyncpg
import httpx
import redis as sync_redis
import websockets

from app.infrastructure.settings import DEFAULT_SECRET_KEY

APP_ROOT = Path(__file__).resolve().parents[2]
# Набор можно гнать частями одновременно (run-tests.sh): у каждой своя база, Redis и порт.
# Схемы auth-test и transcript-test общие, чистит их часть 0, и тесты transcript живут только в ней.
PART = int(os.getenv("GAME_TESTS_PART") or 0)
TEST_DB = f"rpg_test_{PART}" if PART else "rpg_test"
# Ядро на Go больше ничего не отдаёт Python: на незнакомую ручку отвечает 404. Python на стенде
# поднят только как вторая сторона сверочных тестов (test_go_prep.py) и для фикстур.
NO_PYTHON = True
REDIS_DB = 9 + PART
PG_USER = os.getenv("POSTGRES_USER", "postgres")
PG_PASSWORD = os.getenv("POSTGRES_PASSWORD") or "postgres"
PG_HOST = "db"
PASSWORD = "game-test-password"
# Сервис auth-test из compose.dev.yml: свой ключ и своя схема рядом с дев-данными.
AUTH_HOST, AUTH_PORT, AUTH_SCHEMA = "auth-test", 8091, "auth_test"
AUTH_URL = f"http://{AUTH_HOST}:{AUTH_PORT}"
# И сервис transcript-test. Он сам ходит в ядро стенда, поэтому порт стенда известен заранее.
TRANSCRIPT_HOST, TRANSCRIPT_PORT, TRANSCRIPT_SCHEMA = "transcript-test", 8094, "transcript_test"
TRANSCRIPT_URL = f"http://{TRANSCRIPT_HOST}:{TRANSCRIPT_PORT}"
CORE_PORT = 6699 - PART
# Ядро на Go стоит входной дверью: свои ручки обслуживает само, остальное отдаёт Python.
# Собирает его run-tests.sh. Нет файла — стенд идёт без него, прямо в Python.
CORE_BIN = APP_ROOT / ".core" / "core"
# Правила — настоящий сервис rules, но через посредника: тест может его «уронить» или ответить за него.
RULES_HOST, RULES_PORT = "rules", 8095


def pg_dsn(database: str) -> str:
    return f"postgresql://{PG_USER}:{PG_PASSWORD}@{PG_HOST}:5432/{database}"


def services_available() -> bool:
    for host, port in ((PG_HOST, 5432), ("redis", 6379), ("rabbitmq", 5672), (AUTH_HOST, AUTH_PORT),
                       (TRANSCRIPT_HOST, TRANSCRIPT_PORT), (RULES_HOST, RULES_PORT)):
        try:
            socket.create_connection((host, port), timeout=2).close()
        except OSError:
            return False
    return True


async def _recreate_database() -> None:
    assert TEST_DB.startswith("rpg_test"), "стенд работает только со своими базами"
    conn = await asyncpg.connect(pg_dsn("postgres"))
    try:
        await conn.execute(f'DROP DATABASE IF EXISTS "{TEST_DB}" WITH (FORCE)')
        await conn.execute(f'CREATE DATABASE "{TEST_DB}"')
    finally:
        await conn.close()
    if PART:
        return
    conn = await asyncpg.connect(pg_dsn(os.getenv("POSTGRES_DB") or "rpg_sessions"))
    try:
        await conn.execute(f"TRUNCATE {AUTH_SCHEMA}.account, {AUTH_SCHEMA}.login_link CASCADE")
        await conn.execute(f"TRUNCATE {TRANSCRIPT_SCHEMA}.game, {TRANSCRIPT_SCHEMA}.outbox CASCADE")
    finally:
        await conn.close()


async def _build_schema() -> None:
    """Таблицы — из моделей, остальное (версии, триггеры, индексы) — из дев-базы.

    Накатить alembic с нуля нельзя: первая миграция рассчитана на базу, созданную
    ещё до alembic. Из дев-базы читаются только определения, не данные.
    """
    done = subprocess.run(
        [sys.executable, "-c",
         "import asyncio, app.main\nfrom app.infrastructure.database import create_tables\nasyncio.run(create_tables())"],
        cwd=APP_ROOT, capture_output=True, text=True, env={**os.environ, "POSTGRES_DB": TEST_DB},
    )
    if done.returncode:
        raise RuntimeError("таблицы тестовой базы не создались:\n" + done.stderr[-4000:])

    source = await asyncpg.connect(pg_dsn(os.getenv("POSTGRES_DB") or "rpg_sessions"))
    target = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        columns = """
            SELECT c.relname AS tab, a.attname AS col, format_type(a.atttypid, a.atttypmod) AS type,
                   a.attnotnull AS required, pg_get_expr(d.adbin, d.adrelid) AS def
            FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid
            JOIN pg_namespace n ON n.oid = c.relnamespace
            LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
            WHERE n.nspname = 'public' AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped
        """
        have_columns = {(r["tab"], r["col"]): r["def"] for r in await target.fetch(columns)}
        tables = {tab for tab, _ in have_columns}
        for row in await source.fetch(columns):
            if row["tab"] not in tables:
                continue
            key = (row["tab"], row["col"])
            default = f" DEFAULT {row['def']}" if row["def"] else ""
            if key not in have_columns:
                required = " NOT NULL" if row["required"] and row["def"] else ""
                await target.execute(
                    f'ALTER TABLE "{row["tab"]}" ADD COLUMN "{row["col"]}" {row["type"]}{default}{required}')
            elif row["def"] and not have_columns[key] and "nextval" not in row["def"]:
                await target.execute(
                    f'ALTER TABLE "{row["tab"]}" ALTER COLUMN "{row["col"]}" SET{default}')
        functions = await source.fetch(
            "SELECT pg_get_functiondef(p.oid) AS ddl FROM pg_proc p "
            "JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'public' AND p.prokind = 'f'")
        triggers = await source.fetch(
            "SELECT pg_get_triggerdef(oid) AS ddl FROM pg_trigger WHERE NOT tgisinternal")
        assert triggers, "в дев-базе нет триггеров: сначала накатите на неё миграции"
        for row in [*functions, *triggers]:
            await target.execute(row["ddl"])
        have = {r["indexname"] for r in await target.fetch(
            "SELECT indexname FROM pg_indexes WHERE schemaname = 'public'")}
        for row in await source.fetch(
            "SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = 'public' "):
            if row["indexname"] not in have and row["indexdef"].split(" ON public.")[1].split()[0].strip('"') in tables:
                await target.execute(row["indexdef"])
    finally:
        await source.close()
        await target.close()


def _ensure_vhost() -> str:
    auth = base64.b64encode(b"rpg:rpg").decode()
    for path, body in (
        (f"vhosts/{TEST_DB}", None),
        (f"permissions/{TEST_DB}/rpg", {"configure": ".*", "write": ".*", "read": ".*"}),
    ):
        request = urllib.request.Request(
            f"http://rabbitmq:15672/api/{path}", method="PUT",
            data=json.dumps(body or {}).encode(),
            headers={"Authorization": f"Basic {auth}", "Content-Type": "application/json"},
        )
        urllib.request.urlopen(request, timeout=10).close()
    return f"amqp://rpg:rpg@rabbitmq:5672/{TEST_DB}"


class Rules:
    """Посредник между ядром и сервисом правил."""

    def __init__(self) -> None:
        self.down = False
        self.refused_at = 0.0  # когда последний раз отказали: ядро после этого не спрашивает кнопки
        # Ответ на ход вместо сервиса: получает запрос ядра, None — пропустить к сервису.
        self.answer: Callable[[dict], dict | None] = lambda _request: None
        rules = self

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:
                raw = self.rfile.read(int(self.headers["Content-Length"]))
                if rules.down:
                    rules.refused_at = time.monotonic()
                    self.send_error(503)
                    return
                own = rules.answer(json.loads(raw)) if self.path == "/turn" else None
                code, body = (200, json.dumps(own).encode()) if own is not None else self._pass(raw)
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self) -> None:  # /health: сводка ядра спрашивает, жив ли сервис
                code = 503 if rules.down else httpx.get(f"http://{RULES_HOST}:{RULES_PORT}{self.path}", timeout=10).status_code
                self.send_response(code)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def _pass(self, raw: bytes) -> tuple[int, bytes]:
                done = httpx.post(f"http://{RULES_HOST}:{RULES_PORT}{self.path}", content=raw, timeout=10)
                return done.status_code, done.content

            def log_message(self, *_args: Any) -> None:
                pass

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self._server.server_port}"
        threading.Thread(target=self._server.serve_forever, daemon=True).start()

    def restore(self) -> None:
        self.down, self.answer = False, lambda _request: None

    async def recover(self) -> None:
        """Поднять правила и переждать паузу ядра после отказа. Иначе следующий стол откроет
        сцены без кнопок ходов: о кнопках ядро на Python молчащие правила какое-то время не спрашивает."""
        from app.rules.client import REST_SECONDS
        self.restore()
        left = self.refused_at + REST_SECONDS - time.monotonic()
        if left > 0:
            await asyncio.sleep(left)


class Server:
    """uvicorn отдельным процессом: его можно убить и поднять посреди игры."""

    def __init__(self) -> None:
        self.port = CORE_PORT
        self.media = Path(tempfile.gettempdir()) / f"rpg-game-tests-media-{self.port}"
        self.log_path = Path(tempfile.gettempdir()) / f"rpg-game-tests-{self.port}.log"
        self.process: subprocess.Popen | None = None
        self.front: subprocess.Popen | None = None
        self.python_port = self.port - 100 if CORE_BIN.exists() else self.port
        self.rabbit_url = ""
        self.rules = Rules()

    @property
    def http(self) -> str:
        return f"http://127.0.0.1:{self.port}"

    @property
    def ws(self) -> str:
        return f"ws://127.0.0.1:{self.port}"

    def prepare(self) -> None:
        asyncio.run(_recreate_database())
        asyncio.run(_build_schema())
        sync_redis.from_url(f"redis://redis:6379/{REDIS_DB}").flushdb()
        self.rabbit_url = _ensure_vhost()

    def start(self) -> None:
        env = {
            **os.environ,
            "POSTGRES_DB": TEST_DB,
            "REDIS_URL": f"redis://redis:6379/{REDIS_DB}",
            "RABBIT_URL": self.rabbit_url,
            "ENV": "development",
            "ROOT_PATH": "",
            "AUTH_URL": AUTH_URL,
            "AUTH_SECRET_CORE": "dev-auth-core",
            "COOKIE_SECURE": "0",
            "TRANSCRIPT_URL": TRANSCRIPT_URL,
            "RULES_URL": self.rules.url,
            "MEDIA_ROOT": str(self.media),
        }
        self.process = subprocess.Popen(
            [sys.executable, "-m", "uvicorn", "app.main:app", "--host", "0.0.0.0",
             "--port", str(self.python_port), "--log-level", "warning"],
            cwd=APP_ROOT, env=env, stdout=self.log_path.open("ab"), stderr=subprocess.STDOUT,
        )
        if CORE_BIN.exists() and (self.front is None or self.front.poll() is not None):
            self.front = subprocess.Popen(
                [str(CORE_BIN)], cwd=APP_ROOT, stdout=self.log_path.open("ab"), stderr=subprocess.STDOUT, env={
                    **os.environ,
                    "CORE_ADDR": f":{self.port}",
                    "PGHOST": PG_HOST, "PGUSER": PG_USER, "PGPASSWORD": PG_PASSWORD, "PGDATABASE": TEST_DB,
                    "PGSSLMODE": "disable",
                    "AUTH_URL": AUTH_URL, "AUTH_SECRET_CORE": "dev-auth-core", "COOKIE_SECURE": "0",
                    "REDIS_URL": f"redis://redis:6379/{REDIS_DB}", "RABBIT_URL": self.rabbit_url,
                    # Тот же ключ, что у Python: старые входы, подписанные им, Go ещё понимает.
                    "SECRET_KEY": os.environ.get("SECRET_KEY") or DEFAULT_SECRET_KEY,
                    "RULES_URL": self.rules.url, "MEDIA_ROOT": str(self.media), "TRANSCRIPT_URL": TRANSCRIPT_URL,
                    "DEV_FEEDBACK_DIR": str(self.media.parent / f"rpg-game-tests-feedback-{self.port}"),
                    # Журнал происшествий пишется, но тревоги и сводка в Telegram со стенда не уходят.
                    "INCIDENT_ALERTS": "off",
                })
        deadline = time.monotonic() + 60
        while time.monotonic() < deadline:
            if self.process.poll() is not None:
                break
            try:
                urllib.request.urlopen(f"{self.http}/health", timeout=1).close()
                # Go отвечает сам, не дожидаясь Python, а сверочным тестам Python нужен поднятым.
                if self.python_port != self.port:
                    urllib.request.urlopen(f"http://127.0.0.1:{self.python_port}/health", timeout=1).close()
                return
            except (urllib.error.URLError, OSError):
                time.sleep(0.2)
        # Не поднялся — гасим, что успели запустить: иначе следующий прогон наткнётся на занятые порты.
        self.stop(front=True)
        raise RuntimeError("сервер стенда не поднялся:\n" + self.log_tail())

    def stop(self, *, front: bool = False) -> None:
        """Остановить ядро на Python. Входную дверь на Go — только когда стенд закрывается:
        игра «падения сервера» роняет то, что за ней."""
        if front and self.front and self.front.poll() is None:
            self.front.terminate()
            self.front.wait(timeout=15)
        if self.process and self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=15)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()

    def log_tail(self, size: int = 6000) -> str:
        return self.log_path.read_text(errors="replace")[-size:] if self.log_path.exists() else ""

    def tracebacks(self) -> int:
        return self.log_path.read_text(errors="replace").count("Traceback (most recent call last)")


class Person:
    """Человек за столом: HTTP с кукой входа плюс сокеты."""

    def __init__(self, server: Server, name: str) -> None:
        self.server = server
        self.name = name
        self.id = ""
        self.email = f"{uuid.uuid4().hex}@example.com"
        self.http = httpx.AsyncClient(base_url=server.http, timeout=30)
        self.sockets: list[Any] = []

    async def sign_up(self, *, master: bool = False) -> "Person":
        done = await self.http.post("/auth/register", json={
            "full_name": self.name, "email": self.email, "password": PASSWORD,
        })
        assert done.status_code == 200, done.text
        self.id = done.json()["id"]
        if master:
            conn = await asyncpg.connect(pg_dsn(TEST_DB))
            try:
                await conn.execute('UPDATE "user" SET can_be_master = true WHERE id = $1', uuid.UUID(self.id))
            finally:
                await conn.close()
        done = await self.http.post("/auth/login", data={"username": self.name, "password": PASSWORD})
        assert done.status_code == 200, done.text
        return self

    def cookie(self) -> str:
        return "; ".join(f"{c.name}={c.value}" for c in self.http.cookies.jar)

    async def get(self, path: str, **kwargs: Any) -> Any:
        done = await self.http.get(path, **kwargs)
        assert done.status_code < 300, f"GET {path}: {done.status_code} {done.text[:500]}"
        return done.json()

    async def post(self, path: str, body: Any = None, *, form: dict | None = None) -> Any:
        if form is not None:
            done = await self.http.post(path, data={"data": json.dumps(form)})
        else:
            done = await self.http.post(path, json=body)
        assert done.status_code < 300, f"POST {path}: {done.status_code} {done.text[:800]}"
        return done.json()

    async def lobby(self, lobby_id: str, role: str, *, python: bool = False) -> "LobbySocket":
        """python — мимо двери на Go, сразу к Python: так сверочные тесты сравнивают ответы."""
        return await LobbySocket(self, lobby_id, role, python=python).open()

    async def sit(self, session_id: str, role: str) -> "Seat":
        return await Seat(self, session_id, role).open()

    async def close(self) -> None:
        for socket_ in self.sockets:
            await socket_.close()
        await self.http.aclose()


async def eventually(check: Callable[[], Any], *, timeout: float = 5.0, what: str = "", step: float = 0.02) -> Any:
    """Ждать, пока условие станет истинным: изменения приходят журналом, а не ответом.

    Условие может смотреть в объект, которого ещё нет: это тоже «пока не истинно».
    """
    deadline = time.monotonic() + timeout
    while True:
        try:
            value = check()
        except (LookupError, TypeError, AttributeError, StopIteration):
            value = None
        if asyncio.iscoroutine(value):
            value = await value
        if value:
            return value
        if time.monotonic() > deadline:
            raise AssertionError(f"не дождались: {what or check}")
        await asyncio.sleep(step)


class LobbySocket:
    def __init__(self, person: Person, lobby_id: str, role: str, *, python: bool = False) -> None:
        self.person, self.lobby_id, self.role = person, lobby_id, role
        self.base = f"ws://127.0.0.1:{person.server.python_port}" if python else person.server.ws
        self.state: dict = {}
        self.closed: list[dict] = []
        self.session_id: str | None = None
        self.errors: list[dict] = []

    async def open(self) -> "LobbySocket":
        self.ws = await websockets.connect(
            f"{self.base}/lobby/ws/{self.lobby_id}",
            additional_headers={"Cookie": self.person.cookie()}, max_size=None,
        )
        self.person.sockets.append(self)
        self.reader = asyncio.create_task(self._read())
        await eventually(lambda: self.state or self.errors or self.closed, what="состояние лобби")
        return self

    async def _read(self) -> None:
        async for raw in self.ws:
            message = json.loads(raw)
            kind = message.get("msg_type")
            if kind == "session_started":
                self.session_id = message["session_id"]
            elif kind == "lobby_error":
                self.errors.append(message)
            elif kind == "lobby_closed":
                self.closed.append(message)
            elif kind is None:
                self.state = message

    async def send(self, msg_type: str, **body: Any) -> None:
        await self.ws.send(json.dumps({"user_role": self.role, "msg_type": msg_type, **body}))

    async def close(self) -> None:
        await self.ws.close()
        self.reader.cancel()
        await asyncio.gather(self.reader, return_exceptions=True)


class Seat:
    """Место за столом. Копия мира собирается так же, как в клиенте:

    оболочка → GET /visible → object_changes → дочитка тел по id.
    """

    def __init__(self, person: Person, session_id: str, role: str, *, python: bool = False) -> None:
        """python — мимо двери на Go, сразу к Python: так сверочные тесты сравнивают ответы."""
        self.person, self.session_id, self.role = person, session_id, role
        self.base = f"ws://127.0.0.1:{person.server.python_port}" if python else person.server.ws
        self.init: dict = {}
        self.objects: dict[tuple[str, str], dict] = {}
        self.acks: dict[str, dict] = {}
        self.messages: list[dict] = []
        # Сырые кадры оболочки и пакетов: по ним видно, кто их собрал.
        self.shell_raw: list[str] = []
        self.changes = 0
        self.change_log: list[dict] = []  # каждая строка object_changes и ключи её пакета
        self.fetched_bytes = 0
        self.snapshots = 0
        self.closed_by_server = False
        self._buffer: list[dict] | None = []

    async def open(self) -> "Seat":
        self.ws = await websockets.connect(
            f"{self.base}/session/ws/{self.session_id}",
            additional_headers={"Cookie": self.person.cookie()}, max_size=None,
        )
        self.person.sockets.append(self)
        self.reader = asyncio.create_task(self._read())
        await eventually(lambda: self.init or self.refused, what="session_init")
        if self.init:
            await self.snapshot()
        return self

    @property
    def refused(self) -> dict | None:
        kinds = ("session_forbidden", "session_not_found", "session_finished")
        return next((m for m in self.messages if m.get("msg_type") in kinds), None)

    async def snapshot(self) -> None:
        rows = await self.person.get(f"/session/{self.session_id}/visible")
        self.snapshots += 1
        self.objects = {(r["object_type"], r["object_id"]): r["body"] for r in rows}
        buffered, self._buffer = self._buffer or [], None
        for batch in buffered:
            await self._apply(batch)

    async def _read(self) -> None:
        try:
            async for raw in self.ws:
                message = json.loads(raw)
                kind = message.get("msg_type")
                if kind == "action_ack":
                    self.acks[message["client_msg_id"]] = message
                elif kind == "object_changes":
                    self.changes += len(message["changes"])
                    self.change_log.extend({**c, "_keys": list(message)} for c in message["changes"])
                    if self._buffer is not None:
                        self._buffer.append(message)
                    else:
                        await self._apply(message)
                else:
                    self.messages.append(message)
                    if kind in ("session_init", "session_update"):
                        self.shell_raw.append(raw)
                    if kind == "session_init":
                        self.init = message
                    elif kind == "session_update":
                        for name in message.get("fields") or []:
                            self.init[name] = message.get(name)
        except websockets.ConnectionClosed:
            pass
        self.closed_by_server = True

    async def _apply(self, message: dict) -> None:
        wanted: list[str] = []
        for change in message["changes"]:
            key = (change["object_type"], change["object_id"])
            if change["op"] in ("gone", "deleted"):
                self.objects.pop(key, None)
                continue
            item = f"{key[0]}:{key[1]}"
            if item not in wanted:
                wanted.append(item)
        for start in range(0, len(wanted), 40):
            chunk = wanted[start:start + 40]
            done = await self.person.http.get(
                f"/session/{self.session_id}/objects", params={"ids": ",".join(chunk)})
            if done.status_code != 200:
                continue
            self.fetched_bytes += len(done.content)
            got = {(r["object_type"], r["object_id"]): r["body"] for r in done.json()}
            for item in chunk:
                kind, object_id = item.split(":", 1)
                if (kind, object_id) in got:
                    self.objects[(kind, object_id)] = got[(kind, object_id)]
                else:
                    self.objects.pop((kind, object_id), None)

    async def send(self, msg_type: str, *, msg_id: str | None = None, role: str | None = None, **body: Any) -> str:
        msg_id = msg_id or uuid.uuid4().hex
        await self.ws.send(json.dumps({
            "user_role": role or self.role, "msg_type": msg_type, "client_msg_id": msg_id, **body,
        }, default=str))
        return msg_id

    async def ack(self, msg_id: str, *, timeout: float = 10.0) -> dict:
        def ready() -> dict | None:
            if msg_id not in self.acks and self.closed_by_server:
                raise AssertionError(
                    f"сокет {self.person.name} закрылся вместо ответа:\n" + self.person.server.log_tail(3000))
            return self.acks.get(msg_id)

        return await eventually(ready, timeout=timeout, what=f"подтверждение для {self.person.name}")

    async def act(self, msg_type: str, **body: Any) -> dict:
        """Действие, которое обязано пройти."""
        answer = await self.ack(await self.send(msg_type, **body))
        assert answer["ok"], f"{self.person.name}: {msg_type} отклонено" + (
            "\n" + self.person.server.log_tail(3000) if answer.get("failed") else "")
        return answer

    async def refuse(self, msg_type: str, **body: Any) -> dict:
        answer = await self.ack(await self.send(msg_type, **body))
        assert not answer["ok"], f"{self.person.name}: {msg_type} не должно было пройти"
        assert not answer.get("failed"), f"{self.person.name}: {msg_type} упало вместо отказа"
        return answer

    # ── чтение копии мира ──────────────────────────────────────────────
    def all(self, kind: str) -> list[dict]:
        return [body for (k, _), body in self.objects.items() if k == kind]

    def one(self, kind: str, object_id: str) -> dict | None:
        return self.objects.get((kind, str(object_id)))

    def scene(self, scene_id: str) -> dict:
        body = self.one("scene", scene_id)
        assert body is not None, f"{self.person.name} не видит сцену {scene_id}"
        return body

    async def close(self) -> None:
        await self.ws.close()
        self.reader.cancel()
        await asyncio.gather(self.reader, return_exceptions=True)

    async def fresh(self) -> dict[tuple[str, str], dict]:
        """Что отдаёт сервер прямо сейчас, мимо накопленной копии."""
        rows = await self.person.get(f"/session/{self.session_id}/visible")
        return {(r["object_type"], r["object_id"]): r["body"] for r in rows}
