#!/usr/bin/env bash
# 一键首次部署 / 重新部署（构建 + 启动 + 健康检查）。
# 用法：./deploy.sh [--external|--standard] [--web-dir DIR] [--skip-web] [--no-build] [--no-wait]
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"
cd "$SCRIPT_DIR"

usage() {
  cat <<'H'
用法：./deploy.sh [选项]

选项：
  --external          使用 docker-compose.external.yml（已有外部 PG/Redis）
  --standard          使用 docker-compose.yml（自带 PG18 + Redis）
  -f, --file FILE     指定 compose 文件
  --web-dir DIR       前端 dist 目录（默认依次尝试 ../cc-team-vue/dist、../../cc-team-vue/dist、../web、web）
  --skip-web          不检查/构建前端（适合镜像里已包含 web 的场景）
  --no-build          跳过 docker build（直接用现有镜像）
  --no-wait           不等待 /readyz
  -h, --help          显示帮助

环境变量：
  CC_PORT             宿主机端口（默认读取 .env 的 CC_PORT，否则 6789）
  COMPOSE_FILE        指定 compose 文件（优先级最高）
H
}

FORCE=""
WEB_DIR=""
SKIP_WEB=0
NO_BUILD=0
NO_WAIT=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --external) FORCE="external"; shift ;;
    --standard) FORCE="standard"; shift ;;
    -f|--file) COMPOSE_FILE="${2:?缺少文件路径}"; shift 2 ;;
    --web-dir) WEB_DIR="${2:?缺少目录}"; shift 2 ;;
    --skip-web) SKIP_WEB=1; shift ;;
    --no-build) NO_BUILD=1; shift ;;
    --no-wait) NO_WAIT=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "未知参数：$1（--help 查看用法）" ;;
  esac
done

require_docker
detect_compose "$FORCE"

if [[ ! -f .env ]]; then
  if [[ "$COMPOSE_PRIMARY" == "docker-compose.external.yml" ]]; then
    cp .env.external.example .env
    warn "已从 .env.external.example 创建 .env，请先填写 CC_DB_DSN 后重新执行。"
    exit 1
  fi
  cp .env.example .env
  warn "已从 .env.example 创建 .env，请修改 POSTGRES_PASSWORD / CC_ADMIN_PASSWORD 后重新执行。"
  exit 1
fi
chmod 600 .env || true

if [[ "$COMPOSE_PRIMARY" == "docker-compose.external.yml" ]]; then
  [[ -n "$(env_get CC_DB_DSN)" ]] || die "external compose 需要 .env 中的 CC_DB_DSN"
fi

# 前端：web/index.html 是运行时静态目录，不是 web/dist/index.html。
if [[ "$SKIP_WEB" == "0" ]]; then
  if [[ -z "$WEB_DIR" ]]; then
    for cand in ../cc-team-vue/dist ../../cc-team-vue/dist ../web web; do
      if [[ -f "$cand/index.html" ]]; then WEB_DIR="$cand"; break; fi
    done
  fi
  if [[ "$SKIP_WEB" == "1" ]]; then
    [[ -f "$REPO_ROOT/web/index.html" ]] || warn "已跳过前端，但 web/index.html 不存在，容器首页会返回 503"
  elif [[ -n "$WEB_DIR" ]]; then
    [[ -f "$WEB_DIR/index.html" ]] || die "$WEB_DIR 下没有 index.html"
    src_abs="$(cd "$WEB_DIR" && pwd)"
    dst_abs="$(cd "$REPO_ROOT" && pwd)/web"
    if [[ "$src_abs" != "$dst_abs" ]]; then
      info "同步前端：$WEB_DIR -> $REPO_ROOT/web"
      mkdir -p "$REPO_ROOT/web"
      cp -R "$WEB_DIR"/. "$REPO_ROOT/web"/
    else
      info "前端目录已是 $REPO_ROOT/web，跳过复制"
    fi
    rm -rf "$REPO_ROOT/web/dist"
    ok "前端已同步（$(find "$REPO_ROOT/web" -maxdepth 1 -type f | wc -l | tr -d ' ') 个顶层文件）"
  elif command -v pnpm >/dev/null 2>&1 && [[ -f "$REPO_ROOT/../cc-team-vue/package.json" ]]; then
    info "未找到 dist，尝试构建 ../cc-team-vue"
    (cd "$REPO_ROOT/../cc-team-vue" && pnpm install --frozen-lockfile && pnpm build)
    cp -R "$REPO_ROOT/../cc-team-vue/dist"/. "$REPO_ROOT/web"/
    rm -rf "$REPO_ROOT/web/dist"
  else
    die "未找到前端产物：请先执行 pnpm build，把 dist 内容放到 $REPO_ROOT/web/（不是 web/dist），或用 --web-dir 指定。"
  fi
fi

# 配置目录：compose 中若挂载了 ./config，容器需要可写。
if grep -v '^[[:space:]]*#' "$COMPOSE_PRIMARY" | grep -q '/etc/cc-team'; then
  mkdir -p config
  if [[ "$(id -u)" == "0" ]]; then chown -R 100:100 config 2>/dev/null || true; fi
  info "配置目录：$SCRIPT_DIR/config -> /etc/cc-team"
fi

info "校验 compose 配置"
compose config -q

if [[ "$NO_BUILD" == "0" ]]; then
  info "构建并启动（可能需要几分钟，首次会拉取镜像/依赖）"
  compose up -d --build
else
  info "跳过构建，直接启动"
  compose up -d
fi

if [[ "$NO_WAIT" == "0" ]]; then
  wait_healthy 120
fi

echo
ok "部署完成"
echo "  compose : ${COMPOSE_ARGS[*]}"
echo "  地址    : http://127.0.0.1:$(app_port)"
echo "  状态    : ./status.sh"
echo "  日志    : ./logs.sh"
echo "  更新    : ./update.sh"
