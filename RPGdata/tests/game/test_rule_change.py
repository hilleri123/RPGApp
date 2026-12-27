"""Система правил у сценария: без неё не создать, а при смене меняется только data объектов."""

from __future__ import annotations

import io
import json
import uuid
import zipfile

import asyncpg
import pytest
import world
from stand import TEST_DB, Person, eventually, pg_dsn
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


async def test_new_templates_go_into_the_own_pack(server):
    """У своего и общего набора один номер по порядку: основным всё равно остаётся свой, а у копии сценария — её собственный."""
    gm = await master(server)
    try:
        prep = await world.build_scenario(gm)
        own = (await gm.get(f"/scenarios/{prep.id}"))["template_set_id"]
        await world.add_extras(gm, prep)

        async def main(scenario: str) -> str:
            return (await gm.get(f"/scenarios/{scenario}"))["template_set_id"]

        async def move_to_the_end(scenario: str, pack: str) -> None:
            """Строка привязки ложится в таблицу последней, как после любой её правки."""
            (row,) = await sql("DELETE FROM scenario_entity_pack_link WHERE scenario_id = $1 AND pack_id = $2 RETURNING id, order_num",
                               uuid.UUID(scenario), uuid.UUID(pack))
            await sql("INSERT INTO scenario_entity_pack_link (id, scenario_id, pack_id, enabled, order_num) VALUES ($1, $2, $3, true, $4)",
                      row["id"], uuid.UUID(scenario), uuid.UUID(pack), row["order_num"])

        await move_to_the_end(prep.id, own)
        assert await main(prep.id) == own, "новые шаблоны ушли бы в общий набор"
        common = {"description_for_master": "м", "description_for_players": "и", "force": True}
        await gm.post(f"/template_sets/{own}/npcs", form={"name": "Орк", "data": {"hp": 9}, **common})

        twin = (await gm.post(f"/scenarios/{prep.id}/duplicate", {}))["id"]
        twin_own = await main(twin)
        assert twin_own != own, "копия писала бы шаблоны в набор оригинала"
        copied = await sql("SELECT n.name FROM entity_pack_member m JOIN npc n ON n.id = m.entity_id WHERE m.pack_id = $1", uuid.UUID(twin_own))
        assert [r["name"] for r in copied] == ["Орк"], "скопирован свой набор, а не общий"
        shown = sorted(n["name"] for n in await gm.get(f"/scenarios/{twin}/template_npcs"))
        assert shown == ["Орк", "Тролль"], "шаблоны в копии не двоятся"

        # Копия копии: к набору первой копии привязаны уже двое, как и к набору оригинала.
        third = await main((await gm.post(f"/scenarios/{twin}/duplicate", {}))["id"])
        await move_to_the_end(twin, twin_own)
        assert await main(twin) == twin_own and await main(prep.id) == own and third not in (own, twin_own)
    finally:
        await gm.close()


async def test_launched_game_keeps_its_rules(server):
    t = Table(server)
    try:
        await t.gather(extras=True)
        own = (await t.gm.get(f"/scenarios/{t.prep.id}"))["template_set_id"]
        await t.gm.post(f"/template_sets/{own}/npcs", form={
            "name": "Орк", "data": {"hp": 9}, "description_for_master": "м", "description_for_players": "и", "force": True})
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
        assert sorted((n["name"], n["data"]["rule_id_str"]) for n in shown) == [
            ("Орк", "dungeon_world"), ("Тролль", "dungeon_world")], "шаблоны запущенной игры на месте, и свои, и общие"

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


