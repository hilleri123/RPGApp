"""Ход сыгранной игры без речи: кто играл, что делал, с чем остался.

Отсюда сервис `go/cmd/transcript` собирает пересказ и PDF. Речь он вплетает сам, а ядро
отдаёт то, что знает только оно: правила, имена, журнал, хронику и получателей.
"""

from __future__ import annotations

import logging
import re
from dataclasses import dataclass, field
from datetime import datetime, timezone
from typing import Any
from uuid import UUID

from fastapi import HTTPException
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.services.table_session import marks_for_session

logger = logging.getLogger(__name__)

PALETTE = ["1F5F8B", "8B2F1F", "2F7A3D", "6B3F8B", "8B6A1F", "1F7A7A", "8B1F5A", "4A4A4A"]
MASTER = ("Мастер", "4A4A4A")


# ── Данные ──────────────────────────────────────────────────────────────────


@dataclass
class Entry:
    at: datetime
    kind: str  # action | roll | note
    who: str = ""
    text: str = ""
    lines: list[str] = field(default_factory=list)
    color: str = ""
    game_time: str | None = None


@dataclass
class Person:
    name: str
    role: str
    character: str = ""
    color: str = ""


@dataclass
class Voice:
    name: str
    color: str = ""


@dataclass
class Mark:
    at: datetime
    game_time: str


@dataclass
class Container:
    name: str
    items: list[str]


@dataclass
class CharacterCard:
    name: str
    player: str
    color: str
    rows: list[tuple[str, str]] = field(default_factory=list)
    containers: list[Container] = field(default_factory=list)
    wallet: str = ""


@dataclass
class Course:
    title: str
    scenario: str
    started_at: datetime | None
    finished_at: datetime | None
    people: list[Person]
    # Чей голос скрывается за привязкой в комнате: master, character:<id>.
    voices: dict[str, Voice]
    marks: list[Mark]
    entries: list[Entry]
    characters: list[CharacterCard]
    recipients: dict[str, Any]


def _aware(value: datetime | None) -> datetime | None:
    if value is None:
        return None
    return value if value.tzinfo else value.replace(tzinfo=timezone.utc)


def _parse_dt(value: Any) -> datetime | None:
    if isinstance(value, datetime):
        return _aware(value)
    if not value:
        return None
    try:
        return _aware(datetime.fromisoformat(str(value).replace("Z", "+00:00")))
    except ValueError:
        return None


def color_hex(value: Any, fallback: str) -> str:
    """Цвет игрока для печати. Слишком светлый (белый, жёлтый) на бумаге не виден — берём запасной."""
    raw = str(value or "").strip().lstrip("#")
    if re.fullmatch(r"[0-9a-fA-F]{3}", raw):
        raw = "".join(ch * 2 for ch in raw)
    if not re.fullmatch(r"[0-9a-fA-F]{6}", raw):
        return fallback
    r, g, b = (int(raw[i:i + 2], 16) / 255 for i in (0, 2, 4))
    if 0.2126 * r + 0.7152 * g + 0.0722 * b > 0.72:
        return fallback
    return raw.upper()


def build_timeline(
    *,
    log_lines: list[dict],
    actions: list[tuple[datetime, str, str, dict]],
    notes: list[tuple[datetime, str, str | None]],
    who_of_user: dict[str, tuple[str, str]],
) -> list[Entry]:
    """Свести журнал, действия и хронику в одну ленту по времени.

    actions:    (время, кто, цвет, {"title", "lines", "roll_seeds"})
    notes:      (время, текст, игровое время)
    Бросок, который уже показан внутри хода, второй раз не выводится.
    """
    entries: list[Entry] = []
    shown_seeds: set[str] = set()
    for at, who, color, described in actions:
        shown_seeds.update(str(s) for s in described.get("roll_seeds") or [] if s)
        entries.append(Entry(
            at=at, kind="action", who=who, color=color,
            text=str(described.get("title") or ""), lines=list(described.get("lines") or []),
        ))

    rolled: list[tuple[str, datetime]] = []
    shown_rolls: list[tuple[str, datetime, tuple, Any]] = []
    for body in sorted(log_lines, key=lambda b: _parse_dt(b.get("dt")) or datetime.min.replace(tzinfo=timezone.utc)):
        at = _parse_dt(body.get("dt"))
        if at is None:
            continue
        user = str(body.get("user_id") or "")
        who, color = who_of_user.get(user, ("", ""))
        kind = body.get("log_type")
        if kind == "roll":
            rolled.append((user, at))
            seed = str(body.get("seed") or "")
            if seed and seed in shown_seeds:
                continue
            # Один бросок иногда пишется в журнал дважды (под именем и как «свободный бросок»).
            dice = tuple(body.get("dice") or [])
            if any(u == user and d == dice and t == body.get("total") and abs((at - a).total_seconds()) <= 3
                   for u, a, d, t in shown_rolls):
                continue
            shown_rolls.append((user, at, dice, body.get("total")))
            from plugins.common.report import roll_line

            entries.append(Entry(
                at=at, kind="roll", who=who, color=color,
                text=str(body.get("title") or "Бросок"), lines=[roll_line(body)],
            ))
        elif kind == "action_text":
            text = str(body.get("text") or "").strip()
            if not text:
                continue
            tags = body.get("tags") or []
            # «7-9 hit: 2+5 +0 = 7» — подпись к броску, который уже есть в ленте.
            if "roll" in tags and any(u == user and abs((at - t).total_seconds()) <= 5 for u, t in rolled):
                continue
            entries.append(Entry(at=at, kind="note", who=who, color=color, text=text))

    for at, text, game_time in notes:
        if text.strip():
            entries.append(Entry(at=at, kind="note", text=text.strip(), game_time=game_time))

    order = {"note": 0, "action": 1, "roll": 2}
    entries.sort(key=lambda e: (e.at, order[e.kind]))
    return entries


