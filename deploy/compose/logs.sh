#!/usr/bin/env bash
# 跟踪应用日志。
# 用法：./logs.sh [-n 200] [--no-follow] [--errors] [--external|--standard]
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib.sh
source "$SCRIPT_DIR/lib.sh"
cd "$SCRIPT_DIR"

FORCE=""; LINES=200; FOLLOW=1; ERRORS_ONLY=0
while [[ $# -gt 0 ]]; do
  case "$1" in
    --external) FORCE="external"; shift ;;
    --standard) FORCE="standard"; shift ;;
    -f|--file) COMPOSE_FILE="${2:?缺少文件路径}"; shift 2 ;;
    -n|--lines) LINES="${2:-200}"; shift 2 ;;
    --no-follow) FOLLOW=0; shift ;;
    --errors) ERRORS_ONLY=1; shift ;;
    -h|--help) echo "用法：./logs.sh [-n 200] [--no-follow] [--errors] [--external|--standard]"; exit 0 ;;
    *) die "未知参数：$1" ;;
  esac
done

require_docker
detect_compose "$FORCE"
if [[ "$FOLLOW" == "1" ]]; then
  if [[ "$ERRORS_ONLY" == "1" ]]; then
    compose logs -f --tail="$LINES" cc-team 2>&1 | grep -Ei --line-buffered 'error|fatal|panic|failed' || true
  else
    compose logs -f --tail="$LINES" cc-team
  fi
else
  if [[ "$ERRORS_ONLY" == "1" ]]; then
    compose logs --tail="$LINES" cc-team 2>&1 | grep -Ei 'error|fatal|panic|failed' || true
  else
    compose logs --tail="$LINES" cc-team
  fi
fi
