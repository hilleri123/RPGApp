"""Каждое действие сокета: прошло, видно за столом, пережило переподключение.

Случаи идут по порядку на одном столе. Новое действие в коде без строчки здесь
роняет `test_every_action_is_covered`.
"""

from __future__ import annotations

import typing

import pytest
import pytest_asyncio
import world
from stand import eventually

pytestmark = pytest.mark.asyncio(loop_scope="module")

CASES: list[tuple[set[tuple[str, str]], typing.Any]] = []


def case(master: str = "", player: str = ""):
    def keep(fn):
        CASES.append(({("master", m) for m in master.split()} | {("player", p) for p in player.split()}, fn))
        return fn
    return keep


@pytest_asyncio.fixture(scope="module", loop_scope="module")
async def party(server):
    table = world.Table(server)
    try:
        await table.gather(extras=True)
        await table.start()
        table.village = await table.open_scene("Деревня")
        table.forest = await table.open_scene("Лес")
        for hero in ("Бран", "Искра"):
            await table.m.act("move_character_to_scene", scene_id=table.village, character_id=table.hero(hero))
        await table.settle()
        yield table
    finally:
        await table.close()


def player_of(table, person) -> dict:
    return next(p for p in table.m.init["players"] if p["user"]["id"] == person.id)


# ── сцены ───────────────────────────────────────────────────────────────────

@case(master="move_to_scene make_element_public move_out_scene clear_scene_side")
async def npc_and_item_on_scene(t):
    scene, wolf, torch = t.village, t.npc("Волк"), t.item("Факел")
    await t.m.act("move_to_scene", scene_id=scene, npc_id=wolf)
    await t.m.act("move_to_scene", scene_id=scene, item_id=torch)
    await eventually(lambda: wolf in t.m.scene(scene)["private"]["npc_ids"], what="волк в скрытом ряду")
    assert t.a.one("npc", wolf) is None
    await t.m.act("make_element_public", scene_id=scene, npc_id=wolf, public=True)
    await t.m.act("make_element_public", scene_id=scene, item_id=torch, public=True)
    await eventually(lambda: t.a.one("npc", wolf) and t.a.one("game_item", torch), what="игрок увидел волка и факел")
    await t.m.act("move_out_scene", scene_id=scene, npc_id=wolf)
    await eventually(lambda: wolf not in t.a.scene(scene)["public"]["npc_ids"], what="волк ушёл")
    await t.m.act("clear_scene_side", scene_id=scene, side="public")
    await eventually(lambda: not t.a.scene(scene)["public"]["item_ids"], what="открытый ряд пуст")


@case(master="make_npc_dead")
async def npc_dies(t):
    elder = t.npc("Староста")
    await t.m.act("make_element_public", scene_id=t.village, npc_id=elder, public=True)
    await t.m.act("make_npc_dead", npc_id=elder, is_dead=True)
    await eventually(lambda: "dead" in t.m.one("npc", elder)["tags"], what="староста мёртв у мастера")
    await t.settle()
    await t.m.act("make_npc_dead", npc_id=elder, is_dead=False)
    await eventually(lambda: "dead" not in t.m.one("npc", elder)["tags"], what="староста жив")


@case(master="add_scene del_scene move_character_to_scene")
async def scene_opens_and_closes(t):
    cave = await t.open_scene("Пещера")
    await t.m.act("move_character_to_scene", scene_id=cave, character_id=t.hero("Искра"))
    await eventually(lambda: t.b.one("scene", cave), what="игрок в пещере")
    await t.m.act("move_character_to_scene", scene_id=t.village, character_id=t.hero("Искра"))
    await t.m.act("del_scene", scene_id=cave)
    await eventually(lambda: t.m.one("scene", cave) is None, what="сцена удалена")


