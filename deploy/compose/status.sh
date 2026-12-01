#!/usr/bin/env bash
# 查看容器、健康检查、端口、磁盘与最近错误。
# 用法：./status.sh [--external|--standard] [--lines N]
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"
cd "$SCRIPT_DIR"

FORCE=""; LINES=40
while [[ $# -gt 0 ]]; do
  case "$1" in
    --external) FORCE="external"; shift ;;
    --standard) FORCE="standard"; shift ;;
    -f|--file) COMPOSE_FILE="${2:?缺少文件路径}"; shift 2 ;;
    --lines) LINES="${2:-40}"; shift 2 ;;
    -h|--help) echo "用法：./status.sh [--external|--standard] [--lines N]"; exit 0 ;;
    *) die "未知参数：$1" ;;
  esac
done

require_docker
detect_compose "$FORCE"
PORT="$(app_port)"
BASE="http://127.0.0.1:${PORT}"

echo "== 容器 =="
compose ps || true
echo
echo "== 健康 =="
health_ok=0
if curl -fsS --max-time 3 "${BASE}/health" 2>/dev/null; then health_ok=1; else echo "  /health     ✘ 不可达"; fi
echo
if curl -fsS --max-time 3 "${BASE}/readyz" 2>/dev/null; then echo; else echo "  /readyz     ✘ 未就绪"; health_ok=0; fi
echo
echo "== 页面 =="
code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "${BASE}/" || true)"
echo "  GET /        HTTP ${code}"
if [[ "$code" != "200" ]]; then
  warn "首页不是 200：多半是 web/index.html 不存在（值 503 spa_unavailable）"
fi
echo
echo "== 资源 =="
docker stats --no-stream --format '  {{.Name}}\tCPU {{.CPUPerc}}\tMEM {{.MemUsage}}' 2>/dev/null || true
echo
echo "== 磁盘 =="
df -h "$SCRIPT_DIR" | tail -1 | sed 's/^/  /'
echo
echo "== 最近错误（${LINES} 行内）=="
if compose logs --tail="$LINES" cc-team 2>/dev/null | grep -Ei 'error|fatal|panic|failed' | tail -10; then :; else echo "  未发现明显错误"; fi

if [[ "$health_ok" != "1" ]]; then exit 1; fi
