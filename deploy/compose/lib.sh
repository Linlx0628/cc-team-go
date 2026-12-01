#!/usr/bin/env bash
# Shared helpers for the one-click compose scripts.
# shellcheck shell=bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

if [[ -t 1 ]]; then
  C_RESET=$'\033[0m'; C_GREEN=$'\033[32m'; C_YELLOW=$'\033[33m'; C_RED=$'\033[31m'; C_DIM=$'\033[2m'
else
  C_RESET=''; C_GREEN=''; C_YELLOW=''; C_RED=''; C_DIM=''
fi

info()  { printf '%s[%s]%s %s\n' "$C_DIM" "$(date '+%H:%M:%S')" "$C_RESET" "$*"; }
ok()    { printf '%s✔%s %s\n' "$C_GREEN" "$C_RESET" "$*"; }
warn()  { printf '%s!%s %s\n' "$C_YELLOW" "$C_RESET" "$*"; }
die()   { printf '%s✘%s %s\n' "$C_RED" "$C_RESET" "$*" >&2; exit 1; }

COMPOSE_PRIMARY=""
COMPOSE_OVERLAY=""
COMPOSE_ARGS=()

require_docker() {
  command -v docker >/dev/null 2>&1 || die "未找到 docker，请先安装 Docker Engine。"
  docker info >/dev/null 2>&1 || die "Docker daemon 不可用（docker info 失败），请先启动 docker。"
  docker compose version >/dev/null 2>&1 || die "需要 Docker Compose v2（docker compose），请升级 docker。"
}

# Detect the compose file in use. Order:
#   COMPOSE_FILE env -> --external/--standard flag -> .env + external file -> standard file.
detect_compose() {
  local force="${1:-}"
  if [[ -n "${COMPOSE_FILE:-}" ]]; then
    [[ -f "$COMPOSE_FILE" ]] || die "COMPOSE_FILE=$COMPOSE_FILE 不存在"
    COMPOSE_PRIMARY="$COMPOSE_FILE"
  elif [[ "$force" == "external" ]]; then
    [[ -f docker-compose.external.yml ]] || die "缺少 docker-compose.external.yml"
    COMPOSE_PRIMARY="docker-compose.external.yml"
  elif [[ "$force" == "standard" ]]; then
    [[ -f docker-compose.yml ]] || die "缺少 docker-compose.yml"
    COMPOSE_PRIMARY="docker-compose.yml"
  elif [[ -f .env ]] && grep -Eq '^[[:space:]]*CC_DB_DSN=' .env && [[ -f docker-compose.external.yml ]]; then
    COMPOSE_PRIMARY="docker-compose.external.yml"
  elif [[ -f docker-compose.yml ]]; then
    COMPOSE_PRIMARY="docker-compose.yml"
  else
    die "当前目录没有可用的 compose 文件（docker-compose.yml / docker-compose.external.yml）"
  fi

  COMPOSE_ARGS=(-f "$COMPOSE_PRIMARY")
  # Optional overlay: same-host PG inside another docker network (1Panel, etc).
  if [[ "$COMPOSE_PRIMARY" == "docker-compose.external.yml" ]] && [[ -f docker-compose.same-host-db.yml ]] && grep -Eq '^[[:space:]]*DB_DOCKER_NETWORK=' .env 2>/dev/null; then
    COMPOSE_OVERLAY="docker-compose.same-host-db.yml"
    COMPOSE_ARGS+=(-f "$COMPOSE_OVERLAY")
  fi
  info "compose: ${COMPOSE_ARGS[*]}"
}

compose() {
  docker compose "${COMPOSE_ARGS[@]}" "$@"
}

env_get() {
  local key="$1" def="${2:-}"
  local value=""
  if [[ -f .env ]]; then
    value="$(grep -E "^[[:space:]]*${key}=" .env | tail -1 | cut -d= -f2- || true)"
    value="${value%\"}"; value="${value#\"}"; value="${value%\'}"; value="${value#\'}"
  fi
  printf '%s' "${value:-$def}"
}

app_port() {
  env_get CC_PORT "${1:-6789}"
}

wait_healthy() {
  local timeout="${1:-90}" port base i
  port="$(app_port)"
  base="http://127.0.0.1:${port}"
  info "等待应用就绪：${base}/readyz（最多 ${timeout}s）"
  for ((i=1; i<=timeout; i++)); do
    if curl -fsS --max-time 2 "${base}/readyz" >/dev/null 2>&1; then
      ok "应用已就绪：${base}"
      return 0
    fi
    sleep 1
  done
  warn "等待超时，最近 60 行日志："
  compose logs --tail=60 cc-team || true
  return 1
}

check_web_assets() {
  local web_dir="$1"
  [[ -f "$web_dir/index.html" ]] && return 0
  return 1
}

print_help_common() {
  cat <<'H'
通用参数：
  -h, --help       显示帮助
  -f, --file FILE  指定 compose 文件
  --external       使用 docker-compose.external.yml
  --standard       使用 docker-compose.yml
H
}
