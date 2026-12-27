"""Пробная игра мастера: настоящий стол с подставными игроками, после которого ничего не остаётся."""

from __future__ import annotations

import asyncio
import uuid

import asyncpg
import httpx
import pytest
import websockets
import world
from stand import TEST_DB, Person, Seat, eventually, pg_dsn

pytestmark = pytest.mark.asyncio

TABLES = ("scenario", "game_session", "player", "user", "player_character", "npc", "location", "game_item", "note",
          "inventory", "wallet", "session_scene", "session_log_line", "object_change", "visibility_member",
          "outbox_event", "map_object_polygon", "scene_exposure", "roll_record", "character_application")


async def counts() -> dict[str, int]:
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        return {t: await conn.fetchval(f'SELECT count(*) FROM "{t}"') for t in TABLES}
    finally:
        await conn.close()


async def sql(query: str, *args):
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        return await conn.fetchval(query, *args)
    finally:
        await conn.close()


class Double:
    """Окно подставного игрока: куки мастера, но назвалось игроком."""

    def __init__(self, owner: Person, user_id: str) -> None:
        self.owner, self.id = owner, user_id
        self.server, self.sockets = owner.server, owner.sockets
        self.headers = {"X-Test-Player": user_id}
        self.http = httpx.AsyncClient(base_url=owner.server.http, timeout=30, cookies=owner.http.cookies, headers=self.headers)

    def cookie(self) -> str:
        return self.owner.cookie()

    async def get(self, path: str):
        done = await self.http.get(path)
        assert done.status_code < 300, done.text
        return done.json()


class DoubleSeat(Seat):
    async def open(self) -> "DoubleSeat":
        real = websockets.connect
        try:
            websockets.connect = lambda url, **kw: real(f"{url}?test_player={self.person.id}", **kw)
            return await super().open()
        finally:
            websockets.connect = real