@case(master="update_scene_data set_scene_time set_session_time")
async def scene_data_and_time(t):
    await t.m.act("update_scene_data", scene_id=t.village, data={"weather": "дождь"})
    await t.m.act("set_scene_time", scene_id=t.village, time="1200-05-01T21:30:00")
    await t.m.act("set_session_time", time="1200-05-02T08:00:00")
    await eventually(lambda: t.a.scene(t.village)["data"].get("weather") == "дождь", what="погода у игрока")
    await eventually(lambda: t.a.scene(t.village)["datetime"] == "1200-05-01T21:30:00", what="время сцены")
    await eventually(lambda: (t.m.init["timeline"]["current_time"] or "").startswith("1200-05-02"), what="время игры")


@case(master="scene_expand set_show_parent_scene_map set_merge_subscenes scene_collapse set_scene_location")
async def subscenes(t):
    await t.m.act("scene_expand", scene_id=t.forest)
    cave = await eventually(lambda: next(
        (s["id"] for s in t.m.all("scene") if s["parent_scene_id"] == t.forest), None), what="подсцена")
    await t.m.act("set_show_parent_scene_map", scene_id=cave, value=True)
    await eventually(lambda: t.m.scene(cave)["show_parent_scene_map"], what="карта родителя")
    await t.m.act("set_merge_subscenes", scene_id=t.forest, value=True)
    await eventually(lambda: t.m.scene(t.forest)["merge_subscenes"], what="подсцены объединены")
    await t.settle()
    await t.m.act("scene_collapse", scene_id=t.forest)
    await eventually(lambda: t.m.one("scene", cave) is None, what="подсцена схлопнута")
    await t.m.act("set_scene_location", scene_id=t.forest, location_id=t.place("Пещера"))
    await eventually(lambda: t.m.scene(t.forest)["location_id"] == t.place("Пещера"), what="локация сцены")
    await t.m.act("set_scene_location", scene_id=t.forest, location_id=t.place("Лес"))


# ── карта ───────────────────────────────────────────────────────────────────

@case(master="create_scene_canvases update_scene_canvas set_shown_canvas set_player_canvas delete_scene_canvas")
async def canvases(t):
    village, bran = t.village, t.hero("Бран")
    for _ in range(2):
        await t.m.act("create_scene_canvases", scene_id=village, location_id=t.place("Деревня"))
    first, second = await eventually(lambda: (lambda c: c if len(c) == 2 else None)(
        [x["id"] for x in t.a.scene(village)["canvases"]]), what="два холста у игрока")
    await t.m.act("update_scene_canvas", scene_id=village, canvas_id=first, name="Бой", grid_on=True,
                  tokens=[{"entity_type": "character", "entity_id": bran, "col": 3, "row": 4}])
    await eventually(lambda: t.a.scene(village)["canvases"][0]["tokens"][0]["col"] == 3, what="фишка у игрока")
    await t.m.act("set_shown_canvas", scene_id=village, canvas_id=second)
    await t.m.act("set_player_canvas", scene_id=village, player_id=t.p1.id, canvas_id=first)
    await eventually(lambda: t.a.scene(village)["shown_canvas_id"] == second, what="показан второй холст")
    await eventually(lambda: t.a.scene(village)["player_canvas"] == {t.p1.id: first}, what="свой холст игрока")
    drawing = {"elements": [{"id": "r1", "type": "rectangle", "x": 1, "y": 1, "width": 9, "height": 9}]}
    await t.m.act("save_map_overlay", overlay={
        "location_id": t.place("Деревня"), "canvas_id": second, "name": "Засека", "scene": drawing})
    await eventually(lambda: any(x["name"] == "Засека" for x in t.m.init["map_overlays"]), what="рисунок холста")
    await t.m.act("delete_scene_canvas", scene_id=village, canvas_id=second)
    await eventually(lambda: t.a.scene(village)["shown_canvas_id"] == first, what="вернулся первый холст")
    await eventually(lambda: not any(x["name"] == "Засека" for x in t.m.init["map_overlays"]),
                     what="рисунок ушёл вместе с холстом")
    await t.m.refuse("create_scene_canvases", scene_id=village, location_id=t.place("Пещера"))
    assert len(t.m.scene(village)["canvases"]) == 1, "у пещеры нет карты — пустой холст не создаётся"


