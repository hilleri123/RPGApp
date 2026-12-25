#!/usr/bin/env bash
# Commit (optional), push master, build the images on this machine, send them to the
# production host and run deploy.sh there.
#
# The build stays here because production has 2 GB of memory: building next to the live
# services left the site unresponsive for an hour (2026-12-18).
#
# Usage:
#   ./ship-prod.sh "commit message here"   # commit dirty tree, push, deploy
#   ./ship-prod.sh --no-commit             # push current HEAD only, then deploy
#   ./ship-prod.sh --deploy-only           # build and deploy origin/master, push nothing
#
# Env overrides:
#   PROD_HOST=shurik@2.26.229.198
#   PROD_DIR=~/RPGApp
#   PROD_BRANCH=master
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"
# shellcheck source=scripts/progress.sh
source "$ROOT/scripts/progress.sh"
# Сколько шёл каждый этап в прошлый раз: отсюда оценка, когда всё закончится.
TIMES_FILE="$ROOT/.git/ship-prod.times"

PROD_HOST="${PROD_HOST:-shurik@2.26.229.198}"
PROD_DIR="${PROD_DIR:-~/RPGApp}"
PROD_BRANCH="${PROD_BRANCH:-master}"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

log()  { echo -e "${GREEN}==>${NC} $*"; }
warn() { echo -e "${YELLOW}warning:${NC} $*" >&2; }
die()  { echo -e "${RED}error:${NC} $*" >&2; exit 1; }

MODE="commit-push-deploy"
COMMIT_MSG=""

usage() {
  cat <<EOF
Usage: $(basename "$0") ["commit message"]
       $(basename "$0") --no-commit
       $(basename "$0") --deploy-only

  Default: if the working tree is dirty, require a commit message, commit,
  fast-forward merge onto ${PROD_BRANCH}, push, then SSH deploy.

  --no-commit     Skip commit; push current ${PROD_BRANCH} and deploy
  --deploy-only   Build and deploy origin/${PROD_BRANCH} as is, push nothing

Environment:
  PROD_HOST=${PROD_HOST}
  PROD_DIR=${PROD_DIR}
  PROD_BRANCH=${PROD_BRANCH}
EOF
}

for arg in "$@"; do
  case "$arg" in
    -h|--help) usage; exit 0 ;;
    --no-commit) MODE="push-deploy" ;;
    --deploy-only) MODE="deploy-only" ;;
    -*) die "Unknown flag: $arg (try --help)" ;;
    *)
      if [[ -n "$COMMIT_MSG" ]]; then
        die "Only one commit message allowed"
      fi
      COMMIT_MSG="$arg"
      ;;
  esac
done

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "'$1' not found in PATH"
}

require_cmd git
require_cmd ssh
require_cmd docker

ensure_on_branch() {
  local branch
  branch="$(git branch --show-current)"
  if [[ "$branch" != "$PROD_BRANCH" ]]; then
    log "Checking out ${PROD_BRANCH} (was on ${branch})"
    git checkout "$PROD_BRANCH"
  fi
}

do_commit() {
  if [[ -z "$(git status --porcelain)" ]]; then
    log "Working tree clean — nothing to commit"
    return 0
  fi

  if [[ -z "$COMMIT_MSG" ]]; then
    die "Working tree is dirty. Pass a commit message, or use --no-commit / --deploy-only"
  fi

  log "Staging changes"
  git add -A
  # Keep local scratch / secrets out of the ship commit when present
  git reset HEAD -- \
    .env \
    .env.* \
    '*.pem' \
    2>/dev/null || true

  if [[ -z "$(git diff --cached --name-only)" ]]; then
    warn "Nothing staged after exclusions — aborting commit"
    die "No files to commit (only excluded paths changed?)"
  fi

  log "Committing"
  git commit -m "$COMMIT_MSG"
}

do_push() {
  ensure_on_branch
  log "Pushing ${PROD_BRANCH} to origin"
  git push -u origin "$PROD_BRANCH"
  log "Local HEAD: $(git log -1 --oneline)"
}

WORK=""
REGISTRY=""
cleanup() {
  _p_ticker_stop
  [[ -z "$REGISTRY" ]] || docker rm -fv "$REGISTRY" >/dev/null 2>&1 || true
  [[ -z "$WORK" ]] || rm -rf "$WORK"
}
trap cleanup EXIT

