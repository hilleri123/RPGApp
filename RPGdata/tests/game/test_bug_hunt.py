"""Ошибки, найденные 27.12.2026: по тесту на каждую, что видна снаружи."""

from __future__ import annotations

import asyncio
import io
import json
import uuid
import zipfile

import asyncpg
import pytest
import redis.asyncio as aredis
import stand
import world
from stand import Person, eventually

pytestmark = pytest.mark.asyncio

PNG = (b"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89"
       b"\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")


def tag() -> str:
    return uuid.uuid4().hex[:6]


def local(url: str) -> str:
    return url.split("/api", 1)[-1] if "/api" in url else url


async def sql(query: str, *args):
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    try:
        return await conn.fetch(query, *args)
    finally:
        await conn.close()


async def test_reading_never_ends_a_game_without_its_world(table):
    t, sid = table, uuid.UUID(table.session_id)
    rdb = aredis.from_url(f"redis://redis:6379/{stand.REDIS_DB}")
    try:
        await rdb.delete(f"launched:{t.launched_id}")
    finally:
        await rdb.aclose()
    assert await t.gm.get("/session") == []
    mine = {s["id"]: s for s in await t.gm.get("/launched-scenarios")}
    assert mine[t.launched_id]["active_approach_session_id"] is None
    row = (await sql("SELECT is_active, status::text FROM game_session WHERE id = $1", sid))[0]
    assert tuple(row) == (True, "active"), "список игр не должен её закрывать"

    # А закрытие самой копии брошенную игру закрывает.
    done = await t.gm.http.post(f"/launched-scenarios/{t.launched_id}/close")
    assert done.status_code == 200, done.text
    row = (await sql("SELECT is_active, status::text, finished_at IS NOT NULL FROM game_session WHERE id = $1", sid))[0]
    assert tuple(row) == (False, "finished_forced", True)


async def test_deleted_game_is_closed_at_once(table):
    done = await table.gm.http.delete(f"/session/{table.session_id}")
    assert done.status_code == 200, done.text
    row = (await sql("SELECT is_active, finished_at IS NOT NULL FROM game_session WHERE id = $1", uuid.UUID(table.session_id)))[0]
    assert tuple(row) == (False, True)


async def test_new_picture_keeps_the_one_copies_use(server):
    gm = await Person(server, f"Мастер {tag()}").sign_up(master=True)
    try:
        sc = await gm.post("/scenarios", {"name": "Тракт", "rule_id_str": "dungeon_world"})
        npc = await world.add_npc(gm, sc["id"], "Староста")

        async def icon() -> str:
            card = {"name": "Староста", "force": True, "data": {"hp": 6, "max_hp": 6}}
            form = {"data": (None, json.dumps(card)), "icon_file": ("i.png", PNG, "image/png")}
            done = await gm.http.put(f"/scenarios/{sc['id']}/npcs/{npc}", files=form)
            assert done.status_code == 200, done.text
            return done.json()["npc"]["icon_url"]

        first = await icon()
        copy = (await gm.post("/launched-scenarios/launch", {"prep_scenario_id": sc["id"]}))["launched_scenario"]
        mine = [n for n in await gm.get(f"/scenarios/{copy['id']}/npcs") if n["name"] == "Староста"]
        assert mine[0]["icon_url"] == first
        await asyncio.sleep(0.01)
        assert await icon() != first
        assert (await gm.http.get(local(first))).status_code == 200, "картинка запущенной копии пропала"
    finally:
        await gm.close()


async def test_music_belongs_to_masters_and_tracks_to_their_owner(server):
    gm = await Person(server, f"Мастер {tag()}").sign_up(master=True)
    other = await Person(server, f"Чужой {tag()}").sign_up(master=True)
    player = await Person(server, f"Игрок {tag()}").sign_up()
    song = {"file": ("x.mp3", b"ID3" + b"0" * 64, "audio/mpeg")}
    try:
        made = await gm.http.post("/audio", params={"name": "Лютня"}, files=song)
        track = made.json()["id"]
        assert (await player.http.post("/audio", params={"name": "x"}, files=song)).status_code == 403
        for who in (other, player):
            assert (await who.http.patch(f"/audio/{track}", json={"name": "Моё"})).status_code == 403
            assert (await who.http.delete(f"/audio/{track}")).status_code == 403
        assert (await player.http.post("/audio/presets", json={"audio_track_id": track, "name": "x"})).status_code == 403
        assert (await other.get(f"/audio/{track}"))["name"] == "Лютня", "слушать и брать себе может любой мастер"
        assert (await other.http.post("/audio/presets", json={"audio_track_id": track, "name": "Припев"})).status_code == 201

        sc = uuid.UUID((await gm.post("/scenarios", {"name": "Музыка", "rule_id_str": "dungeon_world"}))["id"])
        place, scene = uuid.uuid4(), uuid.uuid4()
        await sql("INSERT INTO location (id, scenario_id, name, tags, is_shown, is_start) VALUES ($1, $2, 'Зал', '[]', false, false)", place, sc)
        await sql("INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, location_id) VALUES ($1, $2, 'Сцена', 0, '[]', $3)", scene, sc, place)
        path, link = f"/audio/exposure/{scene}", {"audio_track_id": track}
        assert (await other.http.post(path, json=link)).status_code == 403
        assert (await gm.http.post(path, json=link)).status_code == 201
        assert (await other.http.get(path)).status_code == 403
        assert (await other.http.patch(f"{path}/{track}", json={**link, "volume": 1})).status_code == 403
        assert (await other.http.delete(f"{path}/{track}")).status_code == 403
        assert len(await gm.get(path)) == 1
        assert (await gm.http.get(f"/audio/exposure/{uuid.uuid4()}")).status_code == 404

        url = local(made.json()["url"])
        assert (await gm.http.get(url)).status_code == 200
        assert (await gm.http.delete(f"/audio/{track}")).status_code == 204
        assert (await gm.http.get(url)).status_code == 404
    finally:
        for p in (gm, other, player):
            await p.close()