def as_client_sends(exposures: list[dict]) -> list[dict]:
    """Заготовки сцены из ответа карточки в том виде, в каком их шлёт редактор (sceneExposure.ts)."""
    return [{
        "id": e["id"], "name": e["name"], "order_num": e["order_num"], "tags": e["tags"] or [],
        "npc_ids": [n["id"] for n in e["npcs"]], "item_ids": [i["id"] for i in e["items"]],
        "template_npc_ids": [{"id": x["template_npc"]["id"], "qty": x["qty"]} for x in e["template_npc_links"]],
        "template_item_ids": [{"id": x["template_item"]["id"], "qty": x["qty"]} for x in e["template_item_links"]],
        "audio_ids": [{"audio_track_id": a["audio_track_id"]} for a in e["audio_tracks"]],
        "obstacles": [{k: o[k] for k in ("id", "name", "description_for_master", "description_for_players", "data", "tags")}
                      for o in e["obstacles"]],
    } for e in exposures]


async def save_place(gm: Person, scenario: str, place: str, **changed):
    full = await gm.get(f"/scenarios/{scenario}/locations/{place}")
    body = {"name": full["name"], "description_for_master": full["description_for_master"],
            "description_for_players": full["description_for_players"], "data": full["data"] or {}, "force": True,
            "sublocations": [], "scene_exposures": as_client_sends(full["scene_exposures"]), **changed}
    return await gm.http.put(f"/scenarios/{scenario}/locations/{place}", data={"data": json.dumps(body)})


async def test_scene_exposures_survive_the_change(server):
    """Заготовка сцены с шаблоном из общего набора прежних правил сохраняется и срабатывает за столом."""
    t = Table(server)
    try:
        await t.gather(extras=True)
        assert (await put(t.gm, t.prep.id, rule_id_str="gumshoe")).status_code == 200
        saved = await save_place(t.gm, t.prep.id, t.prep.places["лес"])
        assert saved.status_code == 200 and saved.json().get("ok", True), saved.text
        await t.start()
        scene = await t.open_scene("Лес")
        forest = next(b for b in t.m.all("location") if b["name"] == "Лес")
        await t.m.act("apply_exposition", scene_id=scene, from_location_id=forest["id"],
                      exposition_id=forest["scene_exposures"][0]["id"])
        fresh = await eventually(lambda: [b for b in t.m.all("npc") if b["name"] == "Тролль"], what="тролль вышел на сцену")
        for body in fresh:
            assert body["data"]["rule_id_str"] == "gumshoe" and "hp" not in body["data"], body["data"]
    finally:
        await t.close()


async def test_saved_exposure_keeps_its_obstacles(server):
    """Раньше каждое сохранение заводило препятствия заново, а прежние строки оставались в сценарии навсегда."""
    gm = await master(server)
    try:
        prep = await world.build_scenario(gm)
        await world.add_extras(gm, prep)
        forest, sid = prep.places["лес"], uuid.UUID(prep.id)

        async def rows() -> dict[str, dict]:
            found = await sql("SELECT id::text, name, data::text AS data, tags::text AS tags FROM obstacle WHERE scenario_id = $1", sid)
            return {r["id"]: dict(r) for r in found}

        (wood, before), = (await rows()).items()
        await sql("""UPDATE obstacle SET data = '{"сучья": 3}', tags = '["hidden"]' WHERE id = $1""", uuid.UUID(wood))
        assert (await put(gm, prep.id, rule_id_str="gumshoe")).status_code == 200
        full = await gm.get(f"/scenarios/{prep.id}/locations/{forest}")
        sent = as_client_sends(full["scene_exposures"])
        sent[0]["obstacles"][0]["name"] = "Бурелом у ручья"
        sent[0]["obstacles"].append({"id": None, "name": "Ров", "data": {}, "tags": []})
        for _ in range(2):
            saved = await save_place(gm, prep.id, forest, scene_exposures=sent)
            assert saved.status_code == 200, saved.text
            sent = as_client_sends(saved.json()["location"]["scene_exposures"])
        now = await rows()
        assert sorted(r["name"] for r in now.values()) == ["Бурелом у ручья", "Ров"], now
        assert now[wood]["name"] == "Бурелом у ручья" and json.loads(now[wood]["tags"]) == ["hidden"], now
        assert (await put(gm, prep.id, rule_id_str="dungeon_world")).status_code == 200
        assert json.loads((await rows())[wood]["data"])["сучья"] == 3, "прежние поля вернулись и после правки"

        # Убрали из заготовки — строки больше нет; удалили локацию — нет и остальных.
        sent[0]["obstacles"] = [o for o in sent[0]["obstacles"] if o["name"] == "Ров"]
        assert (await save_place(gm, prep.id, forest, scene_exposures=sent)).status_code == 200
        assert [r["name"] for r in (await rows()).values()] == ["Ров"]
        assert (await gm.http.delete(f"/scenarios/{prep.id}/locations/{forest}")).status_code == 204
        assert await rows() == {}
        assert before
    finally:
        await gm.close()


