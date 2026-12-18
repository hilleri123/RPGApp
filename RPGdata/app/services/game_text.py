"""Строки для итогов игры: бросок словами и текст без ссылок на сущности."""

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
    value = _LINK.sub(lambda link: link.group(3) or names.get(link.group(2).lower(), ""), str(text or ""))
    return re.sub(r"\s+", " ", value).strip()


def roll_line(roll: dict) -> str:
    """«2d6: 6 + 2 = 10 — 10+, полный успех»."""
    dice = [str(d) for d in (roll.get("dice") or []) if d is not None]
    expression, total, outcome = roll.get("expression"), roll.get("total"), str(roll.get("outcome") or "")
    parts = []
    if dice:
        parts.append(f"{expression + ': ' if expression else ''}{' + '.join(dice)} = {total}")
    elif total is not None:
        parts.append(f"итог {total}")
    if outcome:
        parts.append(OUTCOME_TITLES.get(outcome, outcome.replace("_", " ")))
    return " — ".join(parts)
