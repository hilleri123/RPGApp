"""Описание действий и персонажей для PDF с итогами игры.

Плагин отвечает на два вопроса:
- report_action(action, names) → {"title", "lines", "roll_seeds"} или None;
- report_character(character) → [(подпись, значение)].
Здесь — общие ответы и помощники, которыми плагины собирают свои.
"""

from __future__ import annotations

import re
from typing import Any

# «[//location:uuid]» и «[//npc:uuid|Подпись]» — ссылки на сущности в тексте.
_LINK = re.compile(r"\[//([a-z_]+):([0-9a-fA-F-]{36})(?:\|([^\]]*))?\]")

OUTCOME_TITLES = {
    "hit_10_plus": "10+, полный успех",
    "hit_7_9": "7–9, частичный успех",
    "miss": "6−, провал",
    "miss_6_minus": "6−, провал",
    "success": "успех",
    "failure": "провал",
}


def clean_text(text: Any, names: dict[str, str] | None = None) -> str:
    """Ссылки на сущности → их имена, лишние пробелы прочь."""
    names = names or {}

    def link(match: re.Match) -> str:
        return match.group(3) or names.get(match.group(2).lower(), "")

    value = _LINK.sub(link, str(text or ""))
    return re.sub(r"\s+", " ", value).strip()


def outcome_title(outcome: Any) -> str:
    key = str(outcome or "")
    return OUTCOME_TITLES.get(key, key.replace("_", " "))


def roll_line(roll: dict) -> str:
    """«2d6: 6 + 2 = 10 — 10+, полный успех»."""
    if not isinstance(roll, dict):
        return ""
    dice = [str(d) for d in (roll.get("dice") or []) if d is not None]
    expression = roll.get("expression") or ""
    parts = []
    if dice:
        parts.append(f"{expression + ': ' if expression else ''}{' + '.join(dice)} = {roll.get('total')}")
    elif roll.get("total") is not None:
        parts.append(f"итог {roll.get('total')}")
    if roll.get("outcome"):
        parts.append(outcome_title(roll.get("outcome")))
    return " — ".join(parts)


def _character_names(rows: Any, names: dict[str, str]) -> list[str]:
    out = []
    for row in rows or []:
        if isinstance(row, dict):
            name = row.get("name") or names.get(str(row.get("id") or "").lower())
        else:
            name = names.get(str(row).lower())
        if name:
            out.append(str(name))
    return out


def describe_common_action(action: dict, names: dict[str, str]) -> dict | None:
    """Действия, общие для всех систем. Неизвестное действие в отчёт не идёт."""
    key = str(action.get("actionKey") or "")
    data = ((action.get("workflow") or {}).get("stageData") or {})
    if key == "grant_xp":
        who = _character_names(data.get("characters"), names)
        lines = [f"+{data.get('amount')} опыта: {', '.join(who)}" if who else f"+{data.get('amount')} опыта"]
        comment = clean_text(data.get("comment"), names)
        if comment:
            lines.append(comment)
        return {"title": "Опыт", "lines": lines, "roll_seeds": []}
    if key == "issue_changes":
        lines = manifest_lines(data, names)
        if not lines:
            return None
        return {"title": "Последствия", "lines": lines, "roll_seeds": []}
    return None


def manifest_lines(data: dict, names: dict[str, str]) -> list[str]:
    """Строки «что изменилось» (урон, лечение, ресурсы) из стадии change_manifest."""
    stages = data.get("stages") or {}
    drafts = data.get("drafts") or {}
    manifest = stages.get("perform_move.change_manifest") or drafts.get("perform_move.change_manifest") or {}
    out = []
    for line in manifest.get("lines") or []:
        if not isinstance(line, dict):
            continue
        label = clean_text(line.get("label"), names)
        payload = line.get("payload") or {}
        dice = payload.get("dice") or []
        if dice and payload.get("total_raw") is not None and "=" not in label:
            label = f"{label}: {' + '.join(str(d) for d in dice)} = {payload.get('total_raw')}"
        if label:
            out.append(label)
    # Строка урона без броска, если ниже та же строка уже с костями, — лишняя.
    return [line for i, line in enumerate(out) if not any(other.startswith(line + ":") for other in out[i + 1:])]
