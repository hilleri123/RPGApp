"""Музыка на Go: заготовки трека, очередь без отметки «сыграно», события в журнал стола."""

import uuid

import httpx
import pytest

import stand
import world
from stand import eventually
from test_auth import service_token

pytestmark = pytest.mark.asyncio


async def upload(gm: stand.Person, name: str) -> str:
    done = await gm.http.post("/audio", params={"name": name},
                              files={"file": ("x.mp3", b"ID3" + b"0" * 64, "audio/mpeg")})
    assert done.status_code == 201, done.text
    return done.json()["id"]


async def test_track_presets_and_exposure_links(server):
    table = await world.Table(server).gather(extras=True)
    gm, track = table.gm, table.prep.track
    other = await upload(gm, f"Дождь {uuid.uuid4().hex[:6]}")

    done = await gm.http.post("/audio/presets", json={"audio_track_id": track, "name": " Припев ", "start_sec": 2.5,
                                                      "end_sec": 7, "loop": False, "volume": 0.6})
    assert done.status_code == 201, done.text
    chorus = done.json()
    assert {k: v for k, v in chorus.items() if k != "id"} == {
        "audio_track_id": track, "name": "Припев", "start_sec": 2.5, "end_sec": 7.0, "loop": False, "volume": 0.6,
        "fade_in": 0.0, "fade_out": 0.0, "order_num": 0}
    intro = (await gm.http.post("/audio/presets", json={"audio_track_id": track, "name": "Вступление"})).json()
    assert intro["start_sec"] == 0 and intro["end_sec"] is None and intro["loop"] and intro["volume"] == 1
    assert intro["order_num"] == 1, "новая заготовка встаёт в конец"
    rain = (await gm.http.post("/audio/presets", json={"audio_track_id": other, "name": "Ливень"})).json()

    for what, body, status in [
        ("конец раньше начала", {"audio_track_id": track, "name": "x", "start_sec": 5, "end_sec": 4}, 400),
        ("громко", {"audio_track_id": track, "name": "x", "volume": 1.5}, 400),
        ("минус", {"audio_track_id": track, "name": "x", "start_sec": -1}, 400),
        ("пустое имя", {"audio_track_id": track, "name": "  "}, 400),
        ("без имени", {"audio_track_id": track}, 422),
        ("кривое число", {"audio_track_id": track, "name": "x", "start_sec": "abc"}, 422),
        ("нет трека", {"audio_track_id": str(uuid.uuid4()), "name": "x"}, 404),
    ]:
        done = await gm.http.post("/audio/presets", json=body)
        assert done.status_code == status, (what, done.status_code, done.text)

    done = await gm.http.patch(f"/audio/presets/{intro['id']}", json={"end_sec": 12.25, "loop": False})
    assert done.status_code == 200 and done.json()["end_sec"] == 12.25 and not done.json()["loop"], done.text
    done = await gm.http.patch(f"/audio/presets/{intro['id']}", json={"end_sec": None})
    assert done.json()["end_sec"] is None and done.json()["name"] == "Вступление", done.text
    assert (await gm.http.patch(f"/audio/presets/{intro['id']}", json={"start_sec": 30, "end_sec": 10})).status_code == 400
    assert (await gm.http.patch(f"/audio/presets/{uuid.uuid4()}", json={"name": "x"})).status_code == 404

    listed = await gm.get(f"/audio/{track}")
    assert [p["name"] for p in listed["presets"]] == ["Припев", "Вступление"]
    found = next(t for t in await gm.get("/audio", params={"limit": 500}) if t["id"] == track)
    assert [p["id"] for p in found["presets"]] == [chorus["id"], intro["id"]]

    # Экспозиция леса в заготовке ссылается на «Припев»; чужая заготовка — отказ.
    base = f"/scenarios/{table.prep.id}/locations"
    forest = await gm.get(f"{base}/{table.prep.places['лес']}")
    exposure = forest["scene_exposures"][0]["id"]
    refused = await gm.http.patch(f"/audio/exposure/{exposure}/{track}",
                                  json={"audio_track_id": track, "preset_id": rain["id"]})
    assert refused.status_code == 400, refused.text
    done = await gm.http.patch(f"/audio/exposure/{exposure}/{track}",
                               json={"audio_track_id": track, "volume": 1, "loop": False, "fade_in": 0, "fade_out": 0,
                                     "preset_id": chorus["id"]})
    assert done.status_code == 200, done.text
    assert done.json()["preset_id"] == chorus["id"] and done.json()["preset"]["name"] == "Припев"
    links = await gm.get(f"/audio/exposure/{exposure}")
    assert [(l["audio_track_id"], l["preset"]["start_sec"]) for l in links] == [(track, 2.5)]
    forest = await gm.get(f"{base}/{table.prep.places['лес']}")
    assert forest["scene_exposures"][0]["audio_tracks"][0]["preset_id"] == chorus["id"]

    # Удалённая заготовка: связь остаётся и играет трек целиком.
    temp = (await gm.http.post("/audio/presets", json={"audio_track_id": other, "name": "Временная"})).json()
    await gm.http.post(f"/audio/exposure/{exposure}", json={"audio_track_id": other, "preset_id": temp["id"]})
    assert (await gm.http.delete(f"/audio/presets/{temp['id']}")).status_code == 204
    assert (await gm.http.delete(f"/audio/presets/{temp['id']}")).status_code == 404
    links = {l["audio_track_id"]: l for l in await gm.get(f"/audio/exposure/{exposure}")}
    assert links[other]["preset_id"] is None and links[other]["preset"] is None
    assert (await gm.http.delete(f"/audio/exposure/{exposure}/{other}")).status_code == 204

    # Запущенная копия ссылается на ту же заготовку, экспозиция кладёт в очередь её кусок.
    await table.start()
    m = table.m
    forest_scene = await table.open_scene("Лес")
    launched = m.one("location", table.place("Лес"))["scene_exposures"][0]
    assert launched["audio_links"][0]["preset_id"] == chorus["id"]
    assert launched["audio_links"][0]["start_sec"] == 2.5 and launched["audio_links"][0]["volume"] == 0.6
    await m.act("apply_exposition", scene_id=forest_scene, from_location_id=table.place("Лес"),
                exposition_id=launched["id"])
    entry = (await eventually(lambda: m.all("audio_queue"), what="трек экспозиции в очереди"))[0]
    assert "played" not in entry
    assert (entry["preset_name"], entry["start_sec"], entry["end_sec"], entry["loop"], entry["volume"]) == \
        ("Припев", 2.5, 7.0, False, 0.6)
    await table.stand_up()


