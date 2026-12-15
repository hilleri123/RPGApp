"""PDF с итогами сыгранной сессии.

Что внутри: кто играл, пересказ, лента игры (реплики со стола вперемешку
с ходами, бросками и хроникой — по времени) и персонажи на конец игры.

Сборка — XeLaTeX в отдельном контейнере session-report (в образе приложения TeX нет).
Рассылка — событием боту: в группу, где лобби создавали командой бота, иначе в личку
мастеру и игрокам.
"""

from __future__ import annotations

import asyncio
import logging
import re
import shutil
import subprocess
import tempfile
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any
from uuid import UUID
from zoneinfo import ZoneInfo

import jinja2
from sqlalchemy import select
from sqlalchemy.ext.asyncio import AsyncSession

from app import models
from app.infrastructure.settings import settings
from app.services import ai_jobs
from app.services.table_session import MEDIA_ROOT, tables_of, utterances_of

logger = logging.getLogger(__name__)

TEMPLATE_DIR = Path(__file__).resolve().parents[1] / "templates" / "report"
REPORT_DIR = "reports"
# Статусы, в которых отчёт чего-то ждёт: их обходит сборщик.
WAITING = ("waiting", "recap")
# Реплики одного человека с паузой меньше этой склеиваются в абзац.
SPEECH_JOIN = timedelta(seconds=45)
LOCAL_TZ = ZoneInfo("Europe/Moscow")
PALETTE = ["1F5F8B", "8B2F1F", "2F7A3D", "6B3F8B", "8B6A1F", "1F7A7A", "8B1F5A", "4A4A4A"]


# ── Данные ──────────────────────────────────────────────────────────────────


@dataclass
class Entry:
    at: datetime
    kind: str  # speech | action | roll | note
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
class CharacterCard:
    name: str
    player: str
    color: str
    rows: list[tuple[str, str]] = field(default_factory=list)
    containers: list[tuple[str, list[str]]] = field(default_factory=list)
    wallet: str = ""


