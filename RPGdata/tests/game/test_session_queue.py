"""Правки по HTTP идут в одной очереди с действиями за столом, а карточка не затирает игру."""

from __future__ import annotations

import asyncio
import json
import uuid

import pytest
from stand import Person, eventually

pytestmark = pytest.mark.asyncio


async def _card(person, path: str) -> dict:
    return await person.get(path)


async def _save(person, path: str, card: dict, **changes):
    """Как редактор: вся карточка целиком плюс правки."""
    body = {k: card.get(k) for k in ("name", "description_for_master", "description_for_players", "icon_url",
                                     "img_url", "tags", "data", "short_desc", "story", "card_version") if k in card}
    body["owned_items"] = [{"item_id": i["id"]} for i in card.get("owned_items") or []]
    body |= {"force": True, **changes}
    return await person.http.put(path, data={"data": json.dumps(body)})


async def test_stale_card_is_refused_and_fresh_one_is_saved(table):
    path = f"/scenarios/{table.launched_id}/npcs/{table.npc('Волк')}"
    old = await _card(table.gm, path)
    assert old["card_version"] == (await _card(table.gm, path))["card_version"], "версия не должна плавать"

    done = await _save(table.gm, path, old, data={**old["data"], "hp": 1})
    assert done.status_code == 200, done.text
    late = await _save(table.gm, path, old, name="Старый волк")
    assert late.status_code == 409 and late.json()["code"] == "stale_card", late.text
    now = await _card(table.gm, path)
    assert now["name"] == "Волк" and now["data"]["hp"] == 1, "отказ ничего не записал"

    done = await _save(table.gm, path, now, name="Старый волк")
    assert done.status_code == 200, done.text
    now = await _card(table.gm, path)
    assert now["name"] == "Старый волк" and now["data"]["hp"] == 1

    # Карточка осталась открытой: своя же запись не считается чужой.
    again = await _save(table.gm, path, {**now, "card_version": done.json()["card_version"]}, name="Седой волк")
    assert again.status_code == 200, again.text


async def test_card_sees_items_moved_at_the_table(table):
    """Меч отдали посреди правки: старая карточка не должна вернуть его обратно."""
    path = f"/scenarios/{table.launched_id}/characters/{table.hero('Бран')}"
    old = await _card(table.gm, path)
    assert [i["name"] for i in old["owned_items"]] == ["Меч"]
    taken = await _save(table.gm, path, old, owned_items=[])
    assert taken.status_code == 200, taken.text
    assert (await _save(table.gm, path, old, short_desc="Боец")).status_code == 409
    assert (await _card(table.gm, path))["owned_items"] == []


async def test_old_client_without_version_still_saves(table):
    path = f"/scenarios/{table.launched_id}/npcs/{table.npc('Волк')}"
    card = await _card(table.gm, path)
    done = await _save(table.gm, path, card, name="Волчара", card_version=None)
    assert done.status_code == 200, done.text


async def test_notes_and_counters_have_versions(table):
    base = f"/scenarios/{table.launched_id}"
    note = (await table.gm.get(f"{base}/notes"))[0]
    counter = await table.gm.post(f"{base}/counters", {"name": "Тревога", "value": 1})
    for kind, object_id in (("notes", note["id"]), ("counters", counter["id"])):
        old = await table.gm.get(f"{base}/{kind}/{object_id}")
        send = {k: v for k, v in old.items() if k not in ("id", "scenario_id", "source_entity_id", "character_shown")}
        first = await table.gm.http.put(f"{base}/{kind}/{object_id}", json={**send, "name": "Раз"})
        assert first.status_code == 200, first.text
        mine = {**send, "name": "Раз и ещё", "card_version": first.json()["card_version"]}
        assert (await table.gm.http.put(f"{base}/{kind}/{object_id}", json=mine)).status_code == 200
        second = await table.gm.http.put(f"{base}/{kind}/{object_id}", json={**send, "name": "Два"})
        assert second.status_code == 409, second.text


async def test_money_over_http_and_socket_together(table):
    """Мастер правит кошелёк из редактора, пока игроки переводят деньги."""
    bran, iskra = table.hero("Бран"), table.hero("Искра")
    adjust = f"/scenarios/{table.launched_id}/characters/{bran}/wallet/adjust"
    await table.m.act("wallet_adjust", character_id=bran, currency="coin", amount=100)
    await table.m.act("wallet_adjust", character_id=iskra, currency="coin", amount=100)

    async def over_http() -> None:
        done = await table.gm.http.post(adjust, json={"currency": "coin", "amount": 5})
        assert done.status_code == 200, done.text

    async def over_socket(seat, to: str, amount: int) -> None:
        await seat.act("wallet_transfer", to_character_id=to, currency="coin", amount=amount)

    for _ in range(8):
        await asyncio.gather(over_http(), over_socket(table.a, iskra, 3), over_http(), over_socket(table.b, bran, 1))
    await table.settle()
    purses = {w["character_id"]: w["balances"]["coin"] for w in table.m.all("wallet")}
    assert (purses[bran], purses[iskra]) == (100 + 16 * 5 - 8 * 3 + 8, 100 + 8 * 3 - 8)


