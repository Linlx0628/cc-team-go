#!/usr/bin/env bash
# 备份 PostgreSQL 数据库 + config 配置 + .env。
# 用法：./backup.sh [--out DIR] [--keep N] [--external|--standard]
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"
cd "$SCRIPT_DIR"

FORCE=""; OUT="$SCRIPT_DIR/backups"; KEEP=14
while [[ $# -gt 0 ]]; do
  case "$1" in
    --external) FORCE="external"; shift ;;
    --standard) FORCE="standard"; shift ;;
    -f|--file) COMPOSE_FILE="${2:?缺少文件路径}"; shift 2 ;;
    --out) OUT="${2:?缺少目录}"; shift 2 ;;
    --keep) KEEP="${2:-14}"; shift 2 ;;
    -h|--help) echo "用法：./backup.sh [--out DIR] [--keep N] [--external|--standard]"; exit 0 ;;
    *) die "未知参数：$1" ;;
  esac
done

require_docker
detect_compose "$FORCE"
TS="$(date +%Y%m%d-%H%M%S)"
DEST="$OUT/$TS"
mkdir -p "$DEST"
chmod 700 "$OUT" "$DEST"

echo "[1/3] 数据库"
if [[ "$COMPOSE_PRIMARY" == "docker-compose.yml" ]]; then
  if compose ps --format '{{.Service}}' | grep -qx postgres; then
    compose exec -T postgres sh -c 'pg_dump -U "$POSTGRES_USER" -d "$POSTGRES_DB" -Fc' > "$DEST/postgres.dump"
    chmod 600 "$DEST/postgres.dump"
    ok "PostgreSQL -> $DEST/postgres.dump"
  else
    warn "postgres 容器未运行，跳过数据库备份"
  fi
else
  DSN="$(env_get CC_DB_DSN)"
  if [[ -z "$DSN" ]]; then
    warn "未配置 CC_DB_DSN，跳过数据库备份"
  else
    DOCKER_ARGS=(--rm --add-host=host.docker.internal:host-gateway)
    NET="$(env_get DB_DOCKER_NETWORK)"
    if [[ -n "$NET" ]]; then DOCKER_ARGS+=(--network "$NET"); fi
    if docker run "${DOCKER_ARGS[@]}" postgres:18-alpine \
        pg_dump "$DSN" -Fc > "$DEST/postgres.dump"; then
      chmod 600 "$DEST/postgres.dump"
      ok "PostgreSQL -> $DEST/postgres.dump"
    else
      rm -f "$DEST/postgres.dump"
      warn "pg_dump 失败：请检查 DSN 可达性或手动备份"
    fi
  fi
fi

echo "[2/3] 配置"
if [[ -d config ]]; then
  tar -czf "$DEST/config.tgz" -C "$SCRIPT_DIR" config
  chmod 600 "$DEST/config.tgz"
  ok "config/ -> $DEST/config.tgz"
else
  warn "没有 config/ 目录（可能使用 env-only 配置）"
fi

echo "[3/3] .env 与版本"
if [[ -f .env ]]; then cp -p .env "$DEST/env.backup"; chmod 600 "$DEST/env.backup"; fi
{
  echo "compose: ${COMPOSE_ARGS[*]}"
  echo "commit: $(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
  echo "time: $(date '+%Y-%m-%d %H:%M:%S %z')"
  compose ps 2>/dev/null || true
} > "$DEST/meta.txt"

# 只保留最近 N 份
mapfile -t olds < <(find "$OUT" -mindepth 1 -maxdepth 1 -type d -name '20*' | sort -r | tail -n +$((KEEP+1)))
for d in "${olds[@]:-}"; do [[ -n "$d" ]] && rm -rf "$d"; done

echo
ok "备份完成：$DEST"
du -sh "$DEST" 2>/dev/null || true
