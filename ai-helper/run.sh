#!/usr/bin/env bash
# Помощник: забирает с сервера записи и игры, отдаёт расшифровку и пересказ.
#   ./run.sh          работать, пока не остановят
#   ./run.sh --once   разобрать всё, что накопилось, и выйти
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

command -v ffmpeg >/dev/null || { echo "Нужен ffmpeg: sudo apt install ffmpeg" >&2; exit 1; }
[[ -f .env ]] || { echo "Нет .env — скопируйте .env.example и впишите AI_WORKER_TOKEN" >&2; exit 1; }

# Отметка ставится после удачной установки: оборванная начнётся заново.
stamp=.venv/.installed
if [[ ! -f $stamp || requirements.txt -nt $stamp ]]; then
  echo "Ставлю зависимости (первый раз — несколько гигабайт)…"
  python3 -m venv .venv
  .venv/bin/pip install -q --upgrade pip
  .venv/bin/pip install -q -r requirements.txt
  touch "$stamp"
fi
exec .venv/bin/python -m helper "$@"
