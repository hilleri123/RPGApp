#!/usr/bin/env bash
# Собирает сервис переговорки здесь и запускает его на российском сервере.
# Там мало диска, поэтому туда едет только готовый образ, без исходников и кеша сборки.
#
#   ./deploy-table.sh
#
# TABLE_HOST — куда ставить. На сервере нужен ~/rpg-table/.env, см. go/cmd/table/README.md.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

HOST="${TABLE_HOST:-shurik@176.123.165.212}"
IMAGE=rpgzona/table:latest
remote() { ssh -o BatchMode=yes "$HOST" "$@"; }

remote 'test -s ~/rpg-table/.env' || {
  echo "На $HOST нет ~/rpg-table/.env — как его завести, написано в go/cmd/table/README.md" >&2
  exit 1
}

echo "==> Сборка"
docker build --platform linux/amd64 --target table -t "$IMAGE" go

echo "==> Отправка образа"
docker save "$IMAGE" | gzip | remote 'gunzip | docker load'
remote 'cat > ~/rpg-table/compose.yml' < compose.table.yml

echo "==> Запуск"
remote 'cd ~/rpg-table && docker compose up -d --wait && docker image prune -f >/dev/null && docker compose ps'