def action_actor(body: dict) -> str:
    """Кто ходил: первый участник действия, кроме мастера; иначе тот, кто его начал."""
    participants = body.get("participants") or {}
    gm = str(participants.get("gmUserId") or "")
    for user_id in body.get("participantIds") or []:
        if str(user_id) != gm:
            return str(user_id)
    return str(participants.get("initiatorUserId") or "")


async def _names_of_session(db: AsyncSession, gs: models.GameSession) -> tuple[dict[str, str], dict[str, str]]:
    """id → имя: отдельно персонажи, отдельно всё, на что ссылается текст (ещё НПС и локации)."""
    names: dict[str, str] = {}
    scenario_ids = {sid for sid in (gs.scenario_id, gs.launched_scenario_id) if sid}
    if not scenario_ids:
        return {}, names
    queries = [
        select(models.PlayerCharacter.id, models.PlayerCharacter.name)
        .join(models.CharacterScenario, models.CharacterScenario.character_id == models.PlayerCharacter.id)
        .where(models.CharacterScenario.scenario_id.in_(scenario_ids)),
        select(models.NPC.id, models.NPC.name).where(models.NPC.scenario_id.in_(scenario_ids)),
        select(models.Location.id, models.Location.name).where(models.Location.scenario_id.in_(scenario_ids)),
    ]
    found = [{str(row_id).lower(): name for row_id, name in (await db.execute(query)).all() if name} for query in queries]
    for part in found:
        names.update(part)
    return found[0], names


async def _containers_of(db: AsyncSession, character_id: UUID) -> list[Container]:
    containers = (await db.execute(
        select(models.Inventory)
        .where(models.Inventory.character_id == character_id)
        .order_by(models.Inventory.sort_order, models.Inventory.name)
    )).unique().scalars().all()
    out = []
    for container in containers:
        items = []
        for link in container.links or []:
            name = getattr(link.item, "name", None)
            if not name:
                continue
            items.append(f"{name} ×{link.qty}" if (link.qty or 1) > 1 else name)
        if items:
            out.append(Container(container.name or "Вещи", sorted(items)))
    return out


async def _wallet_of(db: AsyncSession, character_id: UUID, currencies: list[dict]) -> str:
    wallet = (await db.execute(
        select(models.Wallet).where(models.Wallet.character_id == character_id)
    )).scalars().first()
    if wallet is None:
        return ""
    balances = ((wallet.data or {}).get("balances") or {})
    titles = {str(c.get("id")): c.get("title") or c.get("id") for c in currencies}
    parts = [f"{amount} {titles.get(code, code)}" for code, amount in balances.items() if amount]
    return ", ".join(parts)


