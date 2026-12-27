"""Записи, архив захода и черновик стола на Go отвечают как Python.

Эти тесты ходят в transcript-test. Он спрашивает о ходе игры только ядро части 0 и стирает игру,
которой оно не знает, поэтому живут они в части 0, отдельно от test_go_prep.py.
"""

from __future__ import annotations

import json
import uuid
from typing import Any

import asyncpg
import httpx
import pytest
import stand
from test_go_prep import Twin, name, same, shape

pytestmark = [
    pytest.mark.asyncio,
    pytest.mark.skipif(not stand.CORE_BIN.exists(), reason="ядро на Go не собрано"),
]


async def test_reports_and_table_runs_answer_like_python(server):
    from datetime import datetime, timedelta, timezone

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    twins = {"мастер": Twin(gm), "игрок": Twin(player), "чужой": Twin(other), "админ": Twin(boss)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    async with httpx.AsyncClient(base_url=server.http) as http:
        bridge_token = (await http.post("/auth/token", data={"grant_type": "client_credentials"},
                                        auth=("table-bridge", "dev-table-bridge"))).json()["access_token"]
    bridge = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, headers={"Authorization": f"Bearer {bridge_token}"}, timeout=30)

    def iso(moment: datetime) -> str:
        return moment.isoformat().replace("+00:00", "Z")

    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        scenario = (await gm.post("/scenarios", {"name": "С записями", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        sid = uuid.UUID(scenario)
        live, done, silent = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        for row, finished, at in ((live, None, "2026-01-01T10:00:00+00"), (done, "2026-01-02T12:00:00+00", "2026-01-02T10:00:00.5+00"),
                                  (silent, None, None)):
            await conn.execute("""INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status, created_at, finished_at)
                                  VALUES ($1, 'Подход', $2, $3, true, 'active', $4::text::timestamptz, $5::text::timestamptz)""",
                               row, uuid.UUID(gm.id), sid, at, finished)
        await conn.execute("INSERT INTO player (id, user_id, game_session_id) VALUES ($1, $2, $3)", uuid.uuid4(), uuid.UUID(player.id), done)
        hero = uuid.uuid4()
        await conn.execute("INSERT INTO player_character (id, name) VALUES ($1, 'Бран')", hero)
        start = datetime.now(timezone.utc) - timedelta(hours=1)
        for at, game_time in ((start - timedelta(minutes=5), "утро"), (start + timedelta(seconds=30), "полдень")):
            await conn.execute("INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, $3, $4)",
                               uuid.uuid4(), done, at, game_time)
        runs = []
        for session in (done, done, live):
            run, people = str(uuid.uuid4()), [str(uuid.uuid4()) for _ in range(4)]
            runs.append(run)
            body = {"label": f"session:{session}", "room_url": "https://peregovorka.mos.ru/room/x", "status": "live",
                    "created_at": iso(start), "segments_waiting": 1, "music": [],
                    "participants": [{"id": people[0], "jitsi_id": "j0", "display_name": "Мастер", "bind": "master"},
                                     {"id": people[1], "jitsi_id": "j1", "display_name": "", "bind": f"character:{hero}"},
                                     {"id": people[2], "jitsi_id": "j2", "display_name": "Гость", "bind": "observer:1"},
                                     {"id": people[3], "jitsi_id": "j3", "display_name": "Никто", "bind": ""}]}
            assert (await bridge.put(f"/runs/{run}", json=body)).status_code == 200
            for i, person in enumerate(people[:2]):
                put = await bridge.put(f"/runs/{run}/segments/{uuid.uuid4()}", content=b"OggS" * (i + 1), params={
                    "participant_id": person, "started_at": iso(start + timedelta(seconds=10 * i)),
                    "ended_at": iso(start + timedelta(seconds=10 * i + 42.5))})
                assert put.status_code == 200, put.text
            assert (await bridge.put(f"/runs/{run}", json={**body, "status": "ready", "segments_waiting": 0})).status_code == 200
        for run, text, at in ((runs[0], "Первый", "2026-01-03T10:00:00+00"), (runs[0], "Второй", "2026-01-03T11:00:00.25+00"),
                              (runs[1], "Без картинок", "2026-01-03T10:00:00+00")):
            await conn.execute("""INSERT INTO table_recap (id, game_session_id, run_id, text, images, created_at)
                                  VALUES ($1, $2, $3, $4, $5::json, $6::text::timestamptz)""", uuid.uuid4(), done, uuid.UUID(run), text,
                               '["/media/a.png"]' if text == "Второй" else "{}", at)

        paths = {"записи": f"/sessions/{done}/table/runs", "записи идущей": f"/sessions/{live}/table/runs",
                 "без записей": f"/sessions/{silent}/table/runs", "записи нет игры": f"/sessions/{uuid.uuid4()}/table/runs",
                 "записи не id": "/sessions/abc/table/runs", "архив": f"/scenarios/{scenario}/table-archive",
                 "архив нет сценария": f"/scenarios/{uuid.uuid4()}/table-archive", "архив не id": "/scenarios/abc/table-archive",
                 "итоги": f"/sessions/{done}/report", "итоги нет игры": f"/sessions/{uuid.uuid4()}/report",
                 "итоги не id": "/sessions/abc/report", "pdf": f"/sessions/{done}/report.pdf",
                 "pdf чужой игры": f"/sessions/{live}/report.pdf"}
        for who, twin in twins.items():
            for what, path in paths.items():
                go, py = await twin.both("GET", path)
                same(go, py, f"{who}: {what}")
            for what, path in {"идёт": f"/sessions/{live}/report", "кривой now": f"/sessions/{done}/report?now=может",
                               "нет игры": f"/sessions/{uuid.uuid4()}/report", "не id": "/sessions/abc/report?now=x"}.items():
                go, py = await twin.both("POST", path)
                same(go, py, f"{who}: пересборка: {what}")
        (run,) = [row for row in await gm.get(f"/sessions/{done}/table/runs") if row["id"] == runs[0]]
        assert run["recap"]["text"] == "Второй" and run["recap"]["images"] == ["/media/a.png"], run["recap"]
        labels = {p["display_name"] or p["jitsi_id"]: p["bind_label"] for p in run["participants"]}
        assert labels == {"Мастер": "Мастер", "j1": "Бран", "Гость": "Наблюдатель 1", "Никто": ""}, labels
        stats = {p["display_name"]: (p["bytes"], p["seconds"]) for p in run["stats"]["participants"]}
        assert stats == {"Мастер": (4, 42.5), "j1": (8, 42.5), "Гость": (0, 0), "Никто": (0, 0)}, stats
        go, py = await twins["мастер"].both("POST", f"/sessions/{done}/report", params={"now": "yes"})
        assert go.status_code == py.status_code == 200 and go.json().keys() == py.json().keys(), (go.text, py.text)
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.get(paths["итоги"])).status_code == 401
    finally:
        await bridge.aclose()
        await conn.close()
        for t in twins.values():
            await t.close()
        for p in (gm, player, other, boss):
            await p.close()


async def test_approach_pack_answers_like_python(server):
    import io
    import zipfile
    from datetime import datetime, timedelta, timezone

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    twins = {"мастер": Twin(gm), "чужой": Twin(other)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    async with httpx.AsyncClient(base_url=server.http) as http:
        bridge_token = (await http.post("/auth/token", data={"grant_type": "client_credentials"},
                                        auth=("table-bridge", "dev-table-bridge"))).json()["access_token"]
    bridge = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, headers={"Authorization": f"Bearer {bridge_token}"}, timeout=30)

    def iso(moment: datetime) -> str:
        return moment.isoformat().replace("+00:00", "Z")

    def unzip(done: httpx.Response) -> Any:
        if done.status_code != 200:
            return shape(done)
        with zipfile.ZipFile(io.BytesIO(done.content)) as archive:
            return (done.headers["content-type"], done.headers["content-disposition"],
                    {n: archive.read(n) for n in archive.namelist()})

    try:
        scenario = (await gm.post("/scenarios", {"name": "Мир", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        empty = (await gm.post("/scenarios", {"name": "Пустой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        sid = uuid.UUID(scenario)
        hero, rogue = uuid.uuid4(), uuid.uuid4()
        await conn.execute("""INSERT INTO player_character (id, name, short_desc, story) VALUES ($1, 'Бран', ' воин ', NULL),
                              ($2, 'Аня', NULL, 'история')""", hero, rogue)
        await conn.execute("INSERT INTO character_scenario (character_id, scenario_id, origin) VALUES ($1, $3, 'native'), ($2, $3, 'native')",
                           hero, rogue, sid)
        await conn.execute("INSERT INTO npc (id, name, scenario_id, description_for_players, description_for_master) VALUES ($1, 'Гоблин', $2, 'злой', '')",
                           uuid.uuid4(), sid)
        await conn.execute("INSERT INTO note (id, name, scenario_id, text) VALUES ($1, 'Совет', $2, ' не спать ')", uuid.uuid4(), sid)
        for text, game_time, minute in (("Начало", None, 1), ("Бой", "полночь", 2), ("Конец ", "", 3)):
            await conn.execute("""INSERT INTO chronicle_line (id, scenario_id, kind, text, game_time, real_at)
                                  VALUES ($1, $2, 'note', $3, $4, '2026-01-01T10:00:00+00'::timestamptz + make_interval(mins => $5))""",
                               uuid.uuid4(), sid, text, game_time, minute)
        played, quiet, alien = uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        for row, title, owner in ((played, "Вечер: «битва»/1", sid), (quiet, None, sid), (alien, "Чужой", uuid.UUID(empty))):
            await conn.execute("""INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status)
                                  VALUES ($1, $2, $3, $4, false, 'active')""", row, title, uuid.UUID(gm.id), owner)
        track = server.media / "audio" / "pack" / "тема.mp3"
        track.parent.mkdir(parents=True, exist_ok=True)
        track.write_bytes(b"ID3 music")
        start = datetime.now(timezone.utc) - timedelta(hours=1)
        await conn.execute("INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, $3, 'утро')",
                           uuid.uuid4(), played, start - timedelta(minutes=1))
        for _ in range(2):
            run, people = str(uuid.uuid4()), [str(uuid.uuid4()) for _ in range(3)]
            music = [{"id": str(uuid.uuid4()), "path": "audio/pack/тема.mp3", "started_at": iso(start), "ended_at": iso(start + timedelta(seconds=30)),
                      "position_start": 0.25, "position_end": 30.75},
                     {"id": str(uuid.uuid4()), "path": "/etc/hostname", "started_at": iso(start), "ended_at": iso(start),
                      "position_start": 0, "position_end": 1},
                     {"id": str(uuid.uuid4()), "path": "audio/pack/нет.mp3", "started_at": iso(start), "ended_at": iso(start),
                      "position_start": 2.05, "position_end": 3.15}]
            body = {"label": f"session:{played}", "room_url": "https://peregovorka.mos.ru/room/x", "status": "live",
                    "created_at": iso(start), "segments_waiting": 1, "music": music,
                    "participants": [{"id": people[0], "jitsi_id": "j0", "display_name": "Шурик", "bind": "master"},
                                     {"id": people[1], "jitsi_id": "j1", "display_name": " ", "bind": f"character:{hero}"},
                                     {"id": people[2], "jitsi_id": "j2", "display_name": "", "bind": ""}]}
            assert (await bridge.put(f"/runs/{run}", json=body)).status_code == 200
            for i, person in enumerate(people):
                put = await bridge.put(f"/runs/{run}/segments/{uuid.uuid4()}", content=b"OggS" + bytes([i]) * 3, params={
                    "participant_id": person, "started_at": iso(start + timedelta(seconds=i)),
                    "ended_at": iso(start + timedelta(seconds=i + 2.5))})
                assert put.status_code == 200, put.text
            done = await bridge.put(f"/runs/{run}", json={**body, "status": "ready", "segments_waiting": 0})
            assert done.status_code == 200, done.text

        paths = {"подход": f"/scenarios/{scenario}/approaches/{played}/pack",
                 "без записей": f"/scenarios/{scenario}/approaches/{quiet}/pack",
                 "чужой подход": f"/scenarios/{scenario}/approaches/{alien}/pack",
                 "нет подхода": f"/scenarios/{scenario}/approaches/{uuid.uuid4()}/pack",
                 "пустой мир": f"/scenarios/{empty}/approaches/{alien}/pack",
                 "нет сценария": f"/scenarios/{uuid.uuid4()}/approaches/{played}/pack",
                 "не id": "/scenarios/abc/approaches/def/pack"}
        for who, twin in twins.items():
            for what, path in paths.items():
                go, py = await twin.both("GET", path)
                a, b = unzip(go), unzip(py)
                if a != b and isinstance(a, tuple) and isinstance(b, tuple) and len(a) == len(b) == 3:
                    wrong = {n: (a[2].get(n), b[2].get(n)) for n in set(a[2]) | set(b[2]) if a[2].get(n) != b[2].get(n)}
                    raise AssertionError(f"{who}: {what}: {a[:2]} {b[:2]} {wrong}")
                assert a == b, f"{who}: {what}: {a!r:.500} != {b!r:.500}"
        kind, disposition, files = unzip(await gm.http.get(paths["подход"]))
        assert "runs/02/speech/03-j2.ogg" in files and files["music/audio_pack_тема.mp3"] == b"ID3 music", sorted(files)
        assert "Совет\nне спать" in files["world.md"].decode()
    finally:
        await bridge.aclose()
        await conn.close()
        for t in twins.values():
            await t.close()
        for p in (gm, other):
            await p.close()


async def test_table_recap_answers_like_python(server):
    """Черновик стола по последнему заходу: реплики с именами и игровым временем, хроника и ходы, без ключа Яндекса."""
    from datetime import datetime, timedelta, timezone
    from test_auth import service_token

    gm = await stand.Person(server, name("мастер")).sign_up(master=True)
    player = await stand.Person(server, name("игрок")).sign_up()
    other = await stand.Person(server, name("чужой")).sign_up(master=True)
    boss = await stand.Person(server, name("админ")).sign_up(master=True)
    twins = {"мастер": Twin(gm), "игрок": Twin(player), "чужой": Twin(other), "админ": Twin(boss)}
    conn = await asyncpg.connect(stand.pg_dsn(stand.TEST_DB))
    bridge = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, timeout=30,
                               headers=await service_token(server, "table-bridge", "dev-table-bridge"))
    helper = httpx.AsyncClient(base_url=stand.TRANSCRIPT_URL, timeout=30,
                               headers=await service_token(server, "ai-helper", "dev-ai-worker"))

    def iso(moment: datetime) -> str:
        return moment.isoformat().replace("+00:00", "Z")

    try:
        await conn.execute('UPDATE "user" SET is_admin = true WHERE id = $1', uuid.UUID(boss.id))
        scenario = (await gm.post("/scenarios", {"name": "С пересказом", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        bare = (await gm.post("/scenarios", {"name": "Пустой", "rule_id_str": "dungeon_world", "data": {}}))["id"]
        sid = uuid.UUID(scenario)
        game, silent, empty, nameless = uuid.uuid4(), uuid.uuid4(), uuid.uuid4(), uuid.uuid4()
        for row, sc in ((game, sid), (silent, sid), (empty, uuid.UUID(bare)), (nameless, None)):
            await conn.execute("""INSERT INTO game_session (id, name, master_id, scenario_id, is_active, status, created_at)
                                  VALUES ($1, 'Подход', $2, $3, true, 'active', now())""", row, uuid.UUID(gm.id), sc)
        await conn.execute("INSERT INTO player (id, user_id, game_session_id) VALUES ($1, $2, $3)", uuid.uuid4(), uuid.UUID(player.id), game)
        start = datetime.now(timezone.utc) - timedelta(hours=1)
        for at, game_time in ((start - timedelta(minutes=5), "утро"), (start + timedelta(seconds=30), "полдень")):
            await conn.execute("INSERT INTO game_time_mark (id, session_id, real_at, game_time) VALUES ($1, $2, $3, $4)",
                               uuid.uuid4(), game, at, game_time)
        # Хроники и ходов больше сорока: в черновик идут последние сорок.
        for i in range(45):
            for kind, text in (("note", f"запись {i}"), ("move:hack", f"удар {i}"), ("roll", f"бросок {i}"),
                               ("plugin:dw", f"ход {i}")):
                if kind != "note" and i % 2:
                    continue
                await conn.execute("""INSERT INTO chronicle_line (id, scenario_id, kind, text, real_at, game_time)
                                      VALUES ($1, $2, $3, $4, $5, $6)""", uuid.uuid4(), sid, kind, text,
                                   start + timedelta(seconds=i), "вечер" if i % 3 == 0 else None)

        made: list[str] = []

        async def record(session: uuid.UUID, phrases: list[list[tuple[int, str]]]) -> None:
            run, people = str(uuid.uuid4()), [str(uuid.uuid4()) for _ in range(3)]
            made.append(run)  # заходы идут по времени начала: последний — позже прочих
            body = {"label": f"session:{session}", "room_url": "https://peregovorka.mos.ru/room/x", "status": "live",
                    "created_at": iso(start + timedelta(seconds=len(made))), "segments_waiting": len(phrases), "music": [],
                    "participants": [{"id": people[0], "jitsi_id": "j0", "display_name": "Мастер", "bind": "master"},
                                     {"id": people[1], "jitsi_id": "j1", "display_name": "", "bind": f"character:{uuid.uuid4()}"},
                                     {"id": people[2], "jitsi_id": "j2", "display_name": "Гость", "bind": "observer:1"}]}
            done = await bridge.put(f"/runs/{run}", json=body)
            assert done.status_code == 200, done.text
            for i, said in enumerate(phrases):
                segment = str(uuid.uuid4())
                done = await bridge.put(f"/runs/{run}/segments/{segment}", content=b"OggS", params={
                    "participant_id": people[i % 3], "started_at": iso(start + timedelta(seconds=20 * i)),
                    "ended_at": iso(start + timedelta(seconds=20 * i + 15))})
                assert done.status_code == 200, done.text
                while (job := (await helper.post("/helper/segments/claim")).json())["id"] != segment:
                    await helper.post(f"/helper/segments/{job['id']}/result", json={"phrases": []})
                done = await helper.post(f"/helper/segments/{segment}/result", json={
                    "phrases": [{"start_ms": ms, "end_ms": ms + 500, "text": text} for ms, text in said]})
                assert done.status_code == 200, done.text

        await record(game, [[(0, "Первый заход")]])
        await record(game, [[(0, "Входим в таверну"), (40_000, "   ")], [(500, "Я Бран & <b>смел</b>")],
                            [(0, "Тихо!")], [(70_000, "Уже полдень")]])
        await record(empty, [])
        await record(nameless, [[(0, "Без сценария")]])

        paths = {"игра": game, "без записи": silent, "пустая запись": empty, "без сценария": nameless,
                 "нет игры": uuid.uuid4(), "не id": "abc"}
        for who, twin in twins.items():
            for what, session in paths.items():
                go, py = await twin.both("POST", f"/sessions/{session}/table/recap")
                same(go, py, f"{who}: {what}", fresh=True)
        go, py = await twins["мастер"].both("POST", f"/sessions/{game}/table/recap")
        assert go.status_code == 200, go.text
        text = go.json()["text"]
        assert "- Мастер [утро]: Входим в таверну\n- участник [утро]: Я Бран & <b>смел</b>\n" in text, text
        assert "- Гость [полдень]: Тихо!\n- Мастер [полдень]: Уже полдень\n" in text, text
        assert "Первый заход" not in text and "запись 44" in text and "запись 4\n" not in text and "вечер запись 42" in text, text
        images = go.json()["images"]
        assert images and images[0]["error"] == "YANDEX_API_KEY не задан, картинка не запрошена", images
        rows = await conn.fetch("SELECT text, images::text FROM table_recap WHERE id = ANY($1)",
                                [uuid.UUID(go.json()["id"]), uuid.UUID(py.json()["id"])])
        assert len(rows) == 2 and rows[0]["text"] == rows[1]["text"] and json.loads(rows[0]["images"]) == json.loads(rows[1]["images"])
        (run,) = [r for r in await gm.get(f"/sessions/{game}/table/runs") if r["recap"]]
        assert run["recap"]["text"] == text
        async with httpx.AsyncClient(base_url=server.http) as anon:
            assert (await anon.post(f"/sessions/{game}/table/recap")).status_code == 401
    finally:
        await bridge.aclose()
        await helper.aclose()
        await conn.close()
        for tw in twins.values():
            await tw.close()
        for p in (gm, player, other, boss):
            await p.close()
