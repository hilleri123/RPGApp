"""Система правил у сценария: без неё не создать, а при смене меняется только data объектов."""

from __future__ import annotations

import io
import json
import uuid
import zipfile

import asyncpg
import pytest
import world
from stand import TEST_DB, Person, pg_dsn
from world import Table

pytestmark = pytest.mark.asyncio

SHEETS = ("npc", "game_item", "player_character", "obstacle")


async def sql(query: str, *args):
    conn = await asyncpg.connect(pg_dsn(TEST_DB))
    try:
        return await conn.fetch(query, *args)
    finally:
        await conn.close()


async def master(server) -> Person:
    return await Person(server, f"Мастер {uuid.uuid4().hex[:6]}").sign_up(master=True)


async def put(gm: Person, scenario: str, **form):
    return await gm.http.put(f"/scenarios/{scenario}", data={"name": "Тракт", **form})


async def cards(scenario: str) -> dict[str, dict]:
    """Все карточки сценария и его шаблонов целиком: что поменялось, видно сравнением."""
    sid, out = uuid.UUID(scenario), {}
    for table in SHEETS:
        where = "t.scenario_id = $1" if table != "player_character" else \
            "t.id IN (SELECT character_id FROM character_scenario WHERE scenario_id = $1)"
        for row in await sql(f"SELECT to_json(t)::text AS body FROM {table} t WHERE {where}", sid):
            body = json.loads(row["body"])
            out[body["id"]] = {k: v for k, v in body.items() if k not in ("version", "changed_at", "rule_sheets")} | {"_table": table}
    return out


async def links(scenario: str) -> list:
    """Кто что носит и что лежит в сценах: смена правил этого не касается."""
    sid = uuid.UUID(scenario)
    held = await sql("""SELECT v.npc_id::text, v.character_id::text, i.item_id::text, i.qty FROM inventory_item i
        JOIN inventory v ON v.id = i.inventory_id JOIN game_item g ON g.id = i.item_id
        WHERE g.scenario_id = $1 ORDER BY 1, 2, 3""", sid)
    scenes = await sql("""SELECT e.name, o.obstacle_id::text FROM scene_exposure e
        JOIN scene_exposure_obstacle o ON o.scene_exposure_id = e.id WHERE e.scenario_id = $1 ORDER BY 1, 2""", sid)
    return [tuple(r) for r in held] + [tuple(r) for r in scenes]


def without_data(all_cards: dict[str, dict]) -> dict[str, dict]:
    return {i: {k: v for k, v in c.items() if k != "data"} for i, c in all_cards.items()}


async def test_rules_are_required(server):
    gm = await master(server)
    try:
        for sent in ({}, {"rule_id_str": None}, {"rule_id_str": ""}):
            no = await gm.http.post("/scenarios", json={"name": "Без правил", **sent})
            assert no.status_code == 400 and no.json()["detail"] == "Выберите систему правил", no.text
        assert (await gm.http.post("/scenarios", json={"name": "x", "rule_id_str": "шашки"})).status_code == 404

        sc = (await gm.post("/scenarios", {"name": "Тракт", "rule_id_str": "dungeon_world"}))["id"]
        kept = await put(gm, sc, intro="Туман")
        assert kept.status_code == 200 and kept.json()["rule_id_str"] == "dungeon_world", "поля не было — правила прежние"
        assert (await put(gm, sc, rule_id_str="")).status_code == 400, "остаться без правил нельзя"
        assert (await put(gm, sc, rule_id_str="шашки")).status_code == 404
        assert (await gm.get(f"/scenarios/{sc}"))["rule_id_str"] == "dungeon_world"
    finally:
        await gm.close()


async def test_only_data_changes_and_comes_back(server):
    gm = await master(server)
    try:
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        before, held = await cards(prep.id), await links(prep.id)
        assert {c["_table"] for c in before.values()} == set(SHEETS) and held, before

        done = await put(gm, prep.id, rule_id_str="gumshoe")
        assert done.status_code == 200 and done.json()["rule_id_str"] == "gumshoe", done.text
        now = await cards(prep.id)
        assert without_data(now) == without_data(before), "кроме data ничего не изменилось"
        assert await links(prep.id) == held
        for card in now.values():
            assert card["data"]["rule_id_str"] == "gumshoe", card
            assert "hp" not in card["data"] and "stats" not in card["data"], card

        # Карточка живёт по новым правилам: открывается, проверяется и сохраняется.
        npc = prep.npcs[next(iter(prep.npcs))]
        card = await gm.get(f"/scenarios/{prep.id}/npcs/{npc}")
        saved = await gm.http.put(f"/scenarios/{prep.id}/npcs/{npc}", data={"data": json.dumps({
            "name": card["name"], "data": {**card["data"], "skills": {"health": 7}}, "force": False,
            "description_for_master": "м", "description_for_players": "и"})})
        assert saved.status_code == 200 and saved.json()["ok"], saved.text

        assert (await put(gm, prep.id, rule_id_str="dungeon_world")).status_code == 200
        back = await cards(prep.id)
        assert {i: c["data"] for i, c in back.items()} == {i: c["data"] | {"rule_id_str": "dungeon_world"} for i, c in before.items()}

        # А в Gumshoe ждёт то, что мастер там успел вписать.
        assert (await put(gm, prep.id, rule_id_str="gumshoe")).status_code == 200
        assert (await cards(prep.id))[npc]["data"]["skills"] == {"health": 7}
    finally:
        await gm.close()


