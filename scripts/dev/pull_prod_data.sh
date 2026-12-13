#!/usr/bin/env bash
# Данные прода → дев-стенд (эта машина). Прод только читается.
#
# Добавляет данные прода к тестовым: совпадающие строки (тот же id или та же
# уникальная пара) остаются деванскими, повторный запуск подтягивает новое.
# Игроки обезличиваются (scripts/anonymize_import.py), ссылки rpgzona.* → дев.
#
# Использование:  ./scripts/dev/pull_prod_data.sh
# Переменные:     PROD_HOST (shurik@2.26.229.198), DEV_BASE_URL (http://localhost:6602),
#                 DEV_PASSWORD (пароль всех импортированных игроков, по умолчанию dev-password)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$ROOT"

PROD_HOST="${PROD_HOST:-shurik@2.26.229.198}"
DEV_BASE_URL="${DEV_BASE_URL:-http://localhost:6602}"
DEV_PASSWORD="${DEV_PASSWORD:-dev-password}"
COMPOSE=(docker compose -f compose.dev.yml)
STAMP="$(date +%Y-%m-%d_%H-%M-%S)"
OUT=".dev_data/prod_import"
TMP_DB="prod_import"
MAP_FILE="RPGdata/.prod_import_map.json"
REDIS_DIR="RPGdata/.prod_import_redis"
mkdir -p "$OUT"

log() { echo -e "\033[0;32m==>\033[0m $*"; }

cleanup() {
  rm -f "$MAP_FILE"
  rm -rf "$REDIS_DIR"
  "${COMPOSE[@]}" exec -T db sh -c "dropdb -U \"\$POSTGRES_USER\" --if-exists $TMP_DB" >/dev/null 2>&1 || true
}
trap cleanup EXIT

psql_dev() { "${COMPOSE[@]}" exec -T db sh -c "psql -U \"\$POSTGRES_USER\" -d \"\$POSTGRES_DB\" -Atc \"$1\""; }

counts() {
  psql_dev "select 'users='||(select count(*) from \\\"user\\\")||' scenarios='||(select count(*) from scenario)||' sessions='||(select count(*) from game_session)||' items='||(select count(*) from game_item)||' npcs='||(select count(*) from npc)"
}

log "Было на деве: $(counts)"

log "1. Дамп прода"
ssh -o BatchMode=yes "$PROD_HOST" 'docker exec rpgapp-db-1 sh -c "pg_dump -U \$POSTGRES_USER -d \$POSTGRES_DB -Fc"' > "$OUT/prod_$STAMP.dump"
log "   $(du -h "$OUT/prod_$STAMP.dump" | cut -f1)"

log "2. Страховочный дамп дева: $OUT/dev_before_$STAMP.dump"
"${COMPOSE[@]}" exec -T db sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "$OUT/dev_before_$STAMP.dump"

log "3. Временная база $TMP_DB"
"${COMPOSE[@]}" exec -T db sh -c "dropdb -U \"\$POSTGRES_USER\" --if-exists $TMP_DB && createdb -U \"\$POSTGRES_USER\" $TMP_DB"
"${COMPOSE[@]}" exec -T db sh -c "pg_restore -U \"\$POSTGRES_USER\" -d $TMP_DB --no-owner --no-acl" < "$OUT/prod_$STAMP.dump" 2>&1 | grep -v "already exists" || true

log "4. Миграции временной базы до текущего кода"
# alembic.ini жёстко указывает на rpg_sessions — адрес временной базы задаём явно.
"${COMPOSE[@]}" exec -T -e PYTHONPATH=/app app python - <<PY 2>&1 | grep -E "Running upgrade|ERROR|Error" || true
import os
from alembic import command
from alembic.config import Config
cfg = Config("alembic.ini")
user = os.getenv("POSTGRES_USER", "postgres")
pw = os.getenv("POSTGRES_PASSWORD", "postgres")
cfg.set_main_option("sqlalchemy.url", f"postgresql://{user}:{pw}@db:5432/$TMP_DB")
command.upgrade(cfg, "head")
PY
TMP_REV=$("${COMPOSE[@]}" exec -T db sh -c "psql -U \"\$POSTGRES_USER\" -d $TMP_DB -Atc 'select version_num from alembic_version'")
DEV_REV=$(psql_dev "select version_num from alembic_version")
if [ "$TMP_REV" != "$DEV_REV" ]; then
  echo "Миграции временной базы не дошли до дева: $TMP_REV != $DEV_REV" >&2
  exit 1