# Собирается ровно то, что лежит в origin: незакоммиченное и локальные .env в образ не попадут.
build_images() {
  git fetch -q origin "$PROD_BRANCH"
  REVISION="$(git rev-parse "origin/$PROD_BRANCH")"
  WORK="$(mktemp -d)"
  git archive "$REVISION" | tar -x -C "$WORK"
  # Переменные compose нужны только при запуске, сборке хватит любых. Без них compose
  # засыпает вывод предупреждениями, поэтому заглушки — всем, у кого нет своего значения.
  grep -oE '\$\{[A-Z_]+(:\?|\})' "$WORK/compose.prod.yml" | sed -E 's/^\$\{([A-Z_]+).*/\1=build/' | sort -u > "$WORK/.env"
  local compose=(docker compose --project-directory "$WORK" -f "$WORK/compose.prod.yml")

  log "Building $(git log -1 --oneline "$REVISION")"
  # По одному образу: все сразу (Next, Go, Python) съедают память машины целиком.
  local services service i=0
  # Только сервисы со своей сборкой: db, redis и прочие готовые образы собирать нечего.
  mapfile -t services < <("${compose[@]}" config --format json 2>/dev/null |
    python3 -c 'import json, sys; print("\n".join(n for n, s in json.load(sys.stdin)["services"].items() if "build" in s))')
  for service in "${services[@]}"; do
    i=$((i + 1))
    part "build:$service" "образ $i/${#services[@]}: $service"
    if ! "${compose[@]}" build "$service" 2> >(grep -v 'level=warning' >&2); then
      die "build $service failed"
    fi
  done
  mapfile -t IMAGES < <("${compose[@]}" config --images 2>/dev/null | grep '^rpgzona/' | sort -u)
}

# Образы едут через временный реестр и SSH: так передаются только слои, которых на проде ещё нет.
send_images() {
  local port image
  REGISTRY="$(docker run -d -p 127.0.0.1::5000 registry:2)"
  port="$(docker port "$REGISTRY" 5000/tcp | sed 's/.*://')"
  until curl -sf "http://127.0.0.1:$port/v2/" >/dev/null; do sleep 0.5; done
  part send:local "образы во временный реестр"
  for image in "${IMAGES[@]}"; do
    docker tag "$image" "127.0.0.1:$port/$image"
    docker push -q "127.0.0.1:$port/$image"
    docker image rm "127.0.0.1:$port/$image" >/dev/null
  done

  part send:remote "прод забирает новые слои (${#IMAGES[@]} образов)"
  ssh -o BatchMode=yes -o ExitOnForwardFailure=yes -R "127.0.0.1:$port:127.0.0.1:$port" "$PROD_HOST" \
    bash -s -- "$port" "${IMAGES[@]}" <<'REMOTE'
set -euo pipefail
if pgrep -f '[.]/deploy.sh' >/dev/null; then
  echo "deploy.sh is already running" >&2
  exit 1
fi
port="$1"; shift
# Сначала приезжает всё, потом меняются метки: обрыв связи не оставит половину новых образов.
n=0
for image in "$@"; do
  n=$((n + 1)); started=$SECONDS
  docker pull -q "127.0.0.1:$port/$image" >/dev/null
  echo "[$(TZ=Europe/Moscow date +%H:%M:%S)]      на проде $n/$#: $image ($((SECONDS - started))с)"
done
for image in "$@"; do
  docker tag "127.0.0.1:$port/$image" "$image"
  docker image rm "127.0.0.1:$port/$image" >/dev/null
done
REMOTE
}

# deploy.sh идёт под nohup: пропадёт связь — он доработает сам.
do_remote_deploy() {
  step build "Сборка образов здесь"
  build_images
  step send "Отправка образов на прод"
  send_images
  step deploy "deploy.sh на проде (у него свои этапы и оценка)"
  ssh -o BatchMode=yes -o ServerAliveInterval=15 "$PROD_HOST" bash -s -- "$PROD_DIR" "$PROD_BRANCH" "$REVISION" <<'REMOTE'
set -euo pipefail
cd "${1/#\~/$HOME}"
# 24.12.2026 соединение с GitHub замолчало, и fetch висел 12 минут. Keepalive обрывает
# мёртвое соединение за полминуты, дальше ещё попытка.
export GIT_SSH_COMMAND="ssh -o ConnectTimeout=10 -o ServerAliveInterval=10 -o ServerAliveCountMax=3"
for attempt in 1 2 3; do
  git fetch -q origin "$2" && break
  ((attempt < 3)) || { echo "git fetch не прошёл три раза" >&2; exit 1; }
  echo "[$(TZ=Europe/Moscow date +%H:%M:%S)] git fetch не ответил, попытка $((attempt + 1))" >&2
  sleep 5
done
git checkout -q "$2"
git merge -q --ff-only "$3"
log="$HOME/rpgapp-deploy.log"
from=$(( $(wc -c < "$log" 2>/dev/null || echo 0) + 1 ))
nohup ./deploy.sh --skip-pull --no-build >> "$log" 2>&1 < /dev/null &
tail -c "+$from" -f --pid=$! "$log"
wait $!
REMOTE
}

case "$MODE" in
  commit-push-deploy)
    progress_init "$TIMES_FILE" push build send deploy
    step push "Коммит и пуш"
    do_commit
    do_push
    do_remote_deploy
    ;;
  push-deploy)
    progress_init "$TIMES_FILE" push build send deploy
    step push "Пуш"
    do_push
    do_remote_deploy
    ;;
  deploy-only)
    progress_init "$TIMES_FILE" build send deploy
    do_remote_deploy
    ;;
esac

progress_finish
log "Done"