async def test_copy_and_archive_keep_the_other_sheets(server):
    gm = await master(server)
    try:
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        sheets = {c["name"]: c["data"] for c in (await cards(prep.id)).values()}
        plain = await gm.http.get(f"/scenarios/{prep.id}/export/archive")
        assert (await put(gm, prep.id, rule_id_str="gumshoe")).status_code == 200
        twin = (await gm.post(f"/scenarios/{prep.id}/duplicate", {}))["id"]
        packed = await gm.http.get(f"/scenarios/{prep.id}/export/archive")
        assert plain.status_code == packed.status_code == 200
        with zipfile.ZipFile(io.BytesIO(plain.content)) as z:
            assert not any(b"rule_sheets" in z.read(n) for n in z.namelist()), "правила не меняли — архив прежний"
        await gm.http.delete(f"/scenarios/{prep.id}")
        back = await gm.http.post("/scenarios/import/archive", files={"file": ("x.zip", packed.content, "application/zip")})
        assert back.status_code == 200 and back.json()["imported"], back.text
        for what, scenario in {"дубль": twin, "архив": back.json()["id"]}.items():
            assert (await put(gm, scenario, rule_id_str="dungeon_world")).status_code == 200
            now = {c["name"]: c["data"] for c in (await cards(scenario)).values()}
            assert now == {n: d | {"rule_id_str": "dungeon_world"} for n, d in sheets.items()}, what
    finally:
        await gm.close()


async def test_gumshoe_games_share_cards(server):
    gm = await master(server)
    try:
        sc = (await gm.post("/scenarios", {"name": "Дело", "rule_id_str": "gumshoe"}))["id"]
        npc = await world.add_npc(gm, sc, "Гуль", data={"skills": {"health": 5}, "hitThreshold": 3})
        clue = {"base_text": "Сейф закрыт", "investigative_skills": [],
                "spends": [{"id": str(uuid.uuid4()), "name": "Шифр", "cost": 1, "info": "1-2-3", "purchased_by": []}]}
        safe = uuid.uuid4()
        await sql("INSERT INTO obstacle (id, scenario_id, name, data, tags) VALUES ($1, $2, 'Сейф', $3::text::json, '[\"hidden\"]')",
                  safe, uuid.UUID(sc), json.dumps(clue))
        assert (await put(gm, sc, rule_id_str="trail_of_cthulhu")).status_code == 200
        now = await cards(sc)
        assert now[npc]["data"]["skills"] == {"health": 5} and now[npc]["data"]["hitThreshold"] == 3, now[npc]
        assert now[str(safe)]["data"] == clue | {"rule_id_str": "trail_of_cthulhu"}, now[str(safe)]
        # В Dungeon World у препятствий полей нет, но улики не пропали.
        assert (await put(gm, sc, rule_id_str="dungeon_world")).status_code == 200
        assert (await cards(sc))[str(safe)]["data"] == {"rule_id_str": "dungeon_world"}
        assert (await put(gm, sc, rule_id_str="gumshoe")).status_code == 200
        assert (await cards(sc))[str(safe)]["data"] == clue | {"rule_id_str": "gumshoe"}
    finally:
        await gm.close()