async def test_test_table_leaves_nothing(server):
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    stranger = await Person(server, f"Чужой {uuid.uuid4().hex[:6]}").sign_up(master=True)
    try:
        prep = await world.build_scenario(gm)
        path = f"/scenarios/{prep.id}/test-table"
        assert await gm.get(path) == {"test_table": None}
        before, prep_before = await counts(), await gm.get(f"/scenarios/{prep.id}")
        assert (await stranger.http.post(path, json={})).status_code == 403
        for wrong in (0, 5, "два"):
            assert (await gm.http.post(path, json={"players": wrong})).status_code == 422

        game = (await gm.post(path, {"players": 2}))["test_table"]
        sid, players = game["session_id"], game["players"]
        assert len(players) == 2 and players[0]["character_name"], game
        assert (await gm.get(path))["test_table"] == game

        # Окно игрока — это игрок, но только в руках своего мастера.
        one = Double(gm, players[0]["user_id"])
        assert (await one.get("/auth/me"))["id"] == one.id
        assert (await gm.get("/auth/me"))["id"] == gm.id
        for who, target in ((stranger, one.id), (gm, stranger.id), (gm, "мусор-id")):
            seen = await who.http.get("/auth/me", params={"test_player": target})
            assert seen.status_code == 410, seen.text
        assert (await one.http.post(path, json={})).status_code == 403

        master = await gm.sit(sid, "master")
        seat = await DoubleSeat(one, sid, "player").open()
        assert master.init and seat.init, (master.messages, seat.messages)
        clone = await sql("SELECT launched_scenario_id::text FROM game_session WHERE id = $1", uuid.UUID(sid))
        place = await sql("SELECT id::text FROM location WHERE scenario_id = $1 ORDER BY name LIMIT 1", uuid.UUID(clone))
        await master.act("add_scene", location_id=place)
        await eventually(lambda: master.all("scene"), what="сцена у мастера")

        # Правка персонажа за столом остаётся в копии; перенести её в заготовку нельзя.
        npc = await sql("SELECT id::text FROM npc WHERE scenario_id = $1 LIMIT 1", uuid.UUID(clone))
        body = {"entity_type": "npc", "entity_id": npc}
        changed = await gm.http.post(f"/scenarios/{clone}/entity-lineage/patch",
                                     json={**body, "side": "current", "fields": {"name": "Подменыш"}})
        assert changed.status_code == 200, changed.text
        for call, extra in (("sync", {"direction": "to_prep"}), ("patch", {"side": "prep", "fields": {"name": "Беда"}})):
            no = await gm.http.post(f"/scenarios/{clone}/entity-lineage/{call}", json={**body, **extra})
            assert no.status_code == 409, no.text

        # Правку своего персонажа игрок видит сразу и дочитывает как обычный игрок.
        hero = await sql("SELECT character_id::text FROM player WHERE user_id = $1", uuid.UUID(one.id))
        renamed = await gm.http.post(f"/scenarios/{clone}/entity-lineage/patch", json={
            "entity_type": "character", "entity_id": hero, "side": "current", "fields": {"name": "Пробный герой"}})
        assert renamed.status_code == 200, renamed.text
        await eventually(lambda: (seat.one("player_character", hero) or {}).get("name") == "Пробный герой",
                         what="правка дошла до игрока")

        # Нигде, кроме редактора, пробной игры не видно.
        assert sid not in str(await gm.get("/session"))
        assert clone not in str(await gm.get("/launched-scenarios"))
        lobby = (await gm.post("/lobby", {"name": "Проба", "max_players": 4}))["id"]
        found = await gm.http.get(f"/lobby/{lobby}/user_search", params={"q": "Пробный"})
        assert found.status_code == 200 and found.json() == [], found.text
        assert (await gm.http.post(f"/sessions/{sid}/table/ticket")).status_code == 409

        # Конец со стола: окно игрока узнаёт сразу, а в базе всё как было.
        ended = await gm.http.post(f"/session/{sid}/finish", json={"forced": False})
        assert ended.status_code == 200 and ended.json()["status"] == "finished", ended.text
        await eventually(lambda: any(m.get("msg_type") == "session_finished" for m in seat.messages), what="конец у игрока")
        assert await gm.get(path) == {"test_table": None}
        assert (await one.http.get("/auth/me")).status_code == 410
        assert await counts() == before
        assert await gm.get(f"/scenarios/{prep.id}") == prep_before
        await one.http.aclose()
    finally:
        await stranger.close()
        await gm.close()


async def test_new_test_table_replaces_old_one(server):
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    try:
        prep = await world.build_scenario(gm)
        path = f"/scenarios/{prep.id}/test-table"
        before = await counts()
        first = (await gm.post(path, {}))["test_table"]
        master = await gm.sit(first["session_id"], "master")
        # Игроков больше, чем персонажей: лишние садятся без персонажа.
        second = (await gm.post(path, {"players": 4}))["test_table"]
        assert len(second["players"]) == 4 and second["session_id"] != first["session_id"]
        await eventually(lambda: any(m.get("msg_type") == "session_finished" for m in master.messages), what="старая кончилась")
        assert await sql("SELECT count(*) FROM game_session WHERE id = $1", uuid.UUID(first["session_id"])) == 0

        done = await gm.http.delete(path)
        assert done.status_code == 200 and done.json() == {"test_table": None}, done.text
        assert await counts() == before
        assert (await gm.http.delete(path)).status_code == 200, "закончить нечего — не ошибка"

        # Заготовку после пробы можно удалить: связанных игр у неё нет.
        await gm.post(path, {})
        assert (await gm.http.delete(path)).status_code == 200
        assert (await gm.http.delete(f"/scenarios/{prep.id}")).status_code == 204
    finally:
        await gm.close()


