"""Небольшой мир Dungeon World и стол: мастер и два игрока за запущенной сессией."""

from __future__ import annotations

import base64
import json
import uuid
from dataclasses import dataclass, field
from typing import Any

import asyncpg
from stand import TEST_DB, LobbySocket, Person, Seat, Server, eventually, pg_dsn

PNG = "data:image/png;base64," + base64.b64encode(b"\x89PNG\r\n\x1a\n" + b"0" * 64).decode()
HERO = {
    "rule_id_str": "dungeon_world", "playbook_id": "fighter", "moves": [], "custom_moves": [],
    "stats": {"str": 16, "dex": 13, "con": 15, "int": 8, "wis": 9, "cha": 12},
    "stat_modifiers": {"str": 2, "dex": 1, "con": 1, "int": -1, "wis": 0, "cha": 0},
    "state": {"temp_bonuses": [], "hold": [], "resources": []},
    "spellcasting": {"spells": []}, "move_picks": {}, "hp": 20, "max_hp": 25, "level": 1, "xp": 0,
}


@dataclass
class Scenario:
    id: str
    places: dict[str, str] = field(default_factory=dict)
    npcs: dict[str, str] = field(default_factory=dict)
    items: dict[str, str] = field(default_factory=dict)
    heroes: dict[str, str] = field(default_factory=dict)
    notes: dict[str, str] = field(default_factory=dict)
    track: str = ""
    templates: dict[str, str] = field(default_factory=dict)


async def add_place(master: Person, scenario_id: str, name: str, parent: str | None = None, **extra: Any) -> str:
    body = await master.post(f"/scenarios/{scenario_id}/locations", form={
        "name": name, "description_for_master": f"тайна: {name}", "description_for_players": name,
        "parent_location_id": parent, "force": True, "data": {}, **extra,
    })
    return body["location"]["id"]


async def add_npc(master: Person, scenario_id: str, name: str, **extra: Any) -> str:
    body = await master.post(f"/scenarios/{scenario_id}/npcs", form={
        "name": name, "description_for_master": f"тайна: {name}", "description_for_players": name,
        "force": True, "data": {"hp": 6, "max_hp": 6}, **extra,
    })
    return body["npc"]["id"]


async def add_item(master: Person, scenario_id: str, name: str, **extra: Any) -> str:
    body = await master.post(f"/scenarios/{scenario_id}/items", form={
        "name": name, "description_for_master": f"тайна: {name}", "description_for_players": name,
        "force": True, "data": {}, **extra,
    })
    return body["item"]["id"]


async def add_hero(master: Person, scenario_id: str, name: str, items: list[str] = (), **extra: Any) -> str:
    body = await master.post(f"/scenarios/{scenario_id}/characters", form={
        "name": name, "data": HERO, "force": True, "owned_items": [{"item_id": i} for i in items], **extra,
    })
    return body["character"]["id"]


