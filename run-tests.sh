#!/usr/bin/env bash
# Все тесты бэкенда на поднятом compose.dev.yml. Части независимы и идут одновременно,
# замер скорости — последним, чтобы ему никто не мешал.
set -u
cd "$(dirname "$0")"
logs=$(mktemp -d)
# Стенд ходит через ядро на Go, как браузер на проде. Собирается здесь, на рабочей машине.
(cd go && CGO_ENABLED=0 nice -n 10 go build -trimpath -o ../RPGdata/.core/core ./cmd/core) || { echo "ядро на Go не собралось"; exit 1; }
run() { # run <имя> <номер части> <аргументы pytest…>
  local name=$1 part=$2; shift 2
  docker compose -f compose.dev.yml exec -T -e GAME_TESTS_PART="$part" -e CORE_PYTHON="${CORE_PYTHON:-}" app \
    nice -n 10 python -m pytest -q -p no:warnings -p no:cacheprovider --show-capture=no --tb=short "$@" >"$logs/$name" 2>&1 </dev/null
  local code=$?
  echo "== $name: $(tail -n 1 "$logs/$name")"
  [ $code -eq 0 ] || { grep -vE '^[.sF]+ +\[' "$logs/$name" | tail -n 60; return 1; }
}
game() { printf 'tests/game/test_%s.py ' "$@"; }

run unit 0 tests --ignore=tests/game & jobs=($!)
run game-0 0 $(game auth transcript master_api blades_and_john) & jobs+=($!)
run game-1 1 $(game access actions concurrency connection table) & jobs+=($!)
run game-2 2 tests/game $(printf -- '--ignore=tests/game/test_%s.py ' \
  auth transcript master_api blades_and_john access actions concurrency connection table speed) & jobs+=($!)
failed=0
for job in "${jobs[@]}"; do wait "$job" || failed=1; done
run speed 0 tests/game/test_speed.py || failed=1
exit $failed