@case(master="save_map_overlay merge_map_overlay delete_map_overlay set_location_map_grid set_location_check")
async def map_drawing(t):
    forest = t.place("Лес")
    drawing = {"elements": [{
        "id": "r1", "type": "rectangle", "x": 1, "y": 1, "width": 9, "height": 9, "strokeColor": "#00ff00",
    }]}
    await t.m.act("save_map_overlay", overlay={"location_id": forest, "name": "Лагерь", "scene": drawing})
    await t.m.act("save_map_overlay", overlay={"location_id": forest, "name": "Брод", "scene": drawing})
    ids = await eventually(lambda: (lambda o: o if len(o) == 2 else None)(
        {x["name"]: x["id"] for x in t.m.init["map_overlays"]}), what="два рисунка")
    await t.m.act("merge_map_overlay", overlay_id=ids["Лагерь"])
    await t.m.act("delete_map_overlay", overlay_id=ids["Брод"])
    await eventually(lambda: not {"Брод", "Лагерь"} & {x["name"] for x in t.m.init["map_overlays"]},
                     what="удалённый и влитый рисунки ушли из списка")
    grid = {"cols": 10, "rows": 8, "origin_x": 0, "origin_y": 0, "cell_w": 50, "cell_h": 50}
    await t.m.act("set_location_map_grid", location_id=forest, map_grid=grid)
    await eventually(lambda: t.m.one("location", forest)["map_grid"] == grid, what="сетка карты")
    path = next(p for p in t.m.one("location", forest)["map_objects"] if p["name"] == "Тропа")
    await t.m.act("set_location_check", location_id=forest, polygon_id=path["id"], is_visible=True)
    await eventually(lambda: next(
        p for p in t.m.one("location", forest)["map_objects"] if p["name"] == "Тропа")["is_shown"], what="тропа открыта")
    assert t.m.one("location", forest)["map_grid"] == grid, "открытая тропа не должна стирать сетку"


@case(master="toggle_location_hidden")
async def hidden_location(t):
    cave = t.place("Пещера")
    await t.m.act("toggle_location_hidden", location_id=cave, hidden=True)
    await eventually(lambda: "hidden" in t.m.one("location", cave)["tags"], what="локация скрыта")
    await t.m.act("toggle_location_hidden", location_id=cave, hidden=False)
    await eventually(lambda: "hidden" not in t.m.one("location", cave)["tags"], what="локация открыта")


# ── экспозиции, препятствия, фабрика ────────────────────────────────────────

@case(master="apply_exposition")
async def exposition(t):
    forest = t.m.one("location", t.place("Лес"))
    await t.m.act("apply_exposition", scene_id=t.forest, from_location_id=forest["id"],
                  exposition_id=forest["scene_exposures"][0]["id"])
    await t.settle()
    side = t.m.scene(t.forest)["private"]
    names = sorted(t.m.one("npc", i)["name"] for i in side["npc_ids"])
    assert names == ["Староста", "Тролль", "Тролль"]
    assert [t.m.one("game_item", i)["name"] for i in side["item_ids"]] == ["Сундук", "Верёвка"]
    assert [o["name"] for o in side["obstacles"]] == ["Бурелом"]
    assert [x["track_name"] for x in t.m.all("audio_queue")] == ["Лесной шум"]


