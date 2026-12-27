#!/usr/bin/env bash
# Данные Redis — в том. До 27.12.2026 том был подключён к /redis_data, а Redis писал в /data, то есть
# внутрь контейнера: пересоздание контейнера стирало идущие игры, а сбой — последние минуты.
#
#   move-redis-data.sh <контейнер redis>
#
# Если том уже на /data (или контейнера нет), скрипт ничего не делает. Иначе включает AOF на живом
# Redis (с пустым AOF новая настройка подняла бы пустую базу, не взглянув на dump.rdb), останавливает
# контейнер и кладёт его /data в том. Поднять Redis с новой настройкой — дело того, кто позвал.
# Прежние данные остаются в остановленном контейнере, пока compose его не пересоздаст.
set -euo pipefail

C="${1:-}"
[[ -n "$C" ]] && docker inspect "$C" >/dev/null 2>&1 || { echo "redis: контейнера нет, переносить нечего"; exit 0; }
mounts="$(docker inspect -f '{{range .Mounts}}{{.Destination}} {{end}}' "$C")"
if [[ " $mounts " == *" /data "* ]]; then
  echo "redis: данные уже в томе"
  exit 0
fi
[[ " $mounts " == *" /redis_data "* ]] || { echo "redis: у контейнера нет тома /redis_data, переносить некуда" >&2; exit 1; }

cli() { docker exec "$C" redis-cli "$@" | tr -d '\r'; }
keys() { cli info keyspace | sed -n 's/^db[0-9]*:keys=\([0-9]*\),.*/\1/p' | awk '{n += $1} END {print n + 0}'; }

[[ "$(docker inspect -f '{{.State.Running}}' "$C")" == true ]] || docker start "$C" >/dev/null
for ((i = 0; i < 60; i++)); do
  [[ "$(cli ping 2>/dev/null || true)" == PONG ]] && break
  sleep 1
done
[[ "$(cli ping)" == PONG ]] || { echo "redis не отвечает" >&2; exit 1; }

before="$(keys)"
[[ "$(cli config set appendonly yes)" == OK ]] || { echo "redis: AOF не включился" >&2; exit 1; }
for ((i = 0; i < 120; i++)); do
  info="$(cli info persistence)"
  if grep -q '^aof_enabled:1' <<<"$info" && grep -q '^aof_rewrite_in_progress:0' <<<"$info" &&
    grep -q '^aof_rewrite_scheduled:0' <<<"$info"; then
    break
  fi
  sleep 1
done
grep -q '^aof_last_bgrewrite_status:ok' <<<"$info" && grep -q '^aof_rewrite_in_progress:0' <<<"$info" ||
  { echo "redis: AOF не записан" >&2; exit 1; }

# Остановка дописывает AOF до последней команды.
docker stop -t 30 "$C" >/dev/null
# Через временную папку: два docker cp одного контейнера разом ждут друг друга вечно.
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
docker cp -q "$C:/data/." "$tmp"
docker cp -q "$tmp/." "$C:/redis_data"
echo "redis: перенесено в том, ключей было $before"
