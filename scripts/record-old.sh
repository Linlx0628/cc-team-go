#!/usr/bin/env bash
# scripts/record-old.sh —— 录制旧 Node 版网关行为，生成 testdata/golden/*.ndjson
#
# 安全说明：旧版 server.mjs 会读写自身所在目录的 config.json / data.db，
# 因此本脚本**只**操作 /tmp/oldrec 副本，绝不在 token-monitor 仓库目录启动旧服务。
#
# 用法： scripts/record-old.sh
# 环境变量：
#   OLD_SRC      旧版 checkout 路径（默认从脚本位置推导：<repo>/refactor-plan/staging/golden/scripts → repo）
#   OLD_REC_DIR  录制副本目录（默认 /tmp/oldrec）
#   MOCK_PORT    mock upstream 端口（默认 7002，需与 recorder/cases.mjs 一致）
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PARENT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"

# 支持两种落位：
#  A. staging 布局 <token-monitor>/refactor-plan/staging/golden/{scripts,recorder,testdata}
#  B. 仓库布局   <cc-team-go>/{scripts,scripts/record,testdata/golden,internal/golden}
RECORDER_DIR=""
for candidate in "${PARENT_DIR}/recorder" "${SCRIPT_DIR}/record" "${PARENT_DIR}/scripts/record"; do
  if [[ -f "${candidate}/record.mjs" ]]; then
    RECORDER_DIR="$(cd "${candidate}" && pwd)"
    break
  fi
done
if [[ -z "${RECORDER_DIR}" ]]; then
  echo "错误: 未找到 recorder/record.mjs（staging 布局在 golden/recorder，仓库布局在 scripts/record）" >&2
  exit 1
fi

OUT_DIR="${OUT_DIR:-${PARENT_DIR}/testdata/golden}"

if [[ -n "${OLD_SRC:-}" ]]; then
  :
elif [[ -f "${PARENT_DIR}/../../../server.mjs" ]]; then
  OLD_SRC="$(cd "${PARENT_DIR}/../../.." && pwd)"
elif [[ -f "${PARENT_DIR}/../token-monitor/server.mjs" ]]; then
  OLD_SRC="$(cd "${PARENT_DIR}/../token-monitor" && pwd)"
elif [[ -f "${PARENT_DIR}/../../token-monitor/server.mjs" ]]; then
  OLD_SRC="$(cd "${PARENT_DIR}/../../token-monitor" && pwd)"
else
  OLD_SRC="$(cd "${PARENT_DIR}/../../.." && pwd)"
fi
REC_DIR="${OLD_REC_DIR:-/tmp/oldrec}"
MOCK_PORT="${MOCK_PORT:-7002}"

if [[ ! -f "${OLD_SRC}/server.mjs" ]]; then
  echo "错误: 未找到 ${OLD_SRC}/server.mjs（用 OLD_SRC 指定旧版仓库根）" >&2
  exit 1
fi
if [[ ! -d "${OLD_SRC}/node_modules" ]]; then
  echo "错误: ${OLD_SRC}/node_modules 不存在（旧版依赖未安装）" >&2
  exit 1
fi

MOCK_PID=""
cleanup() {
  if [[ -n "${MOCK_PID}" ]] && kill -0 "${MOCK_PID}" 2>/dev/null; then
    kill "${MOCK_PID}" 2>/dev/null || true
    wait "${MOCK_PID}" 2>/dev/null || true
  fi
  # 录制副本里的 data.db 可能残留，清掉避免下次误用
  rm -f "${REC_DIR}/data.db" "${REC_DIR}/data.db-wal" "${REC_DIR}/data.db-shm" 2>/dev/null || true
}
trap cleanup EXIT INT TERM

echo "[record-old] 准备录制副本: ${REC_DIR}（源: ${OLD_SRC}）"
rm -rf "${REC_DIR}"
mkdir -p "${REC_DIR}"
cp "${OLD_SRC}/server.mjs" "${OLD_SRC}/production.mjs" "${OLD_SRC}/package.json" "${REC_DIR}/"
cp -R "${OLD_SRC}/lib" "${REC_DIR}/lib"
cp -R "${OLD_SRC}/public" "${REC_DIR}/public"
ln -s "${OLD_SRC}/node_modules" "${REC_DIR}/node_modules"

if [[ -n "$(command -v lsof || true)" ]]; then
  for port in 7001 "${MOCK_PORT}"; do
    if lsof -nP -iTCP:"${port}" -sTCP:LISTEN >/dev/null 2>&1; then
      echo "错误: 端口 ${port} 已被占用，请先释放" >&2
      exit 1
    fi
  done
fi

echo "[record-old] 启动 mock upstream :${MOCK_PORT}"
node "${RECORDER_DIR}/mock-upstream.mjs" &
MOCK_PID=$!
for _ in $(seq 1 50); do
  if curl -sf --max-time 1 "http://127.0.0.1:${MOCK_PORT}/__captured" >/dev/null 2>&1; then
    break
  fi
  sleep 0.1
done
if ! curl -sf --max-time 1 "http://127.0.0.1:${MOCK_PORT}/__captured" >/dev/null 2>&1; then
  echo "错误: mock upstream 启动失败（:${MOCK_PORT}）" >&2
  exit 1
fi

mkdir -p "${OUT_DIR}"
node "${RECORDER_DIR}/record.mjs" "${OUT_DIR}"

echo "[record-old] 完成，生成文件:"
ls -l "${OUT_DIR}"/*.ndjson

echo "[record-old] 校验：每个 NDJSON 行数 / 体积"
for f in "${OUT_DIR}"/*.ndjson; do
  printf '  %-44s %6s 行  %8s bytes\n' "$(basename "${f}")" "$(wc -l < "${f}")" "$(stat -c %s "${f}" 2>/dev/null || stat -f %z "${f}")"
done