async def add_extras(master: Person, world: Scenario) -> None:
    """Звук, слитки по 10 монет, полигон на карте, экспозиция леса и пак шаблонов для фабрики."""
    done = await master.http.put(f"/scenarios/{world.id}/currencies", json=[
        {"id": "coin", "title": "Монета", "rate": 1}, {"id": "bar", "title": "Слиток", "rate": 10}])
    assert done.status_code == 200, done.text
    done = await master.http.post("/audio", params={"name": "Лесной шум"},
                                  files={"file": ("forest.mp3", b"ID3" + b"0" * 64, "audio/mpeg")})
    assert done.status_code == 201, done.text
    world.track = done.json()["id"]

    pack = await master.post("/rules/dungeon_world/entity_packs", {
        "name": "Чудища", "tags": [], "rule_id_str": "dungeon_world"})
    base = f"/template_sets/{pack['id']}"
    common = {"description_for_master": "", "description_for_players": "", "force": True}
    npc = await master.post(f"{base}/npcs", form={"name": "Тролль", "data": {"hp": 9, "max_hp": 9}, **common})
    item = await master.post(f"{base}/items", form={"name": "Верёвка", "data": {}, **common})
    hero = await master.post(f"{base}/characters", form={"name": "Наёмник", "data": HERO, "force": True})
    world.templates = {"npc": npc["npc"]["id"], "item": item["item"]["id"], "character": hero["character"]["id"]}
    await master.post(f"/scenarios/{world.id}/template_sets/{pack['id']}")

    forest = world.places["лес"]
    done = await master.http.put(f"/scenarios/{world.id}/locations/{forest}", data={"data": json.dumps({
        "name": "Лес", "description_for_master": "тайна: Лес", "description_for_players": "Лес",
        "force": True, "data": {}, "sublocations": [{"id": world.places["пещера"], "name": "Пещера"}],
        "map_objects": [{
            "name": "Тропа", "source_location_id": forest, "is_shown": False, "color": "#ff0000",
            "polygon_list": [{"x": 0, "y": 0}, {"x": 5, "y": 0}, {"x": 5, "y": 5}],
        }],
        "scene_exposures": [{
            "name": "Засада", "npc_ids": [world.npcs["Староста"]], "item_ids": [world.items["Сундук"]],
            "template_npc_ids": [{"id": world.templates["npc"], "qty": 2}],
            "template_item_ids": [{"id": world.templates["item"], "qty": 1}],
            "obstacles": [{"name": "Бурелом", "description_for_players": "Бурелом", "data": {}}],
            "audio_ids": [{"audio_track_id": world.track}],
        }],
    })})
    assert done.status_code == 200 and done.json().get("ok", True), done.text


async def build_scenario(master: Person) -> Scenario:
    made = await master.post("/scenarios", {"name": "Тракт", "rule_id_str": "dungeon_world", "data": {}})
    world = Scenario(id=made["id"])
    world.places["деревня"] = await add_place(master, world.id, "Деревня", excalidraw_map_json={"elements": [{
        "id": "square", "type": "rectangle", "x": 0, "y": 0, "width": 400, "height": 300,
    }]})
    world.places["лес"] = await add_place(master, world.id, "Лес")
    world.places["пещера"] = await add_place(master, world.id, "Пещера", parent=world.places["лес"])
    for name in ("Гоблин", "Волк", "Староста"):
        world.npcs[name] = await add_npc(master, world.id, name)
    for name in ("Меч", "Лук", "Факел", "Сундук"):
        world.items[name] = await add_item(master, world.id, name)
    world.heroes["Бран"] = await add_hero(master, world.id, "Бран", [world.items["Меч"]])
    world.heroes["Искра"] = await add_hero(master, world.id, "Искра", [world.items["Лук"]])
    note = await master.post(f"/scenarios/{world.id}/notes", {"name": "Слух", "text": "В лесу неспокойно", "tags": []})
    world.notes["Слух"] = note["id"]
    return world