@case(master="create_obstacle update_obstacle")
async def obstacles(t):
    await t.m.act("create_obstacle", scene_id=t.village, obstacle={"name": "Ров", "data": {}, "force": True})
    mine = lambda: [o for o in t.m.scene(t.village)["private"]["obstacles"] if o["name"] in ("Ров", "Глубокий ров")]  # noqa: E731
    ditch = (await eventually(mine, what="ров в сцене"))[0]
    await t.m.act("update_obstacle", scene_id=t.village, obstacle={**ditch, "name": "Глубокий ров", "force": True})
    await eventually(lambda: [o["name"] for o in mine()] == ["Глубокий ров"], what="ров переименован")
    await t.m.act("make_element_public", scene_id=t.village, obstacle_id=ditch["id"], public=True)
    await eventually(lambda: "Глубокий ров" in {
        o["name"] for o in t.a.scene(t.village)["public"]["obstacles"]}, what="ров у игрока")


@case(master="create_factory_object")
async def factory(t):
    pack = next(f for f in t.m.init["factories"] if f["npcs"])
    for kind, key, what in (("npc", "npcs", "npc"), ("item", "items", "game_item"),
                            ("character", "characters", "player_character")):
        source = pack[key][0]
        count = lambda: sum(b["name"] == source["name"] for b in t.m.all(what))  # noqa: B023, E731
        before = count()
        await t.m.act("create_factory_object", kind=kind, object_id=source["id"], scene_id=t.forest)
        await eventually(lambda: count() == before + 1, what=f"{source['name']} из шаблона")  # noqa: B023


# ── предметы, контейнеры, деньги ────────────────────────────────────────────

@case(master="move_item", player="take_item drop_item")
async def items_change_hands(t):
    torch, bran = t.item("Факел"), t.hero("Бран")
    bag = lambda seat: {i["name"] for i in seat.one("player_character", bran)["owned_items"]}  # noqa: E731
    await t.m.act("move_item", item_id=torch, to_character_id=bran)
    await eventually(lambda: "Факел" in bag(t.a), what="факел у Брана")
    await t.a.act("drop_item", item_id=torch)
    await eventually(lambda: torch in t.b.scene(t.village)["public"]["item_ids"], what="факел на земле")
    await t.a.act("take_item", item_id=torch)
    await eventually(lambda: "Факел" in bag(t.m), what="факел снова у Брана")


@case(master="create_container update_container move_to_container delete_container", player="move_to_container")
async def containers(t):
    bran = t.hero("Бран")
    find = lambda seat, name: next((c for c in seat.all("inventory") if c["name"] == name), None)  # noqa: E731
    await t.m.act("create_container", name="Телега", open_to_players=False)
    cart = (await eventually(lambda: find(t.m, "Телега"), what="телега у мастера"))["id"]
    assert find(t.a, "Телега") is None
    await t.m.act("update_container", container_id=cart, name="Обоз", open_to_players=True)
    await eventually(lambda: find(t.b, "Обоз"), what="обоз у игроков")
    torch = next(i["item_id"] for b in t.a.all("inventory") for i in b["items"] if i["name"] == "Факел")
    await t.a.act("move_to_container", item_id=torch, to_container_id=cart)
    await eventually(lambda: [i["name"] for i in find(t.b, "Обоз")["items"]] == ["Факел"], what="факел в обозе")
    gear = next(b["id"] for b in t.m.all("inventory") if b["owner_id"] == bran)
    await t.m.act("move_to_container", item_id=torch, to_container_id=gear)
    await eventually(lambda: not find(t.b, "Обоз")["items"], what="обоз пуст")
    await t.m.act("delete_container", container_id=cart)
    await eventually(lambda: find(t.b, "Обоз") is None, what="обоза нет")


