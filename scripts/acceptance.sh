#!/usr/bin/env bash
# CC Team 最终验收：一条命令跑完关键质量门禁，并把结果写进 docs/ACCEPTANCE.md。
#
# 用法：
#   ./scripts/acceptance.sh                 # 全部（含 PG 与带宽）
#   SKIP_PG=1 ./scripts/acceptance.sh       # 跳过 PostgreSQL
#   SKIP_E2E=1 SKIP_BANDWIDTH=1 ./scripts/acceptance.sh   # 只跑单元测试/构建
#
# 退出码：任一步骤失败返回 1；被跳过的步骤标注 SKIPPED，不算失败。
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

OUT="$ROOT/docs/ACCEPTANCE.md"
TMP="$(mktemp -d)"
TAG="$(date +%Y-%m-%dT%H:%M:%S%z)"
FAILED=0
declare -a ROWS

record() { # record <name> <status> <detail>
  ROWS+=("| $1 | $2 | $3 |")
  if [[ "$2" == "FAIL" ]]; then FAILED=1; fi
}

step() { # step <name> <cmd...>
  local name="$1"; shift
  echo "▶ $name"
  if "$@" >"$TMP/step.log" 2>&1; then
    local detail
    detail="$(tail -n 1 "$TMP/step.log" | tr -d '|' | cut -c1-120)"
    record "$name" "PASS" "${detail:-ok}"
    echo "  PASS"
  else
    local detail
    detail="$(grep -E 'FAIL|Error|error|panic' "$TMP/step.log" | head -n 2 | tr '\n' ' ' | tr -d '|' | cut -c1-160)"
    record "$name" "FAIL" "${detail:-见控制台}"
    echo "  FAIL"
    sed -n '1,40p' "$TMP/step.log" | sed 's/^/    /'
  fi
}

skip() { # skip <name> <reason>
  record "$1" "SKIPPED" "$2"
  echo "⏭ $1（$2）"
}

# ── 1. 代码质量与单元测试 ────────────────────────────────────────────────
unformatted="$(gofmt -l internal cmd migrations 2>/dev/null | tr '\n' ' ')"
if [[ -z "${unformatted// /}" ]]; then
  record "gofmt" "PASS" "所有 Go 文件已格式化"
else
  record "gofmt" "FAIL" "未格式化：$unformatted"
  FAILED=1
fi
step "go vet" go vet ./...
step "go test ./..." go test ./... -count=1
if [[ -d "$ROOT/../cc-team-vue/node_modules" ]]; then
  FRONTEND="$ROOT/../cc-team-vue"
  step "前端 typecheck" bash -c "cd '$FRONTEND' && pnpm typecheck"
  step "前端单元测试" bash -c "cd '$FRONTEND' && pnpm test"
  step "前端构建" bash -c "cd '$FRONTEND' && pnpm build"
else
  skip "前端 typecheck/test/build" "未找到 cc-team-vue/node_modules"
fi

# ── 2. 回放与多库 ────────────────────────────────────────────────────────
step "golden 回放" go test ./internal/golden -count=1
if [[ "${SKIP_E2E:-0}" == "1" ]]; then
  skip "e2e（SQLite）" "SKIP_E2E=1"
else
  step "e2e（SQLite）" bash -c "'$ROOT/scripts/e2e.sh' --no-build"
fi
if [[ "${SKIP_PG:-0}" == "1" ]]; then
  skip "e2e（PostgreSQL 18）" "SKIP_PG=1"
else
  step "e2e（PostgreSQL 18）" bash -c "'$ROOT/scripts/e2e.sh' --no-build --postgres"
fi

# ── 3. 出网带宽 ──────────────────────────────────────────────────────────
if [[ "${SKIP_BANDWIDTH:-0}" == "1" ]]; then
  skip "出网带宽对比" "SKIP_BANDWIDTH=1"
else
  if bash "$ROOT/scripts/bandwidth-test.sh" -n 60 -c 6 >"$TMP/bw.log" 2>&1; then
    summary="$(grep -E 'gzip=(true|false)|bytes|rps' "$TMP/bw.log" | tail -n 3 | tr '\n' ' ' | tr -d '|' | cut -c1-200)"
    record "出网带宽对比（JSON+SSE）" "PASS" "${summary:-见 docs/PERFORMANCE.md}"
  else
    record "出网带宽对比" "FAIL" "见 docs/PERFORMANCE.md；脚本输出：$(tail -n 3 "$TMP/bw.log" | tr '\n' ' ' | tr -d '|' | cut -c1-160)"
    FAILED=1
  fi
fi

# ── 4. 报告 ──────────────────────────────────────────────────────────────
{
  echo "# 最终验收记录"
  echo
  echo "> 生成时间：$TAG ｜ 主机：$(uname -srm) ｜ 失败步骤数：**$FAILED**"
  echo ">"
  echo "> 由 \`scripts/acceptance.sh\` 自动生成；修改代码后重跑即可刷新区间。"
  echo
  echo "| 检查项 | 状态 | 说明 |"
  echo "| --- | --- | --- |"
  for row in "${ROWS[@]}"; do echo "$row"; done
  echo
  echo "## 人工/环境验证（脚本不覆盖）"
  echo
  echo "- 真实公网上游计费联调（需要真实 Key 与额度）；"
  echo "- 真实 Kubernetes 集群安装（Helm chart 只做了 lint + render + 本地二进制启动验证）；"
  echo "- 多实例长稳/soak 与对象存储（S3/MinIO）真实桶验证见 docs/VALIDATION.md。"
  echo
  echo "## 复现"
  echo
  echo '```bash'
  echo "./scripts/acceptance.sh            # 全部"
  echo "SKIP_PG=1 ./scripts/acceptance.sh  # 跳过 PG"
  echo '```'
} > "$OUT"

rm -rf "$TMP"
echo
echo "验收结果已写入 $OUT"
if [[ "$FAILED" -ne 0 ]]; then
  echo "❌ 存在失败步骤，请查看 $OUT"
  exit 1
fi
echo "✅ 所有关键门禁通过"