@dataclass
class ReportData:
    title: str
    scenario: str
    started_at: datetime | None
    finished_at: datetime | None
    people: list[Person]
    recap: str
    entries: list[Entry]
    characters: list[CharacterCard]
    had_speech: bool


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
    utterances: list[tuple[datetime, str, str, str | None, str]],
    log_lines: list[dict],
    actions: list[tuple[datetime, str, str, dict]],
    notes: list[tuple[datetime, str, str | None]],
    who_of_user: dict[str, tuple[str, str]],
) -> list[Entry]:
    """Свести реплики, журнал, действия и хронику в одну ленту по времени.

    utterances: (время, кто, текст, игровое время, цвет)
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

    for at, who, text, game_time, color in utterances:
        text = (text or "").strip()
        if text:
            entries.append(Entry(at=at, kind="speech", who=who, color=color, text=text, game_time=game_time))
    # При равном времени ход идёт раньше реплики о нём.
    order = {"note": 0, "action": 1, "roll": 2, "speech": 3}
    entries.sort(key=lambda e: (e.at, order.get(e.kind, 9)))

    merged: list[Entry] = []
    last_end: datetime | None = None
    for entry in entries:
        prev = merged[-1] if merged else None
        if (
            entry.kind == "speech" and prev is not None and prev.kind == "speech"
            and prev.who == entry.who and last_end is not None and entry.at - last_end <= SPEECH_JOIN
        ):
            prev.text = f"{prev.text} {entry.text}"
        else:
            merged.append(entry)
        if entry.kind == "speech":
            last_end = entry.at
    entries = merged
    return entries


def action_actor(body: dict) -> str:
    """Кто ходил: первый участник действия, кроме мастера; иначе тот, кто его начал."""
    participants = body.get("participants") or {}
    gm = str(participants.get("gmUserId") or "")
    for user_id in body.get("participantIds") or []:
        if str(user_id) != gm:
            return str(user_id)
    return str(participants.get("initiatorUserId") or "")


async def _names_of_session(db: AsyncSession, gs: models.GameSession) -> dict[str, str]:
    """id персонажей, НПС и локаций → имена, для ссылок в тексте."""
    names: dict[str, str] = {}
    scenario_ids = {sid for sid in (gs.scenario_id, gs.launched_scenario_id) if sid}
    if not scenario_ids:
        return names
    queries = [
        select(models.PlayerCharacter.id, models.PlayerCharacter.name)
        .join(models.CharacterScenario, models.CharacterScenario.character_id == models.PlayerCharacter.id)
        .where(models.CharacterScenario.scenario_id.in_(scenario_ids)),
        select(models.NPC.id, models.NPC.name).where(models.NPC.scenario_id.in_(scenario_ids)),
        select(models.Location.id, models.Location.name).where(models.Location.scenario_id.in_(scenario_ids)),
    ]
    for query in queries:
        rows = (await db.execute(query)).all()
        names.update({str(row_id).lower(): name for row_id, name in rows if name})
    return names


async def _containers_of(db: AsyncSession, character_id: UUID) -> list[tuple[str, list[str]]]:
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
            out.append((container.name or "Вещи", sorted(items)))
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


async def collect(db: AsyncSession, gs: models.GameSession, *, recap: str = "") -> ReportData:
    from app.plugins.resolver import get_factory_from_db
    from app.services.wallet_service import currencies_for_scenario

    factory = None
    try:
        factory = await get_factory_from_db(db, gs.scenario_id, None)
    except Exception:
        logger.exception("game report: no plugin for session %s", gs.id)
    names = await _names_of_session(db, gs)

    master = await db.get(models.User, gs.master_id) if gs.master_id else None
    players = (await db.execute(
        select(models.Player).where(models.Player.game_session_id == gs.id)
    )).scalars().all()

    people: list[Person] = []
    who_of_user: dict[str, tuple[str, str]] = {}
    color_of_character: dict[str, str] = {}
    master_name = (master.full_name if master else None) or "Мастер"
    people.append(Person(name=master_name, role="Мастер", color="4A4A4A"))
    if gs.master_id:
        who_of_user[str(gs.master_id)] = ("Мастер", "4A4A4A")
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

    # Реплики со всех столов этого подхода.
    utterances: list[tuple[datetime, str, str, str | None, str]] = []
    for table in await tables_of(db, gs.id):
        participants = (await db.execute(
            select(models.TableParticipant).where(models.TableParticipant.table_session_id == table.id)
        )).scalars().all()
        speaker: dict[Any, tuple[str, str]] = {}
        for row in participants:
            if row.character_id and str(row.character_id).lower() in names:
                speaker[row.id] = (names[str(row.character_id).lower()], color_of_character.get(str(row.character_id), ""))
            elif row.bind_kind == "master":
                speaker[row.id] = ("Мастер", "4A4A4A")
            else:
                speaker[row.id] = (row.display_name or "Участник", "")
        for row in await utterances_of(db, table.id):
            who, color = speaker.get(row.participant_id, ("Участник", ""))
            utterances.append((_aware(row.real_started_at), who, row.text, row.game_time, color))

    log_lines = [row.body for row in (await db.execute(
        select(models.SessionLogRow).where(models.SessionLogRow.session_id == gs.id)
    )).scalars().all() if isinstance(row.body, dict)]

    roll_time: dict[str, datetime] = {}
    for body in log_lines:
        if body.get("log_type") == "roll" and body.get("seed"):
            at = _parse_dt(body.get("dt"))
            if at:
                roll_time[str(body["seed"])] = at

    actions: list[tuple[datetime, str, str, dict]] = []
    for row in (await db.execute(
        select(models.SessionActionRow).where(models.SessionActionRow.session_id == gs.id)
    )).scalars().all():
        body = row.body if isinstance(row.body, dict) else {}
        if body.get("status") != "completed" or factory is None:
            continue
        try:
            described = factory.report_action(body, names)
        except Exception:
            logger.exception("game report: plugin could not describe action %s", body.get("id"))
            described = None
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

    entries = build_timeline(
        utterances=utterances, log_lines=log_lines, actions=actions, notes=notes, who_of_user=who_of_user,
    )

    currencies = []
    try:
        currencies = await currencies_for_scenario(db, gs.scenario_id)
    except Exception:
        logger.exception("game report: currencies")
    characters: list[CharacterCard] = []
    for index, player in enumerate(players):
        snapshot = player.finished_with_character_data or player.character_snapshot or {}
        if not snapshot.get("name"):
            continue
        rows: list[tuple[str, str]] = []
        if factory is not None:
            try:
                rows = list(factory.report_character(snapshot))
            except Exception:
                logger.exception("game report: plugin could not describe character")
        card = CharacterCard(
            name=str(snapshot["name"]),
            player=next((p.name for p in people[1:] if p.character == snapshot["name"]), ""),
            color=color_hex(player.color, PALETTE[index % len(PALETTE)]),
            rows=rows,
        )
        if player.character_id:
            card.containers = await _containers_of(db, player.character_id)
            card.wallet = await _wallet_of(db, player.character_id, currencies)
        characters.append(card)

    scenario = await db.get(models.Scenario, gs.scenario_id) if gs.scenario_id else None
    return ReportData(
        title=gs.name or (scenario.name if scenario else "Игра"),
        scenario=(scenario.name if scenario else "") or "",
        started_at=started,
        finished_at=finished,
        people=people,
        recap=recap,
        entries=entries,
        characters=characters,
        had_speech=bool(utterances),
    )


def recap_source(entries: list[Entry]) -> str:
    lines = []
    for entry in entries:
        if entry.kind == "speech":
            lines.append(f"{entry.who}: {entry.text}")
        elif entry.kind in ("action", "roll"):
            detail = "; ".join(entry.lines)
            lines.append(f"[{entry.who or 'Мастер'} — {entry.text}{': ' + detail if detail else ''}]")
        else:
            lines.append(f"[{entry.text}]")
    return "\n".join(lines)


# ── LaTeX ───────────────────────────────────────────────────────────────────

_TEX_SPECIAL = {
    "\\": r"\textbackslash{}",
    "&": r"\&",
    "%": r"\%",
    "$": r"\$",
    "#": r"\#",
    "_": r"\_",
    "{": r"\{",
    "}": r"\}",
    "~": r"\textasciitilde{}",
    "^": r"\textasciicircum{}",
    "<": r"\textless{}",
    ">": r"\textgreater{}",
}
# Эмодзи и прочее, чего нет в шрифтах PT: не ломаем сборку квадратиками.
_UNPRINTABLE = re.compile("[\U00010000-\U0010FFFF☀-➿️‍\u0000-\u0008\u000B-\u001F]")


_ARROWS = {
    "→": r"\ensuremath{\rightarrow}",
    "←": r"\ensuremath{\leftarrow}",
    "↔": r"\ensuremath{\leftrightarrow}",
    "⇒": r"\ensuremath{\Rightarrow}",
}


def tex(value: Any) -> str:
    text = _UNPRINTABLE.sub("", str(value if value is not None else ""))
    text = "".join(_TEX_SPECIAL.get(ch, ch) for ch in text)
    # «[» сразу после переноса строки LaTeX принял бы за необязательный аргумент.
    text = text.replace("[", "{[}").replace("]", "{]}")
    # Стрелок нет в шрифтах PT — берём из математического.
    for arrow, command in _ARROWS.items():
        text = text.replace(arrow, command)
    return text


def tex_paragraphs(value: Any) -> str:
    chunks = [chunk.strip() for chunk in re.split(r"\n\s*\n", str(value or "")) if chunk.strip()]
    return "\n\n".join(tex(chunk).replace("\n", " ") for chunk in chunks)


def _local(value: datetime | None, fmt: str) -> str:
    if value is None:
        return ""
    return value.astimezone(LOCAL_TZ).strftime(fmt)


def render_tex(data: ReportData) -> str:
    env = jinja2.Environment(
        loader=jinja2.FileSystemLoader(str(TEMPLATE_DIR)),
        block_start_string=r"\BLOCK{",
        block_end_string="}",
        variable_start_string=r"\VAR{",
        variable_end_string="}",
        comment_start_string=r"\#{",
        comment_end_string="}",
        trim_blocks=True,
        lstrip_blocks=True,
        autoescape=False,
        undefined=jinja2.StrictUndefined,
    )
    env.filters["tex"] = tex
    env.filters["paragraphs"] = tex_paragraphs
    env.filters["hm"] = lambda value: _local(value, "%H:%M")
    colors: dict[str, str] = {}
    for person in data.people:
        if person.color:
            colors.setdefault(person.color, f"who{len(colors)}")
    for entry in data.entries:
        if entry.color:
            colors.setdefault(entry.color, f"who{len(colors)}")
    for card in data.characters:
        colors.setdefault(card.color, f"who{len(colors)}")
    duration = ""
    if data.started_at and data.finished_at and data.finished_at > data.started_at:
        minutes = int((data.finished_at - data.started_at).total_seconds() // 60)
        duration = f"{minutes // 60} ч {minutes % 60:02d} мин" if minutes >= 60 else f"{minutes} мин"
    return env.get_template("game.tex.j2").render(
        data=data,
        colors=colors,
        date=_local(data.started_at or data.finished_at, "%d.%m.%Y"),
        started=_local(data.started_at, "%H:%M"),
        finished=_local(data.finished_at, "%H:%M"),
        duration=duration,
    )


def compile_pdf(source: str, timeout: int = 120) -> bytes:
    """XeLaTeX без shell-escape во временной папке. Ошибка — с хвостом лога."""
    if shutil.which("xelatex") is None:
        raise RuntimeError("xelatex не установлен: PDF собирает контейнер session-report")
    with tempfile.TemporaryDirectory(prefix="report-") as folder:
        tex_path = Path(folder) / "report.tex"
        tex_path.write_text(source, encoding="utf-8")
        command = ["xelatex", "-no-shell-escape", "-interaction=nonstopmode", "-halt-on-error", "report.tex"]
        result = subprocess.run(command, cwd=folder, capture_output=True, timeout=timeout)
        pdf = Path(folder) / "report.pdf"
        if result.returncode != 0 or not pdf.is_file():
            log = (Path(folder) / "report.log")
            tail = log.read_text(encoding="utf-8", errors="replace")[-3000:] if log.is_file() else result.stdout.decode(errors="replace")[-3000:]
            raise RuntimeError(f"xelatex не собрал PDF:\n{tail}")
        return pdf.read_bytes()


def file_name(data: ReportData) -> str:
    base = re.sub(r"[^\w\-. ]+", "", data.title.replace(":", "-"), flags=re.UNICODE).strip(" .") or "игра"
    return f"{base[:60]} {_local(data.started_at, '%d.%m.%Y')}.pdf".strip()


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


# ── Жизненный цикл ──────────────────────────────────────────────────────────


async def speech_pending(db: AsyncSession, game_session_id: UUID) -> bool:
    for table in await tables_of(db, game_session_id):
        if table.status in ("joining", "live", "lobby", "stopping", "transcribing"):
            return True
        busy = (await db.execute(
            select(models.TableSegment.id).where(
                models.TableSegment.table_session_id == table.id,
                models.TableSegment.status.in_(("pending", "transcribing")),
            ).limit(1)
        )).first()
        if busy:
            return True
    return False


async def wake_worker(game_session_id: UUID) -> None:
    """Позвать сборщик. Не вышло — он найдёт отчёт сам при обходе."""
    try:
        from app.infrastructure.rabbitmq import publish_game_report

        await publish_game_report(str(game_session_id))
    except Exception:
        logger.exception("could not queue the game report of session %s", game_session_id)


async def request_report(
    db: AsyncSession, game_session_id: UUID, *, again: bool = False, skip_ai: bool = False
) -> models.GameReport:
    """Завести (или перезапустить) отчёт. Коммит — на вызывающем.

    skip_ai — собрать сразу из того, что есть. Иначе пересказ пишется заново: с прошлой
    сборки могла распознаться речь.
    """
    report = (await db.execute(
        select(models.GameReport).where(models.GameReport.game_session_id == game_session_id)
    )).scalars().first()
    if report is None:
        report = models.GameReport(game_session_id=game_session_id, status="waiting", skip_ai=skip_ai)
        db.add(report)
        await db.flush()
    elif again:
        report.status = "waiting"
        report.error = None
        report.requested_at = datetime.now(timezone.utc)
        report.sent_at = None
        report.skip_ai = skip_ai
        if not skip_ai:
            report.recap = None
            report.recap_claimed_at = None
            report.recap_attempts = 0
    return report


async def advance(db: AsyncSession, report: models.GameReport, *, now: datetime | None = None) -> str:
    """Один шаг: ждать речь → ждать пересказ → собрать PDF → отдать боту. Возвращает новый статус."""
    now = now or datetime.now(timezone.utc)
    if report.status not in WAITING:
        return report.status
    gs = await db.get(models.GameSession, report.game_session_id)
    if gs is None:
        report.status = "error"
        report.error = "Сессия удалена"
        return report.status
    # Помощник — домашняя машина, она может быть выключена. Вышел срок — собираем с тем, что есть.
    deadline = _aware(report.requested_at) + timedelta(hours=settings.report_ai_wait_hours)
    if ai_jobs.enabled() and not report.skip_ai and now < deadline:
        if report.status == "waiting":
            if await speech_pending(db, gs.id):
                return report.status
            if report.recap is None and (await collect(db, gs)).entries:
                report.status = "recap"
        if report.status == "recap" and not ai_jobs.recap_settled(report, now):
            return report.status
    report.status = "building"
    await db.commit()
    try:
        data = await collect(db, gs, recap=report.recap or "")
        if not data.entries and not data.characters:
            report.status = "empty"
            report.built_at = now
            return report.status
        pdf = await asyncio.to_thread(compile_pdf, render_tex(data))
        relative = f"{REPORT_DIR}/{gs.id}.pdf"
        target = MEDIA_ROOT / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(pdf)
        report.file_path = relative
        report.built_at = datetime.now(timezone.utc)
        report.status = "ready"
        await db.commit()

        event = {
            "event": "game_report",
            "pdf_path": relative,
            "file_name": file_name(data),
            "caption": f"Итоги игры «{data.title}»" + (f", {_local(data.started_at, '%d.%m.%Y')}" if data.started_at else ""),
            **(await recipients(db, gs)),
        }
        from app.infrastructure.rabbitmq import publish_bot_event

        await publish_bot_event(event)
        report.status = "sent"
        report.sent_at = datetime.now(timezone.utc)
    except Exception as exc:
        logger.exception("game report failed for session %s", gs.id)
        report.status = "error"
        report.error = str(exc)[-2000:]
    return report.status
