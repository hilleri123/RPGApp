#!/usr/bin/env bash
# Pull master and deploy production with Alembic migrations.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$ROOT"
# shellcheck source=scripts/progress.sh
source "$ROOT/scripts/progress.sh"
trap _p_ticker_stop EXIT
# Сколько шёл каждый этап в прошлый раз: отсюда оценка в журнале выкатки.
TIMES_FILE="$HOME/.rpgapp-deploy.times"

COMPOSE_FILE="compose.prod.yml"
COMPOSE=(docker compose -f "$COMPOSE_FILE")
PROJECT_NAME="${COMPOSE_PROJECT_NAME:-$(basename "$ROOT" | tr '[:upper:]' '[:lower:]' | tr -cd '[:alnum:]_-')}"
MIGRATE_CONTAINER="${PROJECT_NAME}-migrate-1"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

SKIP_PULL=0
NO_BUILD=0

usage() {
  cat <<EOF
Usage: $(basename "$0") [--skip-pull] [--no-build]

  --skip-pull   Skip git pull (redeploy current checkout only)
  --no-build    Use the images already on this host (ship-prod.sh sends them)

Pulls origin/master, builds images on this host unless told not to, runs Alembic via the
migrate service, then recreates the application containers. Missing service secrets
are generated and appended to .env.
EOF
}

log()  { echo -e "${GREEN}==>${NC} $*"; }
warn() { echo -e "${YELLOW}warning:${NC} $*" >&2; }
die()  { echo -e "${RED}error:${NC} $*" >&2; exit 1; }

for arg in "$@"; do
  case "$arg" in
    --skip-pull) SKIP_PULL=1 ;;
    --no-build) NO_BUILD=1 ;;
    -h|--help) usage; exit 0 ;;
    *) die "Unknown argument: $arg (try --help)" ;;
  esac
done

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "'$1' not found in PATH"
}

# Секреты, которыми сервисы входят друг к другу. Никому, кроме compose, они не нужны,
# поэтому скрипт придумывает их сам. Заглушка из репозитория (dev-…) не годится.
ensure_service_secrets() {
  local name value
  for name in AUTH_SECRET_CORE AUTH_SECRET_BOT AUTH_SECRET_TRANSCRIPT TABLE_BRIDGE_TOKEN; do
    value="$(sed -n "s/^${name}=//p" .env | tail -1)"
    if [[ -z "$value" || "$value" == dev-* ]]; then
      log "Creating $name"
      sed -i "/^${name}=/d" .env
      [[ -z "$(tail -c1 .env)" ]] || echo >> .env
      echo "${name}=$(openssl rand -hex 32)" >> .env
    fi
  done
}