@case(master="wallet_adjust wallet_transfer wallet_convert", player="wallet_transfer wallet_convert")
async def money(t):
    bran, iskra = t.hero("Бран"), t.hero("Искра")
    purse = lambda seat, who: next(  # noqa: E731
        (w["balances"] for w in seat.all("wallet") if w["character_id"] == who), {})
    await t.m.act("wallet_adjust", character_id=bran, currency="coin", amount=100, reason="клад")
    await t.m.act("wallet_transfer", from_character_id=bran, to_character_id=iskra, currency="coin", amount=40)
    await t.b.act("wallet_transfer", to_character_id=bran, currency="coin", amount=10)
    await t.m.act("wallet_convert", character_id=bran, from_currency="coin", to_currency="bar", amount=20)
    await t.a.act("wallet_convert", from_currency="bar", to_currency="coin", amount=1)
    await eventually(lambda: purse(t.a, bran) == {"coin": 60, "bar": 1}, what="кошелёк Брана")
    await eventually(lambda: purse(t.b, iskra) == {"coin": 30}, what="кошелёк Искры")
    assert not purse(t.a, iskra), "чужой кошелёк игроку не виден"


# ── заметки и сообщения ─────────────────────────────────────────────────────

@case(master="note_create edit_note change_note_status note_shown edit_dispatch revoke_dispatch "
             "add_message_reply edit_message_reply delete_message_reply")
async def master_notes(t):
    note = lambda: next((n for n in t.m.all("note") if n["name"] in ("План", "Новый план")), None)  # noqa: E731
    await t.m.act("note_create", note={"name": "План", "text": "идти в лес", "tags": ["task"]})
    note_id = (await eventually(note, what="заметка"))["id"]
    await t.m.act("edit_note", note_id=note_id, note={"name": "Новый план", "text": "идти в пещеру", "tags": ["task"]})
    await eventually(lambda: note()["name"] == "Новый план", what="заметка переименована")
    await t.m.act("change_note_status", note_id=note_id, status="completed")
    await eventually(lambda: "completed" in note()["tags"] and "task" in note()["tags"], what="статус заметки")
    await t.m.act("note_shown", note_id=note_id, characters_ids=[t.hero("Бран")])
    sent = lambda seat: [d for d in seat.init["dispatches"] if d["note"]["id"] == note_id]  # noqa: E731
    dispatch = (await eventually(lambda: sent(t.a), what="игрок получил заметку"))[0]
    assert not sent(t.b), "заметка ушла только Брану"
    await t.m.act("edit_dispatch", dispatch_id=dispatch["id"], note={"name": "Новый план", "text": "ждать", "tags": ["task"]})
    await eventually(lambda: sent(t.a)[0]["note"]["text"] == "ждать", what="правка отправленного")
    await t.m.act("add_message_reply", note_id=note_id, text="вопросы?")
    reply = (await eventually(lambda: t.a.init["message_replies"], what="ответ мастера"))[0]
    await t.m.act("edit_message_reply", reply_id=reply["id"], text="есть вопросы?")
    await eventually(lambda: t.a.init["message_replies"][0]["text"] == "есть вопросы?", what="правка ответа")
    await t.m.act("delete_message_reply", reply_id=reply["id"])
    await eventually(lambda: not t.a.init["message_replies"], what="ответ удалён")
    await t.m.act("revoke_dispatch", dispatch_id=dispatch["id"])
    await eventually(lambda: not sent(t.a), what="заметка отозвана")


@case(master="mark_dispatch_opened read_notifications",
      player="note_create edit_note change_note_status note_shown dispatch_note edit_dispatch mark_dispatch_opened "
             "add_message_reply edit_message_reply delete_message_reply read_notifications")