async def test_many_http_edits_do_not_stall_the_table(table):
    """Сорок правок разом — больше, чем соединений с базой. Стол всё равно отвечает."""
    scene = await table.open_scene("Лес")
    path = f"/scenarios/{table.launched_id}/npcs/{table.npc('Гоблин')}"
    card = await _card(table.gm, path)
    edits = [_save(table.gm, path, card, name=f"Гоблин {i}", card_version=None) for i in range(40)]
    moves = [table.m.act("move_to_scene", scene_id=scene, npc_id=table.npc(n)) for n in ("Волк", "Староста")]
    results = await asyncio.wait_for(asyncio.gather(*edits, *moves), timeout=60)
    assert {r.status_code for r in results[:40]} == {200}
    await eventually(lambda: len(table.m.scene(scene)["private"]["npc_ids"]) == 2, what="оба НПС на сцене")
    await table.settle()


async def test_player_photo_waits_for_its_turn(table):
    bran = table.hero("Бран")
    photo = {"data": json.dumps({"icon_url": "https://example.com/a.png"})}
    await asyncio.gather(
        table.p1.http.put(f"/applications/by-character/{bran}/photos", data=photo),
        table.m.act("wallet_adjust", character_id=bran, currency="coin", amount=10),
    )
    await eventually(lambda: table.m.one("player_character", bran)["icon_url"] == "https://example.com/a.png",
                     what="новое фото у мастера")


# ── связь копии с заготовкой ──────────────────────────────────────────────────

async def test_lineage_needs_access(table):
    """Раньше любой вошедший мог переписать объект чужого сценария, зная его id."""
    wolf, base = table.npc("Волк"), f"/scenarios/{table.launched_id}/entity-lineage"
    stranger = await Person(table.server, f"Чужой {uuid.uuid4().hex[:8]}").sign_up(master=True)
    patch = {"entity_type": "npc", "entity_id": wolf, "fields": {"name": "взлом"}}
    try:
        for who in (stranger, table.p1):
            assert (await who.http.get(f"{base}/npc/{wolf}")).status_code == 403
            for path, body in (("patch", {**patch, "side": "current"}), ("patch", {**patch, "side": "prep"}),
                               ("sync", {"entity_type": "npc", "entity_id": wolf, "direction": "to_prep"})):
                assert (await who.http.post(f"{base}/{path}", json=body)).status_code == 403, path
            assert (await who.http.post(f"{base}/npc/{wolf}/ensure-prep")).status_code == 403
    finally:
        await stranger.close()


async def test_lineage_works_for_the_master(table):
    wolf, base = table.npc("Волк"), f"/scenarios/{table.launched_id}/entity-lineage"
    patch = {"entity_type": "npc", "entity_id": wolf, "side": "current", "fields": {"name": "Белый волк"}}
    out = await table.gm.post(f"{base}/patch", patch)
    assert out["current"]["name"] == "Белый волк" and out["prep"]["name"] == "Волк"
    out = await table.gm.post(f"{base}/sync", {"entity_type": "npc", "entity_id": wolf, "direction": "to_prep"})
    assert out["prep"]["name"] == "Белый волк"


async def test_location_card_keeps_rules_grid_and_inner_places(table):
    """Карточка локации не знала полей правил и сетки: любое сохранение их стирало."""
    base = f"/scenarios/{table.launched_id}/locations"
    places = {p["name"]: p["id"] for p in await table.gm.get(base)}
    path = f"{base}/{places['Лес']}"
    made = await table.gm.http.post(base, data={"data": json.dumps({
        "name": "Поляна", "description_for_master": "", "description_for_players": "",
        "parent_location_id": places["Лес"], "data": {}})})
    assert made.status_code == 200, made.text
    grid = {"cols": 4, "rows": 3, "origin_x": 0, "origin_y": 0, "cell_w": 10, "cell_h": 10}
    await table.m.act("set_location_map_grid", location_id=places["Лес"], map_grid=grid)

    async def save(card: dict, **changes):
        keys = ("name", "description_for_master", "description_for_players", "tags", "data", "sublocations",
                "parent_location_id", "card_version")
        # Карты и сцены отдаём как есть: их сохранение проверяют другие тесты.
        return await table.gm.http.put(path, data={"data": json.dumps({k: card[k] for k in keys} | changes)})

    card = await table.gm.get(path)
    assert [s["name"] for s in card["sublocations"]] == ["Пещера", "Поляна"] and card["data"]["map_grid"] == grid
    for name in ("Бор", "Чаща"):
        done = await save(await table.gm.get(path), name=name)
        assert done.status_code == 200, done.text
    after = await table.gm.get(path)
    assert after["data"] == card["data"], "ни потерь, ни обёртки"
    assert [s["name"] for s in after["sublocations"]] == ["Пещера", "Поляна"]

    # Внутри появилось место, о котором открытая карточка не знает.
    await table.gm.http.post(base, data={"data": json.dumps({
        "name": "Овраг", "description_for_master": "", "description_for_players": "",
        "parent_location_id": places["Лес"], "data": {}})})
    assert (await save(after, name="Лес")).status_code == 409