fi
log "   временная база на $TMP_REV, как дев"

log "5. Обезличивание и ссылки"
"${COMPOSE[@]}" exec -T -e POSTGRES_DB=$TMP_DB -e PYTHONPATH=/app -e DEV_PASSWORD="$DEV_PASSWORD" app \
  python scripts/anonymize_import.py db --base-url "$DEV_BASE_URL" --map-out /app/.prod_import_map.json

log "6. Слияние в дев (совпадения остаются деванскими)"
"${COMPOSE[@]}" exec -T db sh -c "pg_dump -U \"\$POSTGRES_USER\" -d $TMP_DB --data-only --column-inserts \
    --on-conflict-do-nothing --disable-triggers \
    -T alembic_version -T object_change -T visibility_member" \
  | grep -v "pg_catalog.setval" \
  | "${COMPOSE[@]}" exec -T db sh -c 'psql -U "$POSTGRES_USER" -d "$POSTGRES_DB" -q -v ON_ERROR_STOP=0' 2>&1 \
  | grep -vE "^(INSERT|SET|ALTER TABLE|$)" | sort | uniq -c | head -20 || true
# Последовательности только вверх: значения с прода не должны откатить деванские.
psql_dev "select setval('flaticon_credit_icon_id_seq', greatest((select last_value from flaticon_credit_icon_id_seq), coalesce((select max(icon_id) from flaticon_credit), 1)))" >/dev/null 2>&1 || true

log "7. Картинки (существующие файлы не перезаписываются)"
ssh -o BatchMode=yes "$PROD_HOST" 'docker run --rm -v rpgapp_media_data:/m alpine tar c -C /m .' \
  | docker run --rm -i -v rpgapp_media_data:/m alpine tar x -k -C /m 2>&1 | grep -v "File exists" | tail -3 || true

log "8. Живое состояние Redis (лобби, запущенные сценарии)"
mkdir -p "$REDIS_DIR"
for key in $(ssh -o BatchMode=yes "$PROD_HOST" "docker exec rpgapp-redis-1 sh -c \"redis-cli --scan --pattern 'lobby:*'; redis-cli --scan --pattern 'launched:*'\""); do
  ssh -o BatchMode=yes "$PROD_HOST" "docker exec rpgapp-redis-1 redis-cli --raw JSON.GET '$key'" > "$REDIS_DIR/${key//:/__}.json" || true
done
"${COMPOSE[@]}" exec -T -e PYTHONPATH=/app app \
  python scripts/anonymize_import.py redis --map /app/.prod_import_map.json --dir /app/.prod_import_redis

cat > "$OUT/README.txt" <<TXT
Импорт с прода: $STAMP
Вход: логин — имя «Игрок xxxx» (вход по имени), пароль у всех: $DEV_PASSWORD
Почты вида player-xxxxxxxx@prod.dev, telegram и аватары убраны.
Импортированные игроки (мастера отмечены *):
$(psql_dev "select full_name || case when can_be_master or is_admin then ' *' else '' end from \\\"user\\\" where email like '%@prod.dev' order by 1")
Откат дев-базы: docker compose -f compose.dev.yml exec -T db sh -c 'pg_restore -U "\$POSTGRES_USER" -d "\$POSTGRES_DB" --clean --if-exists' < $OUT/dev_before_$STAMP.dump
TXT

log "Стало на деве: $(counts)"
log "Пароль импортированных игроков: $DEV_PASSWORD (см. $OUT/README.txt)"