class Table:
    """Запущенный стол. Имена те же, что в заготовке, а id — уже запущенной копии."""

    def __init__(self, server: Server) -> None:
        self.server = server
        self.people: list[Person] = []
        self.seats: list[Seat] = []

    async def gather(self, *, extras: bool = False, build=build_scenario) -> "Table":
        tail = uuid.uuid4().hex[:8]
        self.gm = await Person(self.server, f"Мастер {tail}").sign_up(master=True)
        self.p1 = await Person(self.server, f"Первый {tail}").sign_up()
        self.p2 = await Person(self.server, f"Вторая {tail}").sign_up()
        self.people = [self.gm, self.p1, self.p2]
        self.prep = await build(self.gm)
        if extras:
            await add_extras(self.gm, self.prep)
        return self

    async def start(self, *, launched_id: str | None = None, tags: list[str] | None = None) -> "Table":
        lobby = await self.gm.post("/lobby", {"name": "Вечер", "max_players": 4})
        self.lobby_id = lobby["id"]
        gm = await self.gm.lobby(self.lobby_id, "master")
        await gm.send("set_lobby_open", is_open=True)
        await eventually(lambda: gm.state.get("is_open"), what="лобби открыто")
        if launched_id:
            await gm.send("select_launched_scenario", launched_scenario_id=launched_id)
        else:
            await gm.send("select_scenario", scenario_id=self.prep.id)
        await eventually(lambda: gm.state.get("scenario"), what="сценарий выбран")
        self.suggested_tags = list(gm.state["session_tags"])
        if tags is not None:
            await gm.send("select_tags", tags=tags)
            wanted = [t for t in tags if t != "чужой"]
            await eventually(lambda: gm.state["session_tags"] == wanted, what="тег игры выбран")

        sockets: list[LobbySocket] = [gm]
        for person, hero in ((self.p1, "Бран"), (self.p2, "Искра")):
            seat = await person.lobby(self.lobby_id, "user")
            sockets.append(seat)
            await seat.send("user_become_player", player={"name": person.name})

            def me(p: Person = person) -> dict | None:
                return next((x for x in gm.state.get("players") or [] if x["user"]["id"] == p.id), None)

            await eventually(me, what=f"{person.name} стал игроком")
            seat.role = "player"
            if not me().get("character_id"):
                assert not launched_id, "во втором подходе персонаж должен подставиться сам"
                await seat.send("select_character", character_id=self.prep.heroes[hero])
                await eventually(lambda: me().get("character_id"), what="персонаж выбран")
            await seat.send("player_ready", is_ready=True)
            await eventually(lambda: me().get("is_ready"), what="игрок готов")
        await gm.send("start_session")
        await eventually(lambda: gm.session_id or gm.errors, timeout=20, what="старт сессии")
        assert gm.session_id, gm.errors
        self.session_id = gm.session_id
        for socket in sockets:
            await socket.close()
        await self.sit_down()
        return self

    async def sit_down(self) -> None:
        self.m = await self.gm.sit(self.session_id, "master")
        self.a = await self.p1.sit(self.session_id, "player")
        self.b = await self.p2.sit(self.session_id, "player")
        self.seats = [self.m, self.a, self.b]
        conn = await asyncpg.connect(pg_dsn(TEST_DB))
        try:
            self.launched_id = str(await conn.fetchval(
                "SELECT scenario_id FROM game_session WHERE id = $1", uuid.UUID(self.session_id)))
        finally:
            await conn.close()

    async def stand_up(self) -> None:
        for seat in self.seats:
            await seat.close()
        self.seats = []

    async def finish(self) -> None:
        await self.gm.post(f"/session/{self.session_id}/finish", {"forced": False})
        await self.stand_up()

    async def close(self) -> None:
        await self.stand_up()
        for person in self.people:
            await person.close()

    def find(self, kind: str, name: str) -> str:
        found = [b["id"] for b in self.m.all(kind) if b.get("name") == name]
        assert len(found) == 1, f"{kind} «{name}»: нашлось {len(found)}"
        return found[0]

    def place(self, name: str) -> str:
        return self.find("location", name)

    def npc(self, name: str) -> str:
        return self.find("npc", name)

    def item(self, name: str) -> str:
        return self.find("game_item", name)

    def prep_item(self, name: str) -> str:
        """Предмет по имени, даже если он лежит у кого-то в сумке."""
        for body in self.m.all("game_item"):
            if body.get("name") == name:
                return body["id"]
        for bag in self.m.all("inventory"):
            for item in bag["items"]:
                if item["name"] == name:
                    return item["item_id"]
        raise AssertionError(f"нет предмета «{name}»")

    def hero(self, name: str) -> str:
        return self.find("player_character", name)

    async def open_scene(self, place: str) -> str:
        before = {s["id"] for s in self.m.all("scene")}
        await self.m.act("add_scene", location_id=self.place(place))
        return await eventually(
            lambda: next((s["id"] for s in self.m.all("scene") if s["id"] not in before), None),
            what=f"сцена «{place}» у мастера")

    async def settle(self) -> None:
        """Все догнали журнал: копия каждого равна тому, что отдаёт сервер."""
        for seat in self.seats:
            async def same(s: Seat = seat) -> bool:
                return comparable(await s.fresh()) == comparable(s.objects)

            try:
                await eventually(same, timeout=6)
            except AssertionError:
                fresh, mine = comparable(await seat.fresh()), comparable(seat.objects)
                raise AssertionError(f"{seat.person.name} отстал от сервера: {difference(mine, fresh)}") from None


    async def shell_matches_reconnect(self) -> None:
        """Оболочка сессии у каждого та же, что получит переподключившийся."""
        for seat in self.seats:
            again = await seat.person.sit(self.session_id, seat.role)
            try:
                def same(s: Seat = seat, a: Seat = again) -> bool:
                    return all(s.init.get(f) == a.init.get(f) for f in SHELL if f in a.init)

                try:
                    await eventually(same, timeout=4)
                except AssertionError:
                    bad = {f: (seat.init.get(f), again.init.get(f)) for f in SHELL
                           if seat.init.get(f) != again.init.get(f)}
                    raise AssertionError(f"{seat.person.name}: после переподключения другое: {str(bad)[:1500]}") from None
            finally:
                await again.close()