async def test_player_reads_only_rules_lines_of_the_chronicle(table):
    t = table
    base = f"/scenarios/{t.launched_id}/chronicle"
    bran = t.hero("Бран")
    await t.gm.post(base, {"kind": "core:note", "text": "Граф — оборотень", "subject_id": bran})
    await t.gm.post(base, {"kind": "plugin:dw:xp", "subject_kind": "character", "subject_id": bran, "payload": {"amount": 1}})
    for params in ({"subject_id": bran}, {"kinds": "core:note"}, {"all": "true"}, {}):
        lines = await t.p1.get(base, params=params)
        assert not [x for x in lines if x["kind"].startswith("core:")], (params, lines)
    assert [x["kind"] for x in await t.p1.get(base, params={"subject_id": bran})] == ["plugin:dw:xp"]
    assert "core:note" in {x["kind"] for x in await t.gm.get(base, params={"subject_id": bran})}


async def test_page_cannot_pose_as_a_picture(server):
    gm = await Person(server, f"Мастер {tag()}").sign_up(master=True)
    player = await Person(server, f"Игрок {tag()}").sign_up()
    try:
        bad = await gm.http.post("/images/general", files={"file": ("a.html", b"<script>1</script>", "image/png")})
        assert bad.status_code == 400, bad.text
        svg = b'<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>'
        url = (await gm.http.post("/images/general", files={"file": ("a.svg", svg, "image/svg+xml")})).json()
        got = await gm.http.get(local(url))
        assert got.status_code == 200 and got.headers["x-content-type-options"] == "nosniff"
        assert "sandbox" in got.headers["content-security-policy"], dict(got.headers)
        assert (await player.http.get("/images/general")).status_code == 403, "галерея — мастерам"
    finally:
        await gm.close()
        await player.close()


async def test_contacts_are_seen_only_by_their_owner(server):
    t = await world.Table(server).gather()
    try:
        for i, p in enumerate((t.gm, t.p1, t.p2)):
            await sql('UPDATE "user" SET telegram_id = $2 WHERE id = $1', uuid.UUID(p.id), 7_000_000_000 + i + uuid.uuid4().int % 10**9)

        def contacts(node, found: dict) -> dict:
            if isinstance(node, dict):
                if "full_name" in node and (node.get("email") or node.get("telegram_id")):
                    found[node["id"]] = node.get("email")
                for v in node.values():
                    contacts(v, found)
            elif isinstance(node, list):
                for v in node:
                    contacts(v, found)
            return found

        lobby = (await t.gm.post("/lobby", {"name": "Вечер", "max_players": 4}))["id"]
        gm = await t.gm.lobby(lobby, "master")
        await gm.send("set_lobby_open", is_open=True)
        await eventually(lambda: gm.state.get("is_open"), what="лобби открыто")
        first, second = await t.p1.lobby(lobby, "user"), await t.p2.lobby(lobby, "user")
        await eventually(lambda: len(first.state.get("users") or []) == 2, what="оба в лобби")
        await second.send("request_sync")
        await asyncio.sleep(0.2)
        for p, seat in ((t.gm, gm), (t.p1, first), (t.p2, second)):
            assert seat.state["master"]["full_name"] and set(contacts(seat.state, {})) == {p.id}, p.name
            await seat.close()
        await t.start()
        for p in (t.gm, t.p1):
            games = await p.get("/session")
            assert games and set(contacts(games, {})) == {p.id}, p.name
    finally:
        await t.close()


async def test_scenario_without_rules(server):
    gm = await Person(server, f"Мастер {tag()}").sign_up(master=True)
    try:
        # Без правил сценарий уже не создать, но старые такие в базе есть.
        bare = await gm.http.post("/scenarios", json={"name": "Пока без правил"})
        assert bare.status_code == 400 and "систему правил" in bare.json()["detail"], bare.text
        sc = await gm.post("/scenarios", {"name": "Пока без правил", "rule_id_str": "dungeon_world"})
        await sql("WITH l AS (DELETE FROM scenario_entity_pack_link WHERE scenario_id = $1) "
                  "UPDATE scenario SET rule_id_str = NULL WHERE id = $1", uuid.UUID(sc["id"]))
        full = await gm.get(f"/scenarios/{sc['id']}")
        assert full["rule_id_str"] is None and full["template_set_id"] is None, full
        done = await gm.http.put(f"/scenarios/{sc['id']}", data={"name": "С правилами", "rule_id_str": "dungeon_world"})
        assert done.status_code == 200, done.text
        assert (await gm.get(f"/scenarios/{sc['id']}"))["template_set_id"], "набор шаблонов появился вместе с правилами"
    finally:
        await gm.close()