async def test_campaign_brings_things_into_other_rules(server):
    """Перенос кампании в сценарий с другими правилами: вещи и NPC приезжают с их чистым листом, а не с чужими полями."""
    gm = await master(server)
    try:
        prep = (await gm.post("/scenarios", {"name": "Дело", "rule_id_str": "gumshoe"}))["id"]
        camp = (await gm.post("/campaigns", {"name": "Поход", "scenarios": [{"scenario_id": prep, "order_num": 1}]}))["id"]
        dw = {"hp": 3, "rule_id_str": "dungeon_world"}
        carry = {"version": 2, "player_user_ids": [], "characters_by_user": {}, "npcs": [
            {"name": "Пленник", "data": dw, "owned_items": [{"name": "Нож", "data": {"damage": "d6", "rule_id_str": "dungeon_world"}}]}],
            "items": [{"name": "Карта", "data": {"rule_id_str": "gumshoe", "own": 1}}]}
        await sql("UPDATE campaign SET carryover_state = $1::json, current_step_index = 1 WHERE id = $2", json.dumps(carry), uuid.UUID(camp))
        done = await gm.http.post(f"/campaigns/{camp}/start-session", json={"step_index": 0})
        assert done.status_code == 200, done.text
        (launched,) = await sql("SELECT launched_scenario_id AS id FROM game_session WHERE id = $1", uuid.UUID(done.json()["session_id"]))
        now = {c["name"]: c["data"] for c in (await cards(str(launched["id"]))).values()}
        assert now["Пленник"]["rule_id_str"] == "gumshoe" and "hp" not in now["Пленник"], now["Пленник"]
        assert now["Нож"]["rule_id_str"] == "gumshoe" and "damage" not in now["Нож"], now["Нож"]
        assert now["Карта"]["own"] == 1, "своё не тронуто"
    finally:
        await gm.close()


async def test_open_lobby_follows_the_rules(server):
    """Правила сменили, пока сценарий выбран в лобби: лобби показывает новые, а заявка по прежним снимается."""
    t = Table(server)
    try:
        await t.gather()
        hero, app = uuid.uuid4(), uuid.uuid4()
        await sql("INSERT INTO player_character (id, name, tags, data) VALUES ($1, 'Гость', '[]', '{\"rule_id_str\": \"dungeon_world\"}')", hero)
        await sql("""INSERT INTO character_application (id, user_id, rule_id_str, name, tags, data, status, created_at, updated_at,
                         is_result_snapshot, player_character_id)
                     VALUES ($1, $2, 'dungeon_world', 'Гость', 'null', '{}', 'approved', now(), now(), false, $3)""",
                  app, uuid.UUID(t.p1.id), hero)
        lobby = (await t.gm.post("/lobby", {"name": "Вечер", "max_players": 4}))["id"]
        gm = await t.gm.lobby(lobby, "master")
        await gm.send("set_lobby_open", is_open=True)
        await gm.send("select_scenario", scenario_id=t.prep.id)
        await eventually(lambda: gm.state.get("scenario"), what="сценарий выбран")
        seats = []
        for person in (t.p1, t.p2):
            seat = await person.lobby(lobby, "user")
            seats.append(seat)
            await seat.send("user_become_player", player={"name": person.name})
            await eventually(lambda: any(p["user"]["id"] == person.id for p in gm.state["players"]), what="стал игроком")
            seat.role = "player"
        await seats[0].send("select_application_character", application_id=str(app))
        await seats[1].send("select_character", character_id=t.prep.heroes["Искра"])
        chosen = lambda p: next(x for x in gm.state["players"] if x["user"]["id"] == p.id).get("character_id")
        await eventually(lambda: chosen(t.p1) and chosen(t.p2), what="персонажи выбраны")
        assert (await put(t.gm, t.prep.id, rule_id_str="gumshoe")).status_code == 200
        await eventually(lambda: gm.state["scenario"]["rule_id_str"] == "gumshoe", what="лобби видит новые правила")
        assert not chosen(t.p1), "персонаж заявки Dungeon World в GUMSHOE не играет"
        assert chosen(t.p2) == t.prep.heroes["Искра"], "персонаж сценария остался выбран"
        assert all(c["data"].get("rule_id_str") == "gumshoe" for c in gm.state["characters"]), gm.state["characters"]
        for seat in (*seats, gm):
            await seat.close()
    finally:
        await t.close()