async def collect(db: AsyncSession, gs: models.GameSession) -> Course:
    from app.plugins.resolver import rule_of
    from app.rules import systems
    from app.services.wallet_service import currencies_for_scenario

    rule = None
    try:
        rule = await rule_of(db, scenario_id=gs.scenario_id)
    except HTTPException:
        logger.exception("game course: no rules for session %s", gs.id)
    heroes, names = await _names_of_session(db, gs)

    master = await db.get(models.User, gs.master_id) if gs.master_id else None
    players = (await db.execute(
        select(models.Player).where(models.Player.game_session_id == gs.id)
    )).scalars().all()

    people: list[Person] = []
    who_of_user: dict[str, tuple[str, str]] = {}
    color_of_character: dict[str, str] = {}
    master_name = (master.full_name if master else None) or "Мастер"
    people.append(Person(name=master_name, role=MASTER[0], color=MASTER[1]))
    if gs.master_id:
        who_of_user[str(gs.master_id)] = MASTER
    for index, player in enumerate(players):
        snapshot = player.finished_with_character_data or player.character_snapshot or {}
        character = str(snapshot.get("name") or "")
        color = color_hex(player.color, PALETTE[index % len(PALETTE)])
        user = await db.get(models.User, player.user_id) if player.user_id else None
        player_name = (user.full_name if user else None) or player.name or "Игрок"
        people.append(Person(name=player_name, role="Игрок", character=character, color=color))
        if player.user_id:
            who_of_user[str(player.user_id)] = (character or player_name, color)
        if player.character_id:
            color_of_character[str(player.character_id)] = color

    voices = {f"character:{hero}": Voice(name, color_of_character.get(hero, "")) for hero, name in heroes.items()}
    voices["master"] = Voice(*MASTER)

    log_lines = [row.body for row in (await db.execute(
        select(models.SessionLogRow).where(models.SessionLogRow.session_id == gs.id)
    )).scalars().all() if isinstance(row.body, dict)]

    roll_time: dict[str, datetime] = {}
    for body in log_lines:
        if body.get("log_type") == "roll" and body.get("seed"):
            at = _parse_dt(body.get("dt"))
            if at:
                roll_time[str(body["seed"])] = at

    snapshots = [player.finished_with_character_data or player.character_snapshot or {} for player in players]
    played = [row for row in (await db.execute(
        select(models.SessionActionRow).where(models.SessionActionRow.session_id == gs.id)
    )).scalars().all() if isinstance(row.body, dict) and row.body.get("status") == "completed"]
    told_actions: list[dict | None] = [None] * len(played)
    told_characters: list[list[tuple[str, str]]] = [[] for _ in snapshots]
    if rule:
        # Молчание сервиса правил не глотаем: transcript получит 503 и придёт за ходом игры ещё раз.
        told_actions, told_characters = await systems.report(
            rule, actions=[row.body for row in played], characters=snapshots, names=names)

    actions: list[tuple[datetime, str, str, dict]] = []
    for row, described in zip(played, told_actions):
        body = row.body
        if not described:
            continue
        seeds = [s for s in described.get("roll_seeds") or [] if s in roll_time]
        at = min((roll_time[s] for s in seeds), default=None) or _aware(row.changed_at)
        who, color = who_of_user.get(action_actor(body), ("", ""))
        actions.append((at, who, color, described))

    started, finished = _aware(gs.created_at), _aware(gs.finished_at)
    notes: list[tuple[datetime, str, str | None]] = []
    scenario_ids = [sid for sid in (gs.launched_scenario_id, gs.scenario_id) if sid]
    if scenario_ids and started:
        query = select(models.ChronicleLine).where(
            models.ChronicleLine.scenario_id.in_(scenario_ids),
            models.ChronicleLine.real_at >= started,
        )
        if finished:
            query = query.where(models.ChronicleLine.real_at <= finished)
        for line in (await db.execute(query)).scalars().all():
            kind = line.kind or ""
            if kind.startswith("plugin:") or "move" in kind or "roll" in kind:
                continue  # ходы и опыт уже есть в ленте из действий
            from plugins.common.report import clean_text

            notes.append((_aware(line.real_at), clean_text(line.text, names), line.game_time))

    entries = build_timeline(log_lines=log_lines, actions=actions, notes=notes, who_of_user=who_of_user)

    currencies = []
    try:
        currencies = await currencies_for_scenario(db, gs.scenario_id)
    except Exception:
        logger.exception("game course: currencies")
    characters: list[CharacterCard] = []
    for index, player in enumerate(players):
        snapshot = snapshots[index]
        if not snapshot.get("name"):
            continue
        card = CharacterCard(
            name=str(snapshot["name"]),
            player=next((p.name for p in people[1:] if p.character == snapshot["name"]), ""),
            color=color_hex(player.color, PALETTE[index % len(PALETTE)]),
            rows=told_characters[index],
        )
        if player.character_id:
            card.containers = await _containers_of(db, player.character_id)
            card.wallet = await _wallet_of(db, player.character_id, currencies)
        characters.append(card)

    scenario = await db.get(models.Scenario, gs.scenario_id) if gs.scenario_id else None
    return Course(
        title=gs.name or (scenario.name if scenario else "Игра"),
        scenario=(scenario.name if scenario else "") or "",
        started_at=started,
        finished_at=finished,
        people=people,
        voices=voices,
        marks=[Mark(at, game_time) for at, game_time in await marks_for_session(db, gs.id)],
        entries=entries,
        characters=characters,
        recipients=await recipients(db, gs),
    )


# ── Получатели ──────────────────────────────────────────────────────────────


async def recipients(db: AsyncSession, gs: models.GameSession) -> dict:
    """Группа, где создали лобби, иначе личка мастера и игроков (у кого есть Telegram)."""
    if gs.telegram_chat_id:
        return {"chat_id": int(gs.telegram_chat_id), "thread_id": int(gs.telegram_thread_id) if gs.telegram_thread_id else None}
    user_ids = {gs.master_id} if gs.master_id else set()
    user_ids.update(
        uid for uid in (await db.execute(
            select(models.Player.user_id).where(models.Player.game_session_id == gs.id)
        )).scalars().all() if uid
    )
    telegram_ids = []
    if user_ids:
        telegram_ids = [int(tid) for tid in (await db.execute(
            select(models.User.telegram_id).where(models.User.id.in_(user_ids), models.User.telegram_id.isnot(None))
        )).scalars().all() if tid]
    return {"telegram_ids": sorted(set(telegram_ids))}