async def test_template_packs_follow_the_rules(server):
    gm = await master(server)
    try:
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        full = await gm.get(f"/scenarios/{prep.id}")
        own, library = full["template_set_id"], next(p for p in full["linked_template_set_ids"] if p != full["template_set_id"])
        common = {"description_for_master": "м", "description_for_players": "и", "force": True}
        orc = (await gm.post(f"/template_sets/{own}/npcs", form={"name": "Орк", "data": {"hp": 9}, **common}))["npc"]["id"]
        twin = (await gm.post(f"/scenarios/{prep.id}/duplicate", {}))["id"]
        twin_before = await gm.get(f"/scenarios/{twin}")

        async def names(scenario: str) -> list[str]:
            return sorted(n["name"] for n in await gm.get(f"/scenarios/{scenario}/template_npcs"))

        async def troll() -> dict:
            return json.loads((await sql("SELECT data::text AS d FROM npc WHERE id = $1", uuid.UUID(prep.templates["npc"])))[0]["d"])

        assert "Орк" in await names(prep.id) and "Тролль" in await names(prep.id)
        twin_names, troll_before = await names(twin), await troll()

        assert (await put(gm, prep.id, rule_id_str="gumshoe")).status_code == 200
        now = await gm.get(f"/scenarios/{prep.id}")
        assert await names(prep.id) == ["Орк"], "свой шаблон переехал, общий набор чужих правил не действует"
        assert library not in now["linked_template_set_ids"]
        shown = await gm.get(f"/scenarios/{prep.id}/template_npcs")
        assert shown[0]["data"]["rule_id_str"] == "gumshoe" and "hp" not in shown[0]["data"], shown
        packs = {str(r["id"]): r["rule_id_str"] for r in await sql("SELECT id, rule_id_str FROM entity_pack")}
        assert packs[library] == "dungeon_world" and packs[now["template_set_id"]] == "gumshoe"
        # Ни общий набор, ни копия сценария смены не заметили.
        assert await troll() == troll_before
        assert await names(twin) == twin_names and await gm.get(f"/scenarios/{twin}") == twin_before

        assert (await put(gm, prep.id, rule_id_str="dungeon_world")).status_code == 200
        assert await names(prep.id) == ["Орк", "Тролль"], "общий набор снова действует, шаблоны не задвоились"
        assert orc
    finally:
        await gm.close()


async def test_launched_game_keeps_its_rules(server):
    t = Table(server)
    try:
        await t.gather(extras=True)
        await t.start()
        copy_before = await cards(t.launched_id)
        assert copy_before
        fixed = await put(t.gm, t.launched_id, rule_id_str="gumshoe")
        assert fixed.status_code == 409 and "заготовке" in fixed.json()["detail"], fixed.text
        same = await put(t.gm, t.launched_id, rule_id_str="dungeon_world")
        assert same.status_code == 200, "название и описание у запущенного правятся как раньше"

        assert (await put(t.gm, t.prep.id, rule_id_str="gumshoe")).status_code == 200
        assert {i: c["data"] for i, c in (await cards(t.launched_id)).items()} == {i: c["data"] for i, c in copy_before.items()}
        shown = await t.gm.get(f"/scenarios/{t.launched_id}/template_npcs")
        assert {"Тролль"} <= {n["name"] for n in shown}, "шаблоны запущенной игры на месте"

        # Между сторонами с разными правилами переносится всё, кроме data.
        base = f"/scenarios/{t.launched_id}/entity-lineage"
        npc = next(i for i, c in copy_before.items() if c["_table"] == "npc" and c["source_entity_id"])
        source = copy_before[npc]["source_entity_id"]
        body = {"entity_type": "npc", "entity_id": npc}
        named = await t.gm.http.post(f"{base}/patch", json={**body, "side": "current", "fields": {"name": "Переименован"}})
        assert named.status_code == 200, named.text
        assert (await t.gm.http.post(f"{base}/sync", json={**body, "direction": "to_prep"})).status_code == 200
        prep_npc = (await cards(t.prep.id))[source]
        assert prep_npc["name"] == "Переименован" and prep_npc["data"]["rule_id_str"] == "gumshoe" and "hp" not in prep_npc["data"], prep_npc
        no = await t.gm.http.post(f"{base}/patch", json={**body, "side": "prep", "fields": {"data": copy_before[npc]["data"]}})
        assert no.status_code == 400 and "правила" in no.json()["detail"], no.text
        fresh = await world.add_npc(t.gm, t.launched_id, "Новичок")
        added = await t.gm.http.post(f"{base}/npc/{fresh}/ensure-prep")
        assert added.status_code == 200, added.text
        (made,) = [c for c in (await cards(t.prep.id)).values() if c["name"] == "Новичок"]
        assert made["data"]["rule_id_str"] == "gumshoe" and "hp" not in made["data"], made
    finally:
        await t.close()


async def test_changed_scenario_can_be_played(server):
    t = Table(server)
    try:
        await t.gather(extras=True)
        assert (await put(t.gm, t.prep.id, rule_id_str="gumshoe")).status_code == 200
        await t.start()
        village = await t.open_scene("Деревня")
        for hero in ("Бран", "Искра"):
            await t.m.act("move_character_to_scene", scene_id=village, character_id=t.hero(hero))
        assert '"rule_id_str": "gumshoe"' in json.dumps(t.m.init), "стол идёт по новым правилам"
        await t.finish()
    finally:
        await t.close()


async def test_rules_service_down_changes_nothing(server):
    gm = await master(server)
    try:
        prep = await world.build_scenario(gm)
        before = await cards(prep.id)
        server.rules.down = True
        try:
            no = await put(gm, prep.id, rule_id_str="gumshoe", intro="не сохранится")
        finally:
            server.rules.down = False
        assert no.status_code == 503, no.text
        assert await cards(prep.id) == before
        now = await gm.get(f"/scenarios/{prep.id}")
        assert now["rule_id_str"] == "dungeon_world" and now["intro"] != "не сохранится", now
    finally:
        await gm.close()