check_env_file() {
  [[ -f .env ]] || die ".env missing — copy from .env.example and fill in values"
  ensure_service_secrets

  # shellcheck disable=SC1091
  set -a
  source .env
  set +a

  local missing=()
  for var in POSTGRES_PASSWORD SECRET_KEY BOT_TOKEN RABBIT_URL RABBITMQ_DEFAULT_USER RABBITMQ_DEFAULT_PASS; do
    if [[ -z "${!var:-}" ]]; then
      missing+=("$var")
    fi
  done

  if ((${#missing[@]} > 0)); then
    die "Missing required .env variables: ${missing[*]}"
  fi
}

pull_master() {
  log "Fetching and checking out master"
  # Мёртвое соединение с GitHub обрывается за полминуты, а не висит.
  GIT_SSH_COMMAND="ssh -o ConnectTimeout=10 -o ServerAliveInterval=10 -o ServerAliveCountMax=3" \
    git fetch origin master

  if [[ -n "$(git status --porcelain)" ]]; then
    warn "Working tree has uncommitted changes — pull may fail"
  fi

  git checkout master
  git pull origin master --ff-only

  log "Current revision: $(git log -1 --oneline)"
}

build_and_deploy() {
  if ((NO_BUILD)); then
    log "Using the images already here (--no-build)"
  else
    step build "Сборка образов на проде"
    "${COMPOSE[@]}" build migrate core auth rules web-client telegram-bot mcp transcript
  fi

  step migrate "Миграции базы (migrate)"
  # migrate uses the Python image (rpgzona/app). --no-build keeps compose from compiling it again.
  "${COMPOSE[@]}" up -d --no-build --force-recreate --no-deps db
  "${COMPOSE[@]}" up --no-build --force-recreate --abort-on-container-exit migrate

  verify_migrate

  local services=(auth rules core web-client telegram-bot mcp transcript)
  if [[ "${CORE_PYTHON:-off}" == off ]]; then
    # Ядро на Go ведёт всё само. Старый app держит порт 6601 и сам не уйдёт: профиль его только не поднимает.
    log "Removing the Python core (CORE_PYTHON=off)"
    docker rm -f "${PROJECT_NAME}-app-1" >/dev/null 2>&1 || true
  else
    services+=(app)
  fi

  step up "Перезапуск сервисов: ${services[*]}"
  "${COMPOSE[@]}" up -d --no-build --force-recreate --remove-orphans "${services[@]}"

  step infra "База, Redis, RabbitMQ, бэкапы"
  "${COMPOSE[@]}" up -d --no-build db redis rabbitmq pg-backup

  step prune "Уборка старых образов"
  # Сборщик PDF до появления transcript: полтора гигабайта, которые больше никому не нужны.
  docker image rm rpgzona/app-report:latest >/dev/null 2>&1 || true
  docker image prune -f >/dev/null
}

verify_migrate() {
  if ! docker inspect "$MIGRATE_CONTAINER" >/dev/null 2>&1; then
    die "Migrate container '$MIGRATE_CONTAINER' not found"
  fi

  local status exit_code
  status="$(docker inspect -f '{{.State.Status}}' "$MIGRATE_CONTAINER")"
  exit_code="$(docker inspect -f '{{.State.ExitCode}}' "$MIGRATE_CONTAINER")"

  if [[ "$status" != "exited" ]] || [[ "$exit_code" != "0" ]]; then
    echo -e "${RED}=== migrate logs (last 40 lines) ===${NC}" >&2
    docker logs "$MIGRATE_CONTAINER" 2>&1 | tail -40 >&2 || true
    die "migrate failed (status=$status, exit=$exit_code)"
  fi

  if docker logs "$MIGRATE_CONTAINER" 2>&1 | grep -q "Running upgrade"; then
    log "New migrations were applied"
    docker logs "$MIGRATE_CONTAINER" 2>&1 | grep "Running upgrade" || true
  else
    log "Database schema already at head (no new migrations)"
  fi
}

wait_for_healthy() {
  local service="$1" attempts="${2:-30}" i
  for ((i = 1; i <= attempts; i++)); do
    if "${COMPOSE[@]}" ps "$service" 2>/dev/null | grep -q "(healthy)"; then
      return 0
    fi
    sleep 2
  done
  return 1
}

verify_runtime() {
  step verify "Проверка: здоровье сервисов и HTTP"
  # Ядро на Python поднимается только с профилем python (см. compose.prod.yml).
  if docker inspect "${PROJECT_NAME}-app-1" >/dev/null 2>&1; then
    log "Waiting for app healthcheck"
    wait_for_healthy app 45 || warn "app healthcheck not green yet — check logs"
  fi
  sleep 3

  local api_code web_code
  api_code="$(curl -s -o /dev/null -w '%{http_code}' http://localhost:6601/health || echo '000')"
  web_code="$(curl -s -o /dev/null -w '%{http_code}' http://localhost:6602/ || echo '000')"

  log "HTTP checks: API /health=$api_code, web=$web_code"
  if [[ "$api_code" != "200" ]] || [[ "$web_code" != "200" ]]; then
    warn "One or more endpoints did not return 200 — inspect: ${COMPOSE[*]} ps && ${COMPOSE[*]} logs core web-client"
  fi

  "${COMPOSE[@]}" ps
}

main() {
  require_cmd git
  require_cmd docker
  require_cmd curl
  require_cmd openssl

  local plan=()
  ((SKIP_PULL)) || plan+=(pull)
  ((NO_BUILD)) || plan+=(build)
  plan+=(migrate up infra prune verify)
  progress_init "$TIMES_FILE" "${plan[@]}"

  check_env_file

  if ((SKIP_PULL == 0)); then
    step pull "git pull"
    pull_master
  else
    log "Skipping git pull (--skip-pull)"
  fi

  build_and_deploy
  verify_runtime

  progress_finish
  log "Deploy finished"
}

main "$@"