async def test_player_commands_and_music_log(server):
    table = await world.Table(server).gather(extras=True)
    gm, track = table.gm, table.prep.track
    chorus = (await gm.http.post("/audio/presets", json={"audio_track_id": track, "name": "Припев", "start_sec": 10,
                                                         "end_sec": 20, "loop": True, "volume": 0.5})).json()
    await table.start()
    m, a = table.m, table.a
    player = lambda seat: seat.init["audio_player"]  # noqa: E731

    async def ok(seat, kind, **body) -> bool:
        ack = await seat.ack(await seat.send(kind, **body))
        return bool(ack.get("ok"))

    def music_log(seat) -> list[tuple]:
        # Тела журнала приходят в том порядке, в каком клиент их дочитал; по порядку — по времени.
        lines = sorted((x for x in seat.all("log") if x.get("log_type") == "audio"), key=lambda x: x["dt"])
        return [(x["event"], x["track_name"], x.get("preset_name"), x["position_sec"]) for x in lines]

    assert not await ok(m, "audio_command", command="play"), "пустая очередь — играть нечего"
    assert not await ok(m, "audio_command_enqueue_track", audio_track_id=str(uuid.uuid4())), "нет трека"
    assert not await ok(m, "audio_command_enqueue_track", audio_track_id=track, preset_id=str(uuid.uuid4()))
    assert not await ok(a, "audio_command_enqueue_track", audio_track_id=track), "игроку нельзя"

    assert await ok(m, "audio_command_enqueue_track", audio_track_id=track, play=False)
    assert await ok(m, "audio_command_enqueue_track", audio_track_id=track, preset_id=chorus["id"])
    queue = await eventually(lambda: (lambda q: q if len(q) == 2 else None)(m.all("audio_queue")), what="два трека")
    whole, cut = queue
    assert (whole["preset_id"], whole["start_sec"], whole["volume"], whole["loop"]) == (None, 0.0, 1.0, True)
    assert (cut["preset_id"], cut["start_sec"], cut["end_sec"], cut["volume"]) == (chorus["id"], 10.0, 20.0, 0.5)
    assert "played" not in whole and whole["reason"]["exposure_name"] == "Библиотека"
    await eventually(lambda: player(m)["current_entry_id"] == cut["id"] and player(m)["playing"]
                     and player(m)["position_sec"] == 10, what="заготовка играет с начала куска")

    # Состояние для переговорки: кусок и громкость плеера на громкость заготовки.
    assert await ok(m, "audio_command_set_volume", volume=0.8)
    bridge = await service_token(server, "table-bridge", "dev-table-bridge")
    async with httpx.AsyncClient(base_url=server.http, headers=bridge) as http:
        label = f"session:{table.session_id}"
        state = None
        for _ in range(50):
            state = (await http.post("/internal/tables/state", json={"rooms": {label: {}}})).json()[label]
            if state["audio"] and abs(state["audio"]["volume"] - 0.4) < 1e-9:
                break
        audio = state["audio"]
        assert (audio["start_sec"], audio["end_sec"], audio["loop"], audio["playing"]) == (10.0, 20.0, True, True)
        assert abs(audio["volume"] - 0.4) < 1e-9, audio

    assert await ok(m, "audio_command_sync_position", position_sec=10.3)
    assert await ok(m, "audio_command_sync_position", position_sec=17)
    assert await ok(m, "audio_command", command="pause")
    await eventually(lambda: not player(m)["playing"], what="пауза")
    assert await ok(m, "audio_command", command="play")
    assert await ok(m, "audio_command", command="stop")
    await eventually(lambda: not player(m)["playing"] and player(m)["position_sec"] == 10
                     and player(m)["current_entry_id"] == cut["id"], what="стоп: к началу куска, трек выбран")
    assert await ok(m, "audio_command_play_entry", entry_id=whole["id"])
    assert not await ok(m, "audio_command_play_entry", entry_id="не-uuid")
    assert not await ok(m, "audio_command_play_entry", entry_id=str(uuid.uuid4()))
    assert await ok(m, "audio_command", command="clear_queue")
    await eventually(lambda: not m.all("audio_queue") and player(m)["current_entry_id"] is None, what="очередь пуста")

    log = await eventually(lambda: (lambda x: x if len(x) == 7 else None)(music_log(m)), what="музыка в журнале")
    kinds = [x[0] for x in log]
    assert kinds == ["play", "seek", "pause", "play", "stop", "play", "stop"], log
    assert log[0] == ("play", "Лесной шум", "Припев", 10.0)
    assert log[1][3] == 17.0 and 10 <= log[2][3] <= 20, "перемотка и пауза — внутри куска"
    assert log[5] == ("play", "Лесной шум", None, 0.0)
    await table.settle()
    assert not music_log(a), "игрок строк про музыку не видит"
    seen = await table.p1.get(f"/session/{table.session_id}/visible")
    assert all(o["body"].get("log_type") != "audio" for o in seen if o["object_type"] == "log")
    mine = await gm.get(f"/session/{table.session_id}/visible")
    assert sum(o["body"].get("log_type") == "audio" for o in mine if o["object_type"] == "log") == 7
    await table.stand_up()
