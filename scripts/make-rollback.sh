#!/usr/bin/env bash
# Ветка для отката на старую метку: код оттуда, а миграции и хранение Redis — нынешние.
#
#   scripts/make-rollback.sh go-core-with-python-bridge
#   PROD_BRANCH=rollback/go-core-with-python-bridge ./ship-prod.sh --deploy-only     # после git push
#
# Просто выкатить метку нельзя: alembic не узнает номер миграции, на котором стоит база, а старый
# compose поднимет Redis без данных. Базу назад не откатываем: новые колонки старому коду не мешают,
# а downgrade стёр бы то, что в них записали.
set -euo pipefail

REF="${1:?метка или коммит, на который откатываемся}"
ROOT="$(git rev-parse --show-toplevel)"
cd "$ROOT"
NOW="$(git rev-parse HEAD)"
git rev-parse --verify -q "$REF^{commit}" >/dev/null || { echo "нет такого: $REF" >&2; exit 1; }
BRANCH="rollback/${REF//\//-}"
git show-ref -q --verify "refs/heads/$BRANCH" && { echo "ветка $BRANCH уже есть" >&2; exit 1; }

# Своя рабочая папка: в текущей могут лежать незакоммиченные правки.
WORK="$(mktemp -d)"
trap 'cd "$ROOT"; git worktree remove --force "$WORK/tree" 2>/dev/null || true; rm -rf "$WORK"' EXIT
git worktree add -q -b "$BRANCH" "$WORK/tree" "$REF"
cd "$WORK/tree"

added="$(git diff --name-only --diff-filter=A HEAD "$NOW" -- RPGdata/alembic/versions)"
git checkout -q "$NOW" -- RPGdata/alembic/versions scripts/move-redis-data.sh
python3 - <<'PY'
import re

compose = open("compose.prod.yml").read()
if "redis_data:/data" not in compose:
    head, redis = compose.split("\n  redis:\n", 1)
    redis = redis.replace("- redis_data:/redis_data", "- redis_data:/data", 1)
    redis = redis.replace("    environment:\n", '    environment:\n      REDIS_ARGS: "--appendonly yes --appendfsync everysec"\n', 1)
    open("compose.prod.yml", "w").write(head + "\n  redis:\n" + redis)

deploy = open("deploy.sh").read()
if "move-redis-data.sh" not in deploy:
    call = ('  "$ROOT/scripts/move-redis-data.sh" "$("${COMPOSE[@]}" ps -aq redis)"\n'
            '  "${COMPOSE[@]}" up -d --no-build redis\n\n')
    deploy, n = re.subn(r"(?m)^  step up ", lambda m: call + m.group(0), deploy, count=1)
    assert n == 1, "в deploy.sh нет этапа up"
    open("deploy.sh", "w").write(deploy)
PY
git add -A
git diff --cached --quiet || git commit -qm "Rollback to $REF: current migrations, Redis data on the volume"

echo "Готова ветка $BRANCH"
if [[ -n "$added" ]]; then
  echo "Миграции новее метки (старый код с ними должен работать; если какая-то удаляет или переименовывает"
  echo "колонки, откатывать так нельзя):"
  sed 's/^/  /' <<<"$added"
  while read -r f; do
    grep -nE 'op\.(drop_|rename_|alter_column)|DROP |RENAME ' <(sed '/^def downgrade/,$d' "$f") | sed "s#^#  ! $(basename "$f"): #" || true
  done <<<"$added"
fi
echo "Дальше: git push -u origin $BRANCH && PROD_BRANCH=$BRANCH ./ship-prod.sh --deploy-only"
