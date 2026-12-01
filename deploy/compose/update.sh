#!/usr/bin/env bash
# 一键更新：git pull + （可选）构建前端 + 重建/重启容器 + 健康检查。
# 用法：./update.sh [--external|--standard] [--no-pull] [--no-web] [--backup] [--no-build]
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"
cd "$SCRIPT_DIR"

usage() {
  cat <<'H'
用法：./update.sh [选项]

选项：
  --external         使用 docker-compose.external.yml
  --standard         使用 docker-compose.yml
  -f, --file FILE    指定 compose 文件
  --no-pull          不执行 git pull（只重建当前代码）
  --no-web           不构建/同步前端（适合已手工上传 web 的场景）
  --backup           更新前备份数据库与配置（调用 ./backup.sh）
  --no-build         跳过 docker build，只重建容器
  -h, --help         显示帮助

说明：容器内 web 是 bind mount，更新前端后必须让 web/index.html 存在（不是 web/dist）。
H
}

FORCE=""
NO_PULL=0
NO_WEB=0
DO_BACKUP=0
NO_BUILD=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --external) FORCE="external"; shift ;;
    --standard) FORCE="standard"; shift ;;
    -f|--file) COMPOSE_FILE="${2:?缺少文件路径}"; shift 2 ;;
    --no-pull) NO_PULL=1; shift ;;
    --no-web) NO_WEB=1; shift ;;
    --backup) DO_BACKUP=1; shift ;;
    --no-build) NO_BUILD=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) die "未知参数：$1（--help 查看用法）" ;;
  esac
done

require_docker
detect_compose "$FORCE"

if [[ "$DO_BACKUP" == "1" ]]; then
  "$SCRIPT_DIR/backup.sh"
fi

if [[ "$NO_PULL" == "0" ]]; then
  if git -C "$REPO_ROOT" rev-parse --git-dir >/dev/null 2>&1; then
    info "拉取最新代码：$REPO_ROOT"
    if ! git -C "$REPO_ROOT" pull --ff-only; then
      die "git pull 失败。请先处理本地改动/冲突（git -C '$REPO_ROOT' status），或加 --no-pull。"
    fi
  else
    warn "不是 git 仓库，跳过 git pull"
  fi
fi

if [[ "$NO_WEB" == "0" ]]; then
  VUE_DIR="$REPO_ROOT/../cc-team-vue"
  if command -v pnpm >/dev/null 2>&1 && [[ -f "$VUE_DIR/package.json" ]]; then
    info "构建前端：$VUE_DIR"
    (cd "$VUE_DIR" && pnpm install --frozen-lockfile && pnpm build)
    if [[ -f "$VUE_DIR/dist/index.html" ]]; then
      info "同步前端到 $REPO_ROOT/web"
      mkdir -p "$REPO_ROOT/web"
      cp -R "$VUE_DIR/dist"/. "$REPO_ROOT/web"/
      rm -rf "$REPO_ROOT/web/dist"
    else
      die "前端构建完成但没有 $VUE_DIR/dist/index.html"
    fi
  elif [[ -f "$REPO_ROOT/web/index.html" ]]; then
    warn "未找到 pnpm 或前端源码，沿用现有 web/ 静态文件"
  else
    die "前端未就绪：请安装 pnpm 或在本地 build 后把 dist 内容上传到 web/（不是 web/dist）"
  fi
fi

if [[ ! -f "$REPO_ROOT/web/index.html" ]]; then
  die "web/index.html 不存在，容器会返回 spa_unavailable。请先同步前端或去掉 --no-web。"
fi

info "重建并强制重建容器"
if [[ "$NO_BUILD" == "0" ]]; then
  compose up -d --build --force-recreate
else
  compose up -d --force-recreate
fi
wait_healthy 120

echo
ok "更新完成（新容器已启动）"
echo "  版本提交: $(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
echo "  状态    : ./status.sh"
echo "  日志    : ./logs.sh"
