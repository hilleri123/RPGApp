"""Обезличивание данных прода перед переносом на дев-стенд.

Запускается в контейнере app против ВРЕМЕННОЙ базы (POSTGRES_DB=prod_import):

    python scripts/anonymize_import.py db --base-url http://localhost:6602 --map-out /app/.prod_import_map.json

  - пользователи: имя «Игрок xxxx», почта player-xxxxxxxx@prod.dev, без telegram, ника,
    аватаров; пароль у всех один — DEV_PASSWORD (по умолчанию dev-password);
  - настоящие имена и @ники заменяются псевдонимами во всех текстовых и JSON-колонках;
  - ссылки https://rpgzona.xyz / https://rpgzona.ru → адрес дев-стенда.

    python scripts/anonymize_import.py redis --map /app/.prod_import_map.json --dir /app/.prod_import_redis

  - кладёт в дев-Redis ключи прода (JSON-файлы из --dir), заменив имена и ссылки;
    существующие ключи не трогает.

Карта «настоящее → псевдоним» живёт только во временном файле и удаляется скриптом импорта.
"""

from __future__ import annotations

import argparse
import asyncio
import json
import os
from pathlib import Path

from sqlalchemy import text
from sqlalchemy.ext.asyncio import create_async_engine

from app.auth.auth_service import get_password_hash
from app.infrastructure.settings import settings

PROD_ORIGINS = ("https://www.rpgzona.xyz", "https://rpgzona.xyz", "https://www.rpgzona.ru", "https://rpgzona.ru")
TEXT_TYPES = ("text", "character varying", "json", "jsonb")


def _alias(user_id: str) -> tuple[str, str]:
    short = user_id.replace("-", "")
    return f"Игрок {short[:4]}", f"player-{short[:8]}@prod.dev"


async def anonymize_db(base_url: str, map_out: Path) -> None:
    if not settings.sqlalchemy_database_url.rstrip("/").endswith("/prod_import"):
        raise SystemExit("Только для временной базы prod_import (POSTGRES_DB=prod_import)")
    engine = create_async_engine(settings.sqlalchemy_database_url)
    password = os.getenv("DEV_PASSWORD", "dev-password")
    hashed = get_password_hash(password)
    replacements: dict[str, str] = {}

    async with engine.begin() as conn:
        users = (await conn.execute(text('SELECT id, full_name, tg, email FROM "user"'))).all()
        for user_id, full_name, tg, email in users:
            name, mail = _alias(str(user_id))
            if full_name and len(full_name.strip()) >= 3 and '"' not in full_name and "\\" not in full_name:
                replacements[full_name.strip()] = name
            if tg:
                handle = tg.lstrip("@").strip()
                if len(handle) >= 3:
                    replacements[f"@{handle}"] = f"@{name.replace(' ', '_')}"
                    replacements.setdefault(handle, name.replace(" ", "_"))
            if email and "@" in email:
                replacements[email] = mail
            await conn.execute(
                text(
                    'UPDATE "user" SET full_name = :name, email = :mail, tg = NULL, telegram_id = NULL, '
                    "icon_url = NULL, img_url = NULL, hashed_password = :pw WHERE id = :id"
                ),
                {"name": name, "mail": mail, "pw": hashed, "id": user_id},
            )
        # Длинные строки раньше коротких: «Анна Ли» не должна заменяться по частям.
        ordered = sorted(replacements.items(), key=lambda kv: -len(kv[0]))
        origins = [(o, base_url.rstrip("/")) for o in PROD_ORIGINS]

        columns = (
            await conn.execute(
                text(
                    "SELECT table_name, column_name, data_type FROM information_schema.columns "
                    "WHERE table_schema = 'public' AND data_type = ANY(:types) "
                    "AND table_name NOT IN ('alembic_version')"
                ),
                {"types": list(TEXT_TYPES)},
            )
        ).all()
        changed = 0
        for table, column, data_type in columns:
            cast = {"json": "::json", "jsonb": "::jsonb"}.get(data_type, "")
            for old, new in ordered + origins:
                if table == "user" and column in ("full_name", "email", "tg"):
                    continue
                result = await conn.execute(
                    text(
                        f'UPDATE "{table}" SET "{column}" = replace("{column}"::text, :old, :new){cast} '
                        f'WHERE strpos("{column}"::text, :old) > 0'
                    ),
                    {"old": old, "new": new},
                )
                changed += result.rowcount or 0
    await engine.dispose()
    map_out.write_text(json.dumps({"replacements": ordered, "origins": origins}, ensure_ascii=False), encoding="utf-8")
    print(f"обезличено пользователей: {len(users)}, замен в данных: {changed}, пароль импортированных: {password}")


async def import_redis(map_path: Path, folder: Path) -> None:
    import app.main  # noqa: F401  (порядок импортов: redis_service ↔ managers)
    from app.infrastructure.redis_service import redis_client

    data = json.loads(map_path.read_text(encoding="utf-8"))
    pairs = [tuple(p) for p in data["replacements"]] + [tuple(p) for p in data["origins"]]
    added = skipped = 0
    for path in sorted(folder.glob("*.json")):
        key = path.stem.replace("__", ":")
        raw = path.read_text(encoding="utf-8").strip()
        if not raw:
            continue
        for old, new in pairs:
            raw = raw.replace(json.dumps(old, ensure_ascii=False)[1:-1], json.dumps(new, ensure_ascii=False)[1:-1])
        value = json.loads(raw)
        ok = await redis_client.json().set(key, "$", value, nx=True)
        if ok:
            added += 1
        else:
            skipped += 1
    print(f"redis: добавлено ключей {added}, уже были {skipped}")


def main() -> None:
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="cmd", required=True)
    db = sub.add_parser("db")
    db.add_argument("--base-url", required=True)
    db.add_argument("--map-out", required=True, type=Path)
    rd = sub.add_parser("redis")
    rd.add_argument("--map", required=True, type=Path)
    rd.add_argument("--dir", required=True, type=Path)
    args = parser.parse_args()
    if args.cmd == "db":
        asyncio.run(anonymize_db(args.base_url, args.map_out))
    else:
        asyncio.run(import_redis(args.map, args.dir))


if __name__ == "__main__":
    main()