async def test_hero_of_other_rules_does_not_sit_down(server):
    """За столом игрок меняет персонажа по своей заявке: по правилам стола — да, по чужим правилам — отказ."""
    t = Table(server)
    try:
        await t.gather()
        await t.start()
        made = {}
        for rule in ("gumshoe", "dungeon_world"):
            hero, app = uuid.uuid4(), uuid.uuid4()
            await sql("INSERT INTO player_character (id, name, tags, data) VALUES ($1, $2, '[]', $3::json)",
                      hero, f"Гость {rule}", json.dumps({"rule_id_str": rule}))
            await sql("""INSERT INTO character_application (id, user_id, rule_id_str, name, tags, data, status, created_at,
                             updated_at, is_result_snapshot, player_character_id)
                         VALUES ($1, $2, $3, 'Гость', 'null', '{}', 'approved', now(), now(), false, $4)""",
                      app, uuid.UUID(t.p2.id), rule, hero)
            made[rule] = {"character_id": str(hero), "application_id": str(app)}
        before = t.b.init["self_player"]["character_id"]
        await t.b.refuse("player_replace_character", **made["gumshoe"])
        assert t.b.init["self_player"]["character_id"] == before
        await t.b.act("player_replace_character", **made["dungeon_world"])
        await eventually(lambda: t.b.init["self_player"]["character_id"] == made["dungeon_world"]["character_id"], what="новый персонаж")
    finally:
        await t.close()


async def test_place_edits_leave_the_obstacle_in_the_scene(server):
    """У сцены своя копия препятствия: сохранение и чистка заготовки посреди игры ни урона, ни его самого не отнимают."""
    t = Table(server)
    try:
        await t.gather(extras=True)
        await t.start()
        scene, forest = await t.open_scene("Лес"), t.place("Лес")
        card = await t.gm.get(f"/scenarios/{t.launched_id}/locations/{forest}")
        await t.m.act("apply_exposition", scene_id=scene, from_location_id=forest, exposition_id=card["scene_exposures"][0]["id"])
        wood = lambda: [o for part in ("public", "private") for o in t.m.scene(scene)[part]["obstacles"] if o["name"] == "Бурелом"]
        (pile,) = await eventually(wood, what="бурелом в сцене")
        await t.m.act("update_obstacle", scene_id=scene, obstacle={**pile, "data": {**pile["data"], "hp": 2}, "force": True})
        await eventually(lambda: wood()[0]["data"].get("hp") == 2, what="урон в сцене")

        sent = as_client_sends(card["scene_exposures"])
        for left in (sent[0]["obstacles"], []):
            sent[0]["obstacles"] = left
            saved = await save_place(t.gm, t.launched_id, forest, scene_exposures=sent)
            assert saved.status_code == 200, saved.text
            await t.settle()
            assert [o["data"].get("hp") for o in wood()] == [2], wood()
    finally:
        await t.close()
