#!/usr/bin/env python3
"""Живая проверка переговорки: тестовая игра, бот в комнате, запись и распознавание.

    scripts/check_room.py https://peregovorka.mos.ru/room/xxxx              на проде
    scripts/check_room.py https://peregovorka.mos.ru/room/xxxx --dev        на дев-стенде
    scripts/check_room.py https://peregovorka.mos.ru/room/xxxx --minutes 10

Зайдите в комнату и говорите: скрипт показывает, сколько речи записано, сколько доехало до
сервера, и печатает фразы с задержкой от слова до текста. В конце или по Ctrl+C бот выходит,
игра заканчивается. Лобби и сценарий «Проверка стола» свои, повторный запуск берёт их же.

Имена и пароли — из .dev_data/test-accounts.md: первый мастер и первый игрок нужного раздела.
Нужны httpx и websockets: они есть в .venv проекта.
"""

from __future__ import annotations

import argparse
import asyncio
import json
import sys
import time
from datetime import datetime, timezone
from pathlib import Path

import httpx
import websockets

NAME = "Проверка стола"
ACCOUNTS = Path(__file__).resolve().parent.parent / ".dev_data" / "test-accounts.md"
# В websockets 14 параметр переименовали.
HEADERS = "additional_headers" if int(websockets.__version__.split(".")[0]) >= 14 else "extra_headers"
HERO = {
    "rule_id_str": "dungeon_world", "playbook_id": "fighter", "moves": [], "custom_moves": [],
    "stats": {"str": 16, "dex": 13, "con": 15, "int": 8, "wis": 9, "cha": 12},
    "stat_modifiers": {"str": 2, "dex": 1, "con": 1, "int": -1, "wis": 0, "cha": 0},
    "state": {"temp_bonuses": [], "hold": [], "resources": []},
    "spellcasting": {"spells": []}, "move_picks": {}, "hp": 20, "max_hp": 25, "level": 1, "xp": 0,
}


def say(text: str) -> None:
    print(f"{datetime.now():%H:%M:%S}  {text}", flush=True)


def accounts(section: str) -> tuple[list[str], list[str]]:
    """Первый мастер и первый игрок раздела: [имя, пароль, роль, …]."""
    text = ACCOUNTS.read_text().split(f"## {section}", 1)[1].split("\n## ", 1)[0]
    rows = [[cell.strip() for cell in line.strip("| ").split("|")] for line in text.splitlines() if line.startswith("|")]
    return next(r for r in rows if r[2] == "мастер"), next(r for r in rows if r[2] == "игрок")


class Person:
    def __init__(self, site: str, row: list[str]) -> None:
        self.http = httpx.Client(base_url=site + "/api", timeout=30)
        self.call("POST", "/auth/login", data={"username": row[0], "password": row[1]})
        self.id = self.call("GET", "/auth/me")["id"]

    def call(self, method: str, path: str, **body):
        done = self.http.request(method, path, **body)
        if done.is_error:
            sys.exit(f"{method} {path}: {done.status_code} {done.text[:300]}")
        return done.json()


class Lobby:
    """Место одного человека в лобби."""

    async def open(self, site: str, person: Person, lobby: str, role: str) -> "Lobby":
        self.role, self.state, self.session, self.errors = role, {}, "", []
        cookie = "; ".join(f"{c.name}={c.value}" for c in person.http.cookies.jar)
        self.ws = await websockets.connect(
            f"{site.replace('http', 'ws', 1)}/api/lobby/ws/{lobby}", max_size=None, **{HEADERS: {"Cookie": cookie}})
        self.reader = asyncio.create_task(self.read())
        await self.until(lambda: self.state, "состояние лобби")
        return self

    async def read(self) -> None:
        async for raw in self.ws:
            message = json.loads(raw)
            kind = message.get("msg_type")
            if kind == "session_started":
                self.session = message["session_id"]
            elif kind == "lobby_error":
                self.errors.append(message.get("message") or str(message))
            elif kind is None:
                self.state = message

    async def send(self, kind: str, **body) -> None:
        await self.ws.send(json.dumps({"user_role": self.role, "msg_type": kind, **body}))

    async def until(self, ready, what: str) -> None:
        deadline = time.monotonic() + 30
        while not ready():
            if self.errors or time.monotonic() > deadline:
                sys.exit(f"не дождался: {what}. {' '.join(self.errors)}")
            await asyncio.sleep(0.1)


def prepare(master: Person) -> tuple[str, str, str]:
    """Сценарий с персонажем и лобби: те же, что в прошлый раз, или новые."""
    mine = [s for s in master.call("GET", "/scenarios") if s["name"] == NAME and not s.get("source_scenario_id")]
    scenario = (mine or [None])[0] or master.call(
        "POST", "/scenarios", json={"name": NAME, "rule_id_str": "dungeon_world", "data": {}})
    heroes = master.call("GET", f"/scenarios/{scenario['id']}/characters")
    heroes = heroes if isinstance(heroes, list) else heroes.get("items") or heroes.get("characters") or []
    hero = heroes[0]["id"] if heroes else master.call(
        "POST", f"/scenarios/{scenario['id']}/characters",
        data={"data": json.dumps({"name": "Пробный герой", "data": HERO, "force": True})})["character"]["id"]
    lobbies = [x for x in master.call("GET", "/lobby") if x["name"] == NAME and x["master_id"] == master.id]
    lobby = (lobbies or [None])[0] or master.call("POST", "/lobby", json={"name": NAME, "max_players": 4})
    return scenario["id"], hero, lobby["id"]