async def test_kicked_double_and_forgotten_game_are_erased(server):
    """Выгнанный игрок стирается вместе с игрой, а забытую игру ядро убирает само."""
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    try:
        prep = await world.build_scenario(gm)
        path = f"/scenarios/{prep.id}/test-table"
        before = await counts()
        game = (await gm.post(path, {"players": 2}))["test_table"]
        master = await gm.sit(game["session_id"], "master")
        out = await sql("SELECT id::text FROM player WHERE user_id = $1", uuid.UUID(game["players"][0]["user_id"]))
        await master.act("kick_player", player_id=out)
        assert await sql("SELECT count(*) FROM player WHERE id = $1", uuid.UUID(out)) == 0

        # Свежую игру уборка не трогает, старую стирает: ядро убирает и сразу при старте.
        server.stop(front=True)
        server.start()
        assert (await gm.get(path))["test_table"]["session_id"] == game["session_id"]
        await sql("UPDATE game_session SET created_at = now() - interval '13 hours' WHERE id = $1", uuid.UUID(game["session_id"]))
        server.stop(front=True)
        server.start()

        for _ in range(50):
            if await counts() == before:
                break
            await asyncio.sleep(0.2)
        assert await counts() == before
        assert await gm.get(path) == {"test_table": None}
    finally:
        await gm.close()


async def test_test_table_keeps_suggested_tags(server):
    """Лобби, созданное во время пробы, подсказывает теги прошлой настоящей игры, а не пробной."""
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    try:
        prep = await world.build_scenario(gm)
        tag = (await gm.post(f"/scenarios/{prep.id}/tags", {"key": "swiss", "label": "Швейцария"}))["key"]
        played = uuid.uuid4()
        await sql("""INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status, created_at, default_tags)
                     VALUES ($1, 'Вечер', $2, $3, false, 'active', now() - interval '1 day', $4::text::json)""",
                  played, uuid.UUID(gm.id), uuid.UUID(prep.id), f'["{tag}"]')
        await gm.post(f"/scenarios/{prep.id}/test-table", {})
        lobby = (await gm.post("/lobby", {"name": "Настоящая", "max_players": 4}))["id"]
        seat = await gm.lobby(lobby, "master")
        await seat.send("select_scenario", scenario_id=prep.id)
        await eventually(lambda: seat.state.get("session_tags") == [tag], what="тег прошлого вечера")
        assert (await gm.http.delete(f"/scenarios/{prep.id}/test-table")).status_code == 200
    finally:
        await gm.close()


@pytest.mark.parametrize("rule", [None, "dungeon_world", "gumshoe", "gumshoe_with_tasks", "blades_in_the_dark", "everyone_is_john"])
async def test_empty_scenario_can_be_tried(server, rule):
    """Кнопку нажмут и на пустой заготовке: без персонажей, локаций и даже без системы правил (старый сценарий)."""
    gm = await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)
    try:
        prep = (await gm.post("/scenarios", {"name": "Пустой", "data": {}, "rule_id_str": rule or "dungeon_world"}))["id"]
        if rule is None:  # так остались сценарии, созданные до обязательных правил
            await sql("UPDATE scenario SET rule_id_str = NULL WHERE id = $1", uuid.UUID(prep))
        assert (await gm.http.get(f"/scenarios/{prep}")).status_code == 200
        path = f"/scenarios/{prep}/test-table"
        before = await counts()
        game = (await gm.post(path, {"players": 2}))["test_table"]
        sid = game["session_id"]
        assert [p["character_name"] for p in game["players"]] == [None, None]
        master = await gm.sit(sid, "master")
        one = Double(gm, game["players"][0]["user_id"])
        seat = await DoubleSeat(one, sid, "player").open()
        assert master.init and seat.init, (master.messages, seat.messages)
        for who in (gm, one):
            for part in ("visible", "theme"):
                seen = await who.http.get(f"/session/{sid}/{part}")
                assert seen.status_code == 200, (part, seen.text)
        for p in await sql("SELECT array_agg(id::text) FROM player WHERE game_session_id = $1", uuid.UUID(sid)):
            await master.act("kick_player", player_id=p)
        assert (await gm.get(path))["test_table"]["players"] == []
        assert (await gm.http.delete(path)).status_code == 200
        assert await counts() == before
        await one.http.aclose()
    finally:
        await gm.close()