# Поля, которые приходят целиком, мимо журнала объектов.
SHELL = (
    "players", "self_player", "dispatches", "message_replies", "notifications", "observers", "settings",
    "map_overlays", "timeline", "audio_player", "presented_entity", "data_revealed_entities", "player_seen",
)

# Пересчитывается на чтении и версию не двигает намеренно.
_VOLATILE = {"available_actions_by_role", "changed_at", "version", "updated_at"}


def _clean(value: Any) -> Any:
    if isinstance(value, dict):
        return {k: _clean(v) for k, v in value.items() if k not in _VOLATILE}
    if isinstance(value, list):
        return [_clean(v) for v in value]
    return value


def comparable(objects: dict) -> dict:
    return {key: _clean(body) for key, body in objects.items()}


def difference(old: dict, new: dict) -> str:
    """Короткая разница двух снимков мира для сообщения об ошибке."""
    out = []
    for key in sorted(set(old) | set(new)):
        if key not in new:
            out.append(f"пропал {key[0]} {old[key].get('name') or key[1]}")
        elif key not in old:
            out.append(f"появился {key[0]} {new[key].get('name') or key[1]}")
        elif old[key] != new[key]:
            fields = [f for f in sorted(set(old[key]) | set(new[key])) if old[key].get(f) != new[key].get(f)]
            out.append(f"изменился {key[0]} {new[key].get('name') or key[1]}: " + "; ".join(
                f"{f}: {str(old[key].get(f))[:160]} → {str(new[key].get(f))[:160]}" for f in fields))
    return " | ".join(out) or "нет разницы"


class Move:
    """Один ход: шаги от разных людей и ожидание стадии."""

    def __init__(self, table, key: str) -> None:
        self.t, self.key, self.id = table, key, ""

    async def start(self, seat) -> "Move":
        await seat.act("run_scene_action", scene_id=self.t.scene_id, action_key=self.key)
        self.id = (await eventually(
            lambda: [a for a in seat.all("action") if a["status"] == "active" and a["actionKey"] == self.key],
            what=self.key))[0]["id"]
        return self

    async def step(self, seat, stage: str, **data) -> None:
        await seat.act("submit_action_step", action_id=self.id, input=data)
        await eventually(lambda: self.now()["stageKey"].endswith(stage), what=f"{self.key}: {stage}, а не {self.now()}")

    def now(self) -> dict:
        action = self.t.m.one("action", self.id)  # мастер видит все ходы
        assert not action.get("issues"), action["issues"]
        return action["workflow"]


def sheet(t, name: str) -> dict:
    return t.m.one("player_character", t.hero(name))["data"]