async def player_notes(t):
    await t.a.act("note_create", note={"name": "Дневник", "text": "день первый", "tags": ["task"]})
    mine = lambda: next((n for n in t.a.all("note") if n["name"] == "Дневник"), None)  # noqa: E731
    note_id = (await eventually(mine, what="заметка игрока"))["id"]
    await t.a.act("edit_note", note_id=note_id, note={"name": "Дневник", "text": "день второй", "tags": ["task"]})
    await eventually(lambda: mine()["text"] == "день второй", what="правка заметки")
    await t.a.act("change_note_status", note_id=note_id, status="pending")
    await eventually(lambda: "pending" in mine()["tags"], what="статус заметки")
    await t.a.act("note_shown", note_id=note_id, characters_ids=[t.hero("Искра")], include_master=True)
    sent = lambda seat: next((d for d in seat.init["dispatches"] if d["note"]["id"] == note_id), None)  # noqa: E731
    await eventually(lambda: sent(t.b) and sent(t.m), what="заметка у Искры и мастера")
    await t.b.act("mark_dispatch_opened", dispatch_id=sent(t.b)["id"])
    await t.m.act("mark_dispatch_opened", dispatch_id=sent(t.b)["id"])
    await eventually(lambda: set(sent(t.a)["read_by"]) == {t.p2.id, t.gm.id}, what="прочитано обоими")
    await t.a.act("edit_dispatch", dispatch_id=sent(t.a)["id"],
                  note={"name": "Дневник", "text": "день третий", "tags": ["task"]})
    await eventually(lambda: sent(t.b)["note"]["text"] == "день третий", what="правка сообщения")
    await t.b.act("add_message_reply", note_id=note_id, text="ого")
    reply = (await eventually(lambda: t.m.init["message_replies"], what="ответ игрока"))[-1]
    await t.b.act("edit_message_reply", reply_id=reply["id"], text="ого!")
    await eventually(lambda: t.m.init["message_replies"][-1]["text"] == "ого!", what="правка ответа")
    await t.b.act("delete_message_reply", reply_id=reply["id"])
    await t.a.act("dispatch_note", note={"name": "Вопрос", "text": "где мы?", "tags": ["question"]})
    await eventually(lambda: "Вопрос" in {d["note"]["name"] for d in t.m.init["dispatches"]}, what="вопрос мастеру")
    for seat in (t.m, t.b):
        ids = [n["id"] for n in seat.init["notifications"] if seat.person.id in n["recipients"]]
        assert ids, f"{seat.person.name}: нет уведомления"
        await seat.act("read_notifications", notifications_ids=ids)
        await eventually(lambda s=seat: all(
            s.person.id in n["readed_by"] for n in s.init["notifications"] if s.person.id in n["recipients"]), what="уведомления прочитаны")


# ── ходы ────────────────────────────────────────────────────────────────────

async def _dice(t, seat, actor: str):
    open_ = lambda s: [a for a in s.all("action") if a["status"] == "active"]  # noqa: E731
    assert not open_(seat)
    await seat.act("run_scene_action", scene_id=t.village, action_key="common.free_dice_roll")
    action = (await eventually(lambda: open_(seat), what=f"ход: {actor}"))[0]["id"]
    await seat.act("patch_action_step", action_id=action, input={"declaration": f"{actor} прыгает", "expression": "2d6"})
    await seat.act("submit_action_step", action_id=action, input={})
    await seat.act("submit_action_step", action_id=action, input={"roll_seed": "seed-1"})
    result = lambda s: ((s.one("action", action) or {}).get("workflow") or {}).get("context", {}).get("roll")  # noqa: E731
    for other in t.seats:
        await eventually(lambda o=other: result(o), what=f"бросок виден: {other.person.name}")
    rolls = lambda: [x for x in t.m.all("log") if x.get("log_type") == "roll" and x.get("action_id") == action]  # noqa: E731
    await eventually(rolls, what="бросок в журнале")
    await t.settle()
    assert len(rolls()) == 1, "один бросок — одна строка журнала"
    await seat.act("submit_action_step", action_id=action, input={})
    await eventually(lambda: not open_(t.m), what="ход закрыт")
    await seat.act("run_scene_action", scene_id=t.village, action_key="common.free_dice_roll")
    again = (await eventually(lambda: open_(seat), what="второй ход"))[0]["id"]
    await seat.act("cancel_action_step", action_id=again)
    await eventually(lambda: not open_(seat) and not open_(t.m), what="ход отменён")