async def test_new_scene_starts_at_the_game_time(table):
    from datetime import datetime

    t = table
    starts = (await sql("SELECT scenario_starts_at FROM scenario WHERE id = $1", uuid.UUID(t.launched_id)))[0][0]
    if starts is None:
        pytest.skip("у сценария мира нет начала")
    forest = await t.open_scene("Лес")
    when = t.m.scene(forest)["datetime"]
    assert when, t.m.scene(forest)
    got = datetime.fromisoformat(when.replace("Z", "+00:00"))
    assert got.tzinfo is not None, f"без пояса браузер примет UTC за местное время: {when}"
    assert got == starts.replace(microsecond=0), (when, starts)


async def test_change_during_joining_is_not_lost(table):
    """Пакет, ушедший между оболочкой и записью сокета в список, раньше терялся (9 раз из 60)."""
    t = table
    lost = 0
    for i in range(25):
        want = i % 2 == 0
        joining = asyncio.create_task(t.p1.sit(t.session_id, "player"))
        await asyncio.sleep(0.002 * (i % 10))
        await t.m.act("set_settings", settings={**t.m.init["settings"], "show_action_to_everyone": want})
        seat = await joining
        try:
            await eventually(lambda: seat.init["settings"]["show_action_to_everyone"] is want, timeout=1.5, what="настройка")
        except AssertionError:
            lost += 1
        await seat.close()
    assert lost == 0, f"потеряно {lost} из 25"


async def test_zero_byte_and_single_row_for_one_failure(table):
    t = table
    await sql('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(t.gm.id))
    mark = tag()
    await t.m.send("dance_" + mark, text="до\x00после", nested={"a\x00b": ["\x00"]})

    async def recorded():
        rows = await t.gm.get("/admin/incidents", params={"session_id": t.session_id, "kind": "gap"})
        for r in rows:
            full = await t.gm.get(f"/admin/incidents/{r['id']}")
            if full["request"] and full["request"].get("msg_type") == "dance_" + mark:
                return full
        return None

    full = await eventually(recorded, what="происшествие с нулевым байтом")
    assert full["request"]["text"] == "допосле" and full["request"]["nested"] == {"ab": [""]}, full["request"]
    assert "\\u0000" not in json.dumps(full)


async def test_big_files_do_not_fill_core_memory(server):
    """У ядра на проде 256 МБ. Две песни по 57 МБ разом его убивали, архив сценария с ними — тоже."""
    def peak() -> int:
        status = open(f"/proc/{server.front.pid}/status").read()
        return int(status.split("VmHWM:")[1].split()[0]) // 1024

    gm = await Person(server, f"Мастер {tag()}").sign_up(master=True)
    tracks: list[str] = []
    try:
        before = peak()
        song = b"ID3" + b"\x5a" * (50 << 20)

        async def upload(i: int) -> str:
            done = await gm.http.post("/audio", params={"name": f"Большая {i}"}, files={"file": (f"{i}.mp3", song, "audio/mpeg")}, timeout=60)
            assert done.status_code == 201, done.text
            return done.json()["id"]

        tracks = list(await asyncio.gather(*(upload(i) for i in range(3))))
        sc = uuid.UUID((await gm.post("/scenarios", {"name": "Музыка", "rule_id_str": "dungeon_world"}))["id"])
        place, scene = uuid.uuid4(), uuid.uuid4()
        await sql("INSERT INTO location (id, scenario_id, name, tags, is_shown, is_start) VALUES ($1, $2, 'Зал', '[]', false, false)", place, sc)
        await sql("INSERT INTO scene_exposure (id, scenario_id, name, order_num, tags, location_id) VALUES ($1, $2, 'Сцена', 0, '[]', $3)", scene, sc, place)
        for track in tracks:
            await gm.post(f"/audio/exposure/{scene}", {"audio_track_id": track})
        path = f"/scenarios/{sc}/export/archive"
        archive = await gm.http.get(path, timeout=60)
        assert archive.status_code == 200, (path, archive.text[:200])
        names = zipfile.ZipFile(io.BytesIO(archive.content)).namelist()
        assert len([n for n in names if n.endswith(".mp3")]) == 3, names
        back = await gm.http.post("/scenarios/import/archive", files={"file": ("x.zip", archive.content, "application/zip")}, timeout=60)
        assert back.status_code == 200 and back.json()["imported"] is not None, back.text
        grown = peak() - before
        assert grown < 100, f"память ядра выросла на {grown} МБ"
    finally:
        for track in tracks:
            await gm.http.delete(f"/audio/{track}")
        await gm.close()