async def start(site: str, master: Person, player: Person) -> str:
    scenario, hero, lobby = prepare(master)
    gm = await Lobby().open(site, master, lobby, "master")
    await gm.send("set_lobby_open", is_open=True)
    await gm.until(lambda: gm.state.get("is_open"), "лобби открыто")
    if not gm.state.get("scenario"):
        await gm.send("select_scenario", scenario_id=scenario)
        await gm.until(lambda: gm.state.get("scenario"), "сценарий выбран")

    def me() -> dict:
        return next((p for p in gm.state.get("players") or [] if p["user"]["id"] == player.id), {})

    seat = await Lobby().open(site, player, lobby, "user")
    if not me():
        await seat.send("user_become_player", player={"name": "Игрок"})
        await gm.until(me, "игрок сел за стол")
    seat.role = "player"
    if not me().get("character_id"):
        await seat.send("select_character", character_id=hero)
        await gm.until(lambda: me().get("character_id"), "персонаж выбран")
    await seat.send("player_ready", is_ready=True)
    await gm.until(lambda: me().get("is_ready"), "игрок готов")
    await gm.send("start_session")
    await gm.until(lambda: gm.session, "игра началась")
    for person in (gm, seat):
        person.reader.cancel()
        await person.ws.close()
    return gm.session


class Room:
    """Комната глазами мастера. Пропуск живёт недолго, поэтому берётся на каждый вызов."""

    def __init__(self, site: str, master: Person, session: str) -> None:
        self.site, self.master, self.session = site, master, session

    def call(self, method: str = "GET", **patch) -> dict:
        ticket = self.master.call("POST", f"/sessions/{self.session}/table/ticket")
        base = ticket["url"] if ticket["url"].startswith("http") else self.site + ticket["url"]
        done = httpx.request(method, base + "/room", json=patch or None, timeout=30,
                             headers={"Authorization": f"Bearer {ticket['token']}"})
        if done.is_error:
            raise RuntimeError(f"сервис стола: {done.status_code} {done.text[:200]}")
        return done.json()


def watch(room: Room, until: float) -> None:
    seen: set[str] = set()
    before = ""
    while time.monotonic() < until:
        view = room.call()
        table = view.get("table") or {}
        runs = room.master.call("GET", f"/sessions/{room.session}/table/runs")
        people = {p["id"]: p["display_name"] for run in runs for p in run["participants"]}
        sent = sum(p["seconds"] for run in runs for p in run["stats"]["participants"])
        heard = ", ".join(f"{p['display_name']} {p['seconds']:.0f} с" for p in table.get("participants", [])) or "никого не слышно"
        state = table.get("status_label") or "бот заходит"
        if table.get("status") == "error":
            state += f": {table.get('status_detail')}"
        now = f"{state} · записано: {heard} · на сервере {sent:.0f} с {view['warning']}"
        if now != before:
            say(now)
            before = now
        for run in runs:
            for phrase in run["utterances"]:
                if phrase["id"] not in seen:
                    seen.add(phrase["id"])
                    lag = (datetime.now(timezone.utc) - datetime.fromisoformat(phrase["real_ended_at"])).total_seconds()
                    say(f"    {people.get(phrase['participant_id'], '?')}: «{phrase['text']}» — текст через {lag:.0f} с")
        time.sleep(5)


def main() -> None:
    args = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    args.add_argument("room", help="ссылка на комнату")
    args.add_argument("--dev", action="store_true", help="на дев-стенде, а не на проде")
    args.add_argument("--minutes", type=float, default=3, help="сколько слушать, по умолчанию 3")
    opts = args.parse_args()

    section = "Дев" if opts.dev else "Прод"
    site = "http://localhost:6602" if opts.dev else "https://testapp-shurik.dev"
    master, player = (Person(site, row) for row in accounts(section))
    session = asyncio.run(start(site, master, player))
    say(f"игра {site}/session/{session}")
    room = Room(site, master, session)
    try:
        room.call("PATCH", room_url=opts.room, inside=True)
        watch(room, time.monotonic() + opts.minutes * 60)
        room.call("PATCH", inside=False)
        say("бот вышел, жду последние фразы")
        watch(room, time.monotonic() + 40)
    except KeyboardInterrupt:
        room.call("PATCH", inside=False)
    finally:
        master.call("POST", f"/session/{session}/finish", json={"forced": False})
        say("игра закончена")


if __name__ == "__main__":
    main()