@case(master="run_scene_action patch_action_step submit_action_step cancel_action_step")
async def master_roll(t):
    await _dice(t, t.m, "Мастер")


@case(player="run_scene_action patch_action_step submit_action_step cancel_action_step")
async def player_roll(t):
    await _dice(t, t.a, "Бран")


@case(player="scene_cue")
async def raised_hand(t):
    await t.a.act("scene_cue", kind="hand")
    await eventually(lambda: any(
        m["msg_type"] == "scene_cue" and m["kind"] == "hand" for m in t.m.messages), what="рука видна мастеру")


# ── показ, звук, настройки, наблюдатели ─────────────────────────────────────

@case(master="present_entity grant_entity_data_access revoke_entity_data_access dismiss_presented_entity")
async def presentation(t):
    goblin = t.npc("Гоблин")
    await t.m.act("make_element_public", scene_id=t.village, npc_id=goblin, public=True)
    target = {"scene_id": t.village, "entity_type": "npc", "entity_id": goblin}
    await t.m.act("present_entity", **target)
    await eventually(lambda: (t.a.init["presented_entity"] or {}).get("entity", {}).get("id") == goblin, what="показ")
    hp = lambda: (t.a.one("npc", goblin) or {}).get("data", {}).get("hp")  # noqa: E731
    await t.settle()
    assert hp() is None, "характеристики гоблина ещё закрыты"
    await t.m.act("grant_entity_data_access", **target)
    await eventually(lambda: hp() == 6, what="характеристики открыты")
    await t.m.act("revoke_entity_data_access", **target)
    await eventually(lambda: hp() is None, what="характеристики закрыты")
    await t.m.act("dismiss_presented_entity")
    await eventually(lambda: t.a.init["presented_entity"] is None, what="показ убран")


@case(master="audio_command audio_command_play_entry audio_command_set_volume audio_command_sync_position "
             "audio_command_enqueue_track")
async def audio(t):
    track = t.m.init["audio"][0]["id"]
    count = len(t.m.all("audio_queue"))
    await t.m.act("audio_command_enqueue_track", audio_track_id=track, play=False)
    entry = (await eventually(lambda: (lambda q: q if len(q) == count + 1 else None)(t.m.all("audio_queue")),
                              what="трек в очереди"))[-1]["id"]
    await t.m.act("audio_command_play_entry", entry_id=entry)
    await t.m.act("audio_command_set_volume", volume=0.3)
    await t.m.act("audio_command_sync_position", position_sec=12)
    state = lambda: t.a.init["audio_player"]  # noqa: E731
    await eventually(lambda: state()["playing"] and state()["current_entry_id"] == entry, what="трек играет")
    await eventually(lambda: state()["volume"] == 0.3 and state()["position_sec"] == 12, what="громкость и позиция")
    await t.m.act("audio_command", command="pause")
    await eventually(lambda: not state()["playing"], what="пауза")
    await t.m.act("audio_command", command="clear_queue")
    await eventually(lambda: not t.m.all("audio_queue") and not t.a.all("audio_queue"), what="очередь пуста")


@case(master="set_settings set_default_settings")
async def settings(t):
    await t.m.act("set_settings", settings={**t.m.init["settings"], "show_action_to_everyone": True})
    await eventually(lambda: t.a.init["settings"]["show_action_to_everyone"], what="настройка у игрока")
    await t.m.act("set_default_settings")
    await eventually(lambda: not t.a.init["settings"]["show_action_to_everyone"], what="настройки сброшены")


@case(master="create_observer update_observer delete_observer")
async def observers(t):
    await t.m.act("create_observer")
    code = (await eventually(lambda: t.m.init["observers"], what="код наблюдателя"))[0]["code"]
    await t.m.act("update_observer", observer={"code": code, "scene_id": t.village})
    await eventually(lambda: t.m.init["observers"][0]["scene_id"] == t.village, what="сцена наблюдателя")
    await t.m.act("delete_observer", code=code)
    await eventually(lambda: not t.m.init["observers"], what="наблюдатель удалён")


# ── игроки: в конце, они меняют состав стола ────────────────────────────────

@case(master="master_set_player_color master_deselect_character master_assign_character")
async def master_manages_player(t):
    player, bran = player_of(t, t.p1)["id"], t.hero("Бран")
    await t.m.act("master_set_player_color", player_id=player, color="#123456")
    await eventually(lambda: player_of(t, t.p1)["color"] == "#123456", what="цвет у мастера")
    await eventually(lambda: t.a.init["self_player"]["color"] == "#123456", what="цвет у игрока")
    await t.m.act("master_deselect_character", player_id=player)
    await eventually(lambda: not t.a.init["self_player"]["character_id"], what="персонаж снят")
    await eventually(lambda: t.a.one("scene", t.village) is None, what="без персонажа сцены не видно")
    await t.m.act("master_assign_character", player_id=player, character_id=bran)
    await t.m.act("move_character_to_scene", scene_id=t.village, character_id=bran)
    await eventually(lambda: t.a.init["self_player"]["character_id"] == bran, what="персонаж вернулся")
    await eventually(lambda: t.a.one("scene", t.village), what="сцена снова видна")


@case(player="player_replace_character")
async def replace_character(t):
    hired = next(c["id"] for c in t.m.all("player_character") if c["name"] == "Наёмник")
    await t.b.act("player_replace_character", character_id=hired)
    await eventually(lambda: t.b.init["self_player"]["character_id"] == hired, what="новый персонаж")
    await eventually(lambda: player_of(t, t.p2)["character_id"] == hired, what="замена у мастера")


@case(master="kick_player")
async def kick(t):
    await t.m.act("kick_player", player_id=player_of(t, t.p2)["id"])
    await eventually(lambda: t.b.closed_by_server, what="сокет убранного закрыт")
    assert t.b.refused, "убранный игрок должен узнать причину"
    t.seats.remove(t.b)
    await eventually(lambda: len(t.a.init["players"]) == 1, what="состав у игрока")


@pytest.mark.parametrize("fn", [fn for _, fn in CASES], ids=lambda fn: fn.__name__)
async def test_action(party, server, fn):
    before = server.tracebacks()
    await fn(party)
    await party.settle()
    await party.shell_matches_reconnect()
    assert server.tracebacks() == before, "сервер бросил исключение:\n" + server.log_tail()


# Схемы без обработчика: сервер их всегда отклоняет, интерфейс не присылает.
# Объекты создаются и правятся через HTTP, это проверяет test_whole_game.
NOT_HANDLED = {("master", name) for name in (
    "move_character_to_location merge_scene set_main_scene update_stat add_stat create_location update_location "
    "create_item create_npc update_item update_npc delete_item delete_npc update_character note_delete "
    "counter_create counter_delete counter_value_change").split()} | {("player", name) for name in (
        "update_stat add_stat move_item use_item player_list_replace_characters").split()}


def known_actions() -> set[tuple[str, str]]:
    from app.scheme.session.base_actions import SessionActionBase, get_all_subclasses

    out = set()
    for cls in get_all_subclasses(SessionActionBase):
        hints = typing.get_type_hints(cls)
        role, kind = hints.get("user_role"), hints.get("msg_type")
        if typing.get_origin(role) is typing.Literal and typing.get_origin(kind) is typing.Literal:
            out.add((role.__args__[0], kind.__args__[0]))
    return out


async def test_every_action_is_covered():
    covered = set().union(*(names for names, _ in CASES))
    known = known_actions()
    assert known - covered - NOT_HANDLED == set(), "новое действие сокета: добавьте случай в test_actions.py"
    assert (covered | NOT_HANDLED) - known == set(), "действие убрали из кода: уберите его и отсюда"
