// Code generated from the legacy Node.js installer templates; do not
// hand-edit. The bodies below are the exact output of
// lib/claude-setup-script.mjs and lib/codex-setup-script.mjs after JS template
// evaluation, with the member-specific parts replaced by __CC_*__ tokens.
// They are kept as Go raw strings so that shell `$`, backticks and `\\n`
// sequences survive verbatim. scripts_test.go pins them byte-for-byte against
// testdata/*.txt.

package setup

const claudeSHTemplate = `#!/bin/sh
# CC-Team Claude Code 一键接入 — 成员: __CC_USERNAME__
# 幂等脚本：可重复执行；只管理 env 里的 ANTHROPIC_BASE_URL / ANTHROPIC_AUTH_TOKEN 两个键
set -e
CLAUDE_DIR="${CLAUDE_CONFIG_DIR:-$HOME/.claude}"
SETTINGS="$CLAUDE_DIR/settings.json"
TS="$(date +%Y%m%d%H%M%S)"
URL_VALUE="__CC_BASE__"
KEY_VALUE="__CC_KEY__"

# settings.json 是 JSON，不是行结构：用 sed/awk 硬切，遇到字符串里含 } 或转义引号就会切错，
# 而且是**静默**切错 —— 成员的 permissions/hooks 被弄坏且没有任何提示。所以必须有一个真解析器。
# 探测顺序按「Claude Code 用户机器上的实际装机率」：node（npm 装法自带运行时）→ python3
# （macOS 12.3 起只剩 CLT 桩，没装 Xcode 命令行工具时不可用）→ jq（默认谁都不装，但装了它的
# 机器通常也没有 node）。刻意**不列裸 python**：python2 的 open(...,encoding=) 直接报错，
# 把它算作「有解析器」等于制造一次静默失败。
JSON_TOOL=""
for t in node python3 jq; do
  if command -v "$t" > /dev/null 2>&1; then JSON_TOOL="$t"; break; fi
done

# 合并：读原文件 → 只改 env 里的两个键 → 写出新文件，同时把原值记进报告文件供稍后提示。
json_merge() {   # json_merge <原文件> <输出文件> <报告文件>；读环境变量 CCDEV_URL / CCDEV_KEY
  case "$JSON_TOOL" in
    node)
      CCDEV_URL="$URL_VALUE" CCDEV_KEY="$KEY_VALUE" node -e '
        var fs=require("fs"),src=process.argv[1],dst=process.argv[2],rep=process.argv[3];
        var txt="";try{txt=fs.readFileSync(src,"utf8")}catch(e){}
        var d=txt.trim()?JSON.parse(txt):{};
        if(typeof d!=="object"||d===null||Array.isArray(d))throw new Error("settings.json 顶层不是对象");
        var env=(d.env&&typeof d.env==="object"&&!Array.isArray(d.env))?d.env:{};
        fs.writeFileSync(rep,"PREV_BASE_URL="+(env.ANTHROPIC_BASE_URL||"")+"\nPREV_KEY="+(env.ANTHROPIC_AUTH_TOKEN||env.ANTHROPIC_API_KEY||""));
        env.ANTHROPIC_BASE_URL=process.env.CCDEV_URL;
        env.ANTHROPIC_AUTH_TOKEN=process.env.CCDEV_KEY;
        d.env=env;
        fs.writeFileSync(dst,JSON.stringify(d,null,2)+"\n");
      ' "$1" "$2" "$3" ;;
    python3)
      CCDEV_URL="$URL_VALUE" CCDEV_KEY="$KEY_VALUE" python3 -c '
import json,os,sys
src,dst,rep=sys.argv[1],sys.argv[2],sys.argv[3]
txt=""
if os.path.exists(src):
    f=open(src,encoding="utf-8"); txt=f.read(); f.close()
d=json.loads(txt) if txt.strip() else {}
if not isinstance(d,dict): raise SystemExit("settings.json 顶层不是对象")
env=d.get("env") if isinstance(d.get("env"),dict) else {}
g=open(rep,"w",encoding="utf-8")
g.write("PREV_BASE_URL="+(env.get("ANTHROPIC_BASE_URL") or "")+"\nPREV_KEY="+(env.get("ANTHROPIC_AUTH_TOKEN") or env.get("ANTHROPIC_API_KEY") or ""))
g.close()
env["ANTHROPIC_BASE_URL"]=os.environ["CCDEV_URL"]
env["ANTHROPIC_AUTH_TOKEN"]=os.environ["CCDEV_KEY"]
d["env"]=env
g=open(dst,"w",encoding="utf-8"); g.write(json.dumps(d,indent=2,ensure_ascii=False)+"\n"); g.close()
' "$1" "$2" "$3" ;;
    jq)
      # jq 分支不做类型纠正：.env 存在但不是对象时这里的 + 会直接报错，落到 rollback
      # （文件未动）。宁可失败也不猜成员的结构。
      jq -r '"PREV_BASE_URL=" + (.env.ANTHROPIC_BASE_URL // "") + "\nPREV_KEY=" + (.env.ANTHROPIC_AUTH_TOKEN // .env.ANTHROPIC_API_KEY // "")' "$1" > "$3"
      jq --arg u "$URL_VALUE" --arg t "$KEY_VALUE" '.env = ((.env // {}) + {ANTHROPIC_BASE_URL:$u, ANTHROPIC_AUTH_TOKEN:$t})' "$1" > "$2" ;;
  esac
}
# 校验必须真解析一次；grep 通过不代表是合法 JSON（"ANTHROPIC_AUTH_TOKEN" 这个字符串
# 完全可能出现在一个被截断的文件里）。
json_ok() {
  case "$JSON_TOOL" in
    node) node -e 'JSON.parse(require("fs").readFileSync(process.argv[1],"utf8"))' "$1" ;;
    python3) python3 -c 'import json,sys;json.load(open(sys.argv[1],encoding="utf-8"))' "$1" ;;
    jq) jq -e . "$1" > /dev/null ;;
    *) return 1 ;;
  esac
}

mkdir -p "$CLAUDE_DIR"
NEED_MERGE=0
if [ -s "$SETTINGS" ]; then NEED_MERGE=1; fi

# 能力检查放在备份之前：做不到就一个字节都别动。留一个「其实没改过」的备份只会让人困惑，
# 而写出半截 JSON 是不可逆的。
if [ "$NEED_MERGE" = 1 ] && [ -z "$JSON_TOOL" ]; then
  echo "[!] 本机没有 node / python3 / jq，无法安全地合并 JSON，已放弃改动。"
  echo "    settings.json 保持原样。请按页面「手动配置」把下面这段合并进它的 env 段："
  sed 's/^/    /' <<'CC_ENV_EOF'
__CC_ENV_JSON__
CC_ENV_EOF
  exit 1
fi

SETTINGS_BAK=""
if [ "$NEED_MERGE" = 1 ]; then
  SETTINGS_BAK="$SETTINGS.backup-ccteam-$TS"
  cp "$SETTINGS" "$SETTINGS_BAK"
  echo "已备份原配置 → settings.json.backup-ccteam-$TS"
fi

echo "[1/3] 合并 $SETTINGS 的 env 段 ..."
TMP="$SETTINGS.tmp-ccteam-$TS"
REPORT="$SETTINGS.report-ccteam-$TS"
rollback() {
  echo "[提示] 配置更新失败，正在恢复原始文件 ..."
  rm -f "$TMP" "$REPORT"
  if [ -n "$SETTINGS_BAK" ] && [ -f "$SETTINGS_BAK" ]; then cp "$SETTINGS_BAK" "$SETTINGS"; fi
  echo "[提示] 已恢复原始内容，你的数据未受影响。请把以下输出发给管理员排查。"
  exit 1
}
if [ "$NEED_MERGE" = 1 ]; then
  json_merge "$SETTINGS" "$TMP" "$REPORT" || rollback
else
  # 首次安装（文件不存在或为空）：不必解析任何东西，纯 shell 写一份即可
  cat > "$TMP" <<'CC_ENV_EOF'
__CC_ENV_JSON__
CC_ENV_EOF
fi
PREV_BASE_URL="$(sed -n 's/^PREV_BASE_URL=//p' "$REPORT" 2>/dev/null || true)"
PREV_KEY="$(sed -n 's/^PREV_KEY=//p' "$REPORT" 2>/dev/null || true)"

echo "[2/3] 校验结果 ..."
if [ -s "$TMP" ] && json_ok "$TMP" && grep -q '"ANTHROPIC_AUTH_TOKEN"' "$TMP"; then
  mv "$TMP" "$SETTINGS"
  rm -f "$REPORT"
else
  rollback
fi

# 冲突提醒：只提示，绝不擅自删成员的键 —— 那才是真正的越权。
if [ -f "$SETTINGS" ] && grep -q '"ANTHROPIC_API_KEY"' "$SETTINGS"; then
  echo "[提示] 你的 settings.json 里已有 ANTHROPIC_API_KEY。网关两种认证头都收"
  echo "       (Authorization: Bearer 与 x-api-key)，但两个键同时存在时 Claude Code 用哪个"
  echo "       取决于版本。建议只保留本次写入的 ANTHROPIC_AUTH_TOKEN，手动删掉 ANTHROPIC_API_KEY。"
fi
if [ -n "$PREV_BASE_URL" ] && [ "$PREV_BASE_URL" != "$URL_VALUE" ]; then
  echo "[提示] 原有 ANTHROPIC_BASE_URL=$PREV_BASE_URL 已被替换为 $URL_VALUE（原文件已备份）"
fi
if [ -n "$PREV_KEY" ]; then
  echo "[提示] 原有凭据 $(printf '%s' "$PREV_KEY" | cut -c1-6)… 已被替换（原文件已备份）"
fi
if [ -n "$ANTHROPIC_BASE_URL" ] || [ -n "$ANTHROPIC_AUTH_TOKEN" ] || [ -n "$ANTHROPIC_API_KEY" ]; then
  echo "[提示] 当前 shell 里已 export 过 ANTHROPIC_* 变量。settings.json 的 env 段**优先于**"
  echo "       shell 变量，所以本次写入会生效；若你希望只用 shell 变量，请手动清空 env 段。"
fi

# 连通检查用 /api/my-usage 而不是 /v1/models：后者是 Responses 池的探测口，纯 Anthropic 成员
# 的 Key 在那里必然拿不到验证。这个接口 Bearer 鉴权、只读、不转上游、不写请求日志，
# 200 = 可达且 Key 有效。别顺手改回 /v1/models。
echo "[3/3] 检查网关连通性 ..."
if command -v curl > /dev/null 2>&1 && curl -fsS -m 8 -H "Authorization: Bearer __CC_KEY__" "__CC_ORIGIN__/api/my-usage" > /dev/null 2>&1; then
  echo "[OK] 网关连通正常，虚拟 Key 校验通过"
else
  echo "[提示] 连通检查未通过——请确认本机可以访问 __CC_ORIGIN__，且该 Key 未被管理员禁用（配置本身已完成）"
fi

echo ""
echo "========== 本次操作摘要 =========="
echo "1. 备份："
if [ -n "$SETTINGS_BAK" ]; then echo "   原配置 → $SETTINGS_BAK"; else echo "   （首次安装，无需备份）"; fi
echo "2. 更新 $SETTINGS"
echo "   只改了 env 段里的 ANTHROPIC_BASE_URL / ANTHROPIC_AUTH_TOKEN 两个键，"
echo "   permissions / hooks / statusLine / model 等其他内容原样保留。"
echo "   网关地址：__CC_BASE__"
echo "3. 生效方式：重开一个终端（或重启 Claude Code）——已运行的会话不会重读 settings.json。"
echo "----------------------------------"
echo "如需恢复原配置：把对应的 settings.json.backup-ccteam-$TS 复制回原名即可。"
echo "（例如 cp \"$SETTINGS.backup-ccteam-$TS\" \"$SETTINGS\"）"`

const claudeWinTemplate = `$ErrorActionPreference = "Stop"
# CC-Team Claude Code 一键接入 (Windows) — 成员: __CC_USERNAME__
# 幂等脚本：可重复执行；只管理 env 里的 ANTHROPIC_BASE_URL / ANTHROPIC_AUTH_TOKEN 两个键
$claude = if ($env:CLAUDE_CONFIG_DIR) { $env:CLAUDE_CONFIG_DIR } else { Join-Path $env:USERPROFILE ".claude" }
New-Item -ItemType Directory -Force -Path $claude | Out-Null
$settingsPath = Join-Path $claude "settings.json"
$ts = Get-Date -Format "yyyyMMddHHmmss"
$url = "__CC_BASE__"
$key = "__CC_KEY__"
$bak = $null
function Rollback {
  Write-Host "[提示] 配置更新失败，正在恢复原始文件 ..."
  if ($bak -and (Test-Path $bak)) { Copy-Item $bak $settingsPath -Force }
  Write-Host "[提示] 已恢复原始内容，你的数据未受影响。请把以上输出发给管理员排查。"
  exit 1
}
if (Test-Path $settingsPath) {
  $bak = "$settingsPath.backup-ccteam-$ts"
  Copy-Item $settingsPath $bak
  Write-Host "已备份原配置 → settings.json.backup-ccteam-$ts"
}

Write-Host "[1/3] 合并 $settingsPath 的 env 段 ..."
$tmp = "$settingsPath.tmp-ccteam-$ts"
$cfg = $null
$prevBase = ""
$prevKey = ""
try {
  if (Test-Path $settingsPath) {
    $raw = [System.IO.File]::ReadAllText($settingsPath)
    if ($raw.Trim()) { $cfg = $raw | ConvertFrom-Json }
  }
  if ($null -eq $cfg) { $cfg = [pscustomobject]@{} }
  if ($cfg -isnot [pscustomobject]) { throw "settings.json 顶层不是对象" }
  if ($cfg.PSObject.Properties.Name -contains "env") {
    $envObj = $cfg.env
    if ($envObj -isnot [pscustomobject]) { throw "settings.json 的 env 不是对象" }
    if ($envObj.PSObject.Properties.Name -contains "ANTHROPIC_BASE_URL") { $prevBase = [string]$envObj.ANTHROPIC_BASE_URL }
    if ($envObj.PSObject.Properties.Name -contains "ANTHROPIC_AUTH_TOKEN") { $prevKey = [string]$envObj.ANTHROPIC_AUTH_TOKEN }
    elseif ($envObj.PSObject.Properties.Name -contains "ANTHROPIC_API_KEY") { $prevKey = [string]$envObj.ANTHROPIC_API_KEY }
    if ($envObj.PSObject.Properties.Name -contains "ANTHROPIC_BASE_URL") { $envObj.ANTHROPIC_BASE_URL = $url }
    else { $envObj | Add-Member -NotePropertyName ANTHROPIC_BASE_URL -NotePropertyValue $url }
    if ($envObj.PSObject.Properties.Name -contains "ANTHROPIC_AUTH_TOKEN") { $envObj.ANTHROPIC_AUTH_TOKEN = $key }
    else { $envObj | Add-Member -NotePropertyName ANTHROPIC_AUTH_TOKEN -NotePropertyValue $key }
  } else {
    $envObj = [pscustomobject]@{ ANTHROPIC_BASE_URL = $url; ANTHROPIC_AUTH_TOKEN = $key }
    $cfg | Add-Member -NotePropertyName env -NotePropertyValue $envObj
  }
  # -Depth 必须显式给：PS 5.1 的 ConvertTo-Json 默认只走 2 层，成员文件里的 permissions/hooks
  # 这种嵌套结构会直接被截断成字符串，写出去等于把人家配置改坏。
  $json = $cfg | ConvertTo-Json -Depth 100
  [System.IO.File]::WriteAllText($tmp, $json + [Environment]::NewLine)
}
catch { Rollback }

Write-Host "[2/3] 校验结果 ..."
try {
  $check = [System.IO.File]::ReadAllText($tmp) | ConvertFrom-Json
  $ok = $false
  if ($check.PSObject.Properties.Name -contains "env") {
    $ce = $check.env
    if ($ce.PSObject.Properties.Name -contains "ANTHROPIC_AUTH_TOKEN" -and $ce.ANTHROPIC_AUTH_TOKEN -eq $key -and $ce.ANTHROPIC_BASE_URL -eq $url) { $ok = $true }
  }
  if (-not $ok) { throw "写入后校验失败" }
  Move-Item -Force $tmp $settingsPath
}
catch { Rollback }

# 冲突提醒：只提示，绝不擅自删成员的键。
if ([System.IO.File]::ReadAllText($settingsPath) -match '"ANTHROPIC_API_KEY"') {
  Write-Host "[提示] 你的 settings.json 里已有 ANTHROPIC_API_KEY。网关两种认证头都收"
  Write-Host "       (Authorization: Bearer 与 x-api-key)，但两个键同时存在时 Claude Code 用哪个"
  Write-Host "       取决于版本。建议只保留本次写入的 ANTHROPIC_AUTH_TOKEN，手动删掉 ANTHROPIC_API_KEY。"
}
if ($prevBase -and $prevBase -ne $url) {
  Write-Host "[提示] 原有 ANTHROPIC_BASE_URL=$prevBase 已被替换为 $url（原文件已备份）"
}
if ($prevKey) {
  Write-Host "[提示] 原有凭据已被替换（原文件已备份）"
}

Write-Host "[3/3] 检查网关连通性 ..."
try {
  $null = Invoke-WebRequest -UseBasicParsing -Uri "__CC_ORIGIN__/api/my-usage" -Headers @{ Authorization = "Bearer __CC_KEY__" } -TimeoutSec 8
  Write-Host "[OK] 网关连通正常，虚拟 Key 校验通过"
} catch {
  Write-Host "[提示] 连通检查未通过——请确认本机可以访问 __CC_ORIGIN__，且该 Key 未被管理员禁用（配置本身已完成）"
}

Write-Host ""
Write-Host "========== 本次操作摘要 =========="
Write-Host "1. 备份："
if ($bak) { Write-Host "   原配置 → $bak" } else { Write-Host "   （首次安装，无需备份）" }
Write-Host "2. 更新 $settingsPath"
Write-Host "   只改了 env 段里的 ANTHROPIC_BASE_URL / ANTHROPIC_AUTH_TOKEN 两个键，"
Write-Host "   permissions / hooks / statusLine / model 等其他内容原样保留。"
Write-Host "   网关地址：__CC_BASE__"
Write-Host "3. 生效方式：重开一个终端（或重启 Claude Code）——已运行的会话不会重读 settings.json。"
Write-Host "----------------------------------"
Write-Host "如需恢复原配置：把对应的 settings.json.backup-ccteam-$ts 复制回原名即可。"`

const codexSHTemplate = `#!/bin/sh
# CC-Team Codex 一键接入 — 成员: __CC_USERNAME__
# 幂等脚本：可重复执行；只管理 ccteam 相关配置，不影响其他 provider
set -e
CODEX_DIR="${CODEX_HOME:-$HOME/.codex}"
mkdir -p "$CODEX_DIR"
CONFIG="$CODEX_DIR/config.toml"
MODELS="$CODEX_DIR/models.json"
TS="$(date +%Y%m%d%H%M%S)"
CONFIG_BAK=""
MODELS_BAK=""
if [ -f "$CONFIG" ]; then
  CONFIG_BAK="$CONFIG.backup-ccteam-$TS"
  cp "$CONFIG" "$CONFIG_BAK"
  echo "已备份原配置 → config.toml.backup-ccteam-$TS"
fi

echo "[1/3] 写入模型目录 $CODEX_DIR/models.json ..."
if [ -f "$MODELS" ]; then
  MODELS_BAK="$MODELS.backup-ccteam-$TS"
  cp "$MODELS" "$MODELS_BAK"
  echo "已备份原模型目录 → models.json.backup-ccteam-$TS"
fi
cat > "$MODELS" <<'CC_MODELS_EOF'
__CC_CATALOG__
CC_MODELS_EOF

echo "[2/3] 更新 $CODEX_DIR/config.toml ..."
TOP_BLOCK='__CC_TOP_BLOCK__'
PROV_BLOCK='__CC_PROV_BLOCK__'
rollback() {
  echo "[提示] 配置更新失败，正在恢复原始文件 ..."
  if [ -n "$CONFIG_BAK" ] && [ -f "$CONFIG_BAK" ]; then cp "$CONFIG_BAK" "$CONFIG"; fi
  if [ -n "$MODELS_BAK" ] && [ -f "$MODELS_BAK" ]; then cp "$MODELS_BAK" "$MODELS"; fi
  if [ -n "$AUTH_BAK" ] && [ -f "$AUTH_BAK" ]; then cp "$AUTH_BAK" "$CODEX_DIR/auth.json"; fi
  echo "[提示] 已恢复原始内容，你的数据未受影响。请把以下输出发给管理员排查。"
  exit 1
}
if [ -f "$CONFIG" ]; then
  # BSD awk (macOS) rejects literal newlines in -v values, so the blocks are
  # passed through the environment instead. 顶层 openai_base_url 属于本脚本管理的键:
  # 网关已支持 Codex remote compact 的私有 WS 通道,这条内置通道地址必须指向网关
  # (凭据由 auth.json 的虚拟 Key 提供,下面同步),压缩任务才会走网关记账。
  TOP_BLOCK="$TOP_BLOCK" PROV_BLOCK="$PROV_BLOCK" awk '
    BEGIN { top_block = ENVIRON["TOP_BLOCK"]; prov_block = ENVIRON["PROV_BLOCK"]; in_top=1; printed=0; skip=0 }
    /^\[model_providers\.ccteam\]$/ { skip=1; next }
    skip && /^\[/ { skip=0 }
    skip { next }
    !printed && /^\[/ { print top_block; print ""; printed=1 }
    /^\[/ { in_top=0 }
    in_top && /^(model_provider|model|model_catalog_json|openai_base_url)[[:space:]]*=/ { next }
    { print }
    END {
      if (!printed) { print top_block; print "" }
      print ""
      print prov_block
    }
  ' "$CONFIG" > "$CONFIG.tmp" || rollback
  # Sanity-check the rewritten file before replacing the original: non-empty
  # and carrying the new provider block. Otherwise restore from this run's backup.
  if [ -s "$CONFIG.tmp" ] && grep -q "model_providers\.ccteam" "$CONFIG.tmp"; then
    mv "$CONFIG.tmp" "$CONFIG"
  else
    rm -f "$CONFIG.tmp"
    rollback
  fi
else
  printf '%s\\n\\n%s\\n' "$TOP_BLOCK" "$PROV_BLOCK" > "$CONFIG" || rollback
fi

# 内置通道(remote compact)的凭据:auth.json 的 OPENAI_API_KEY 必须是本网关虚拟 Key。
# 已是则不动(幂等);否则整文件重写为 apikey 模式 —— 原内容(含 ChatGPT 登录态)先备份,
# 备份文件复制回原名即可恢复。
AUTH="$CODEX_DIR/auth.json"
AUTH_BAK=""
AUTH_ACTION="created"
if [ -f "$AUTH" ]; then
  if grep -q '"__CC_KEY__"' "$AUTH" 2>/dev/null; then
    AUTH_ACTION="kept"
  else
    AUTH_BAK="$AUTH.backup-ccteam-$TS"
    cp "$AUTH" "$AUTH_BAK" || rollback
    printf '{\n  "OPENAI_API_KEY": "__CC_KEY__",\n  "auth_mode": "apikey"\n}\n' > "$AUTH" || rollback
    AUTH_ACTION="replaced"
  fi
else
  printf '{\n  "OPENAI_API_KEY": "__CC_KEY__",\n  "auth_mode": "apikey"\n}\n' > "$AUTH" || rollback
fi

echo "[3/3] 检查网关连通性 ..."
if command -v curl > /dev/null 2>&1 && curl -fsS -m 8 -H "Authorization: Bearer __CC_KEY__" "__CC_ORIGIN__/v1/models" > /dev/null 2>&1; then
  echo "[OK] 网关连通正常"
else
  echo "[提示] 连通检查未通过——请确认本机可以访问 __CC_ORIGIN__（配置本身已完成）"
fi

echo ""
echo "========== 本次操作摘要 =========="
echo "1. 备份："
if [ -n "$CONFIG_BAK" ]; then echo "   原配置   → $CONFIG_BAK"; fi
if [ -n "$MODELS_BAK" ]; then echo "   原模型目录 → $MODELS_BAK"; fi
if [ -n "$AUTH_BAK" ]; then echo "   原 auth.json → $AUTH_BAK"; fi
if [ -z "$CONFIG_BAK" ] && [ -z "$MODELS_BAK" ] && [ -z "$AUTH_BAK" ]; then echo "   （首次安装，无需备份）"; fi
echo "2. 写入 $MODELS"
echo "   内容：方案配置的模型别名目录__CC_MODEL_NOTE__"
echo "3. 更新 $CONFIG"
echo "   只改了 model_provider / model / model_catalog_json / openai_base_url 四行顶层键，"
echo "   并在末尾追加 [model_providers.ccteam] 一段；你的其他配置未动。"
echo "   顶层 openai_base_url 已指向本网关 —— Codex 内置通道与 remote compact(会话压缩)"
echo "   由此走网关(网关已支持其 WS 协议),压缩的 token 也进配额与统计。"
if [ "$AUTH_ACTION" = "replaced" ]; then
  echo "   另:auth.json 的 OPENAI_API_KEY 已写为本网关虚拟 Key(原内容备份在 $AUTH_BAK,"
  echo "   复制回原名即可恢复 ChatGPT 登录态)。"
elif [ "$AUTH_ACTION" = "created" ]; then
  echo "   另:创建了 auth.json(内置通道凭据=本网关虚拟 Key)。"
fi
echo "----------------------------------"
echo "下一步：完全退出 Codex（macOS: Cmd+Q）后重新打开即可使用。"
echo "如需恢复原配置：把对应 .backup-ccteam-$TS 文件复制回原名即可"
echo "（例如 cp "$CONFIG.backup-ccteam-$TS" "$CONFIG"）。"__CC_MODEL_TAIL__`

const codexWinTemplate = `$ErrorActionPreference = "Stop"
# CC-Team Codex 一键接入 (Windows) — 成员: __CC_USERNAME__
# 幂等脚本：可重复执行；只管理 ccteam 相关配置，不影响其他 provider
$codex = if ($env:CODEX_HOME) { $env:CODEX_HOME } else { Join-Path $env:USERPROFILE ".codex" }
New-Item -ItemType Directory -Force -Path $codex | Out-Null
$configPath = Join-Path $codex "config.toml"
$modelsPath = Join-Path $codex "models.json"
$ts = Get-Date -Format "yyyyMMddHHmmss"
$configBak = $null
$modelsBak = $null
if (Test-Path $configPath) {
  $configBak = "$configPath.backup-ccteam-$ts"
  Copy-Item $configPath $configBak
  Write-Host "已备份原配置 → config.toml.backup-ccteam-$ts"
}

Write-Host "[1/3] 写入模型目录 $modelsPath ..."
if (Test-Path $modelsPath) {
  $modelsBak = "$modelsPath.backup-ccteam-$ts"
  Copy-Item $modelsPath $modelsBak
  Write-Host "已备份原模型目录 → models.json.backup-ccteam-$ts"
}
$catalog = @'
__CC_CATALOG__
'@
[System.IO.File]::WriteAllText($modelsPath, $catalog)

Write-Host "[2/3] 更新 $configPath ..."
$topBlock = @'
__CC_TOP_BLOCK__
'@
$provBlock = @'
__CC_PROV_BLOCK__
'@
$modelsRef = $modelsPath -replace '\\', '/'
$topBlock = $topBlock -replace '~/.codex/models.json', $modelsRef
function Rollback {
  Write-Host "[提示] 配置更新失败，正在恢复原始文件 ..."
  if ($configBak -and (Test-Path $configBak)) { Copy-Item $configBak $configPath -Force }
  if ($modelsBak -and (Test-Path $modelsBak)) { Copy-Item $modelsBak $modelsPath -Force }
  if ($authBak -and (Test-Path $authBak)) { Copy-Item $authBak $authPath -Force }
  Write-Host "[提示] 已恢复原始内容，你的数据未受影响。请把以上输出发给管理员排查。"
  exit 1
}
if (Test-Path $configPath) {
  $lines = [System.IO.File]::ReadAllLines($configPath)
  $out = New-Object System.Collections.Generic.List[string]
  $inTop = $true; $printed = $false; $skip = $false
  foreach ($line in $lines) {
    if ($line -match '^\[model_providers\.ccteam\]\s*$') { $skip = $true; continue }
    if ($skip -and $line -match '^\[') { $skip = $false }
    if ($skip) { continue }
    if (-not $printed -and $line -match '^\[') { $out.Add($topBlock); $out.Add(""); $printed = $true }
    if ($line -match '^\[') { $inTop = $false }
    # openai_base_url 与 sh 版同属本脚本管理的顶层键:网关已支持 remote compact 的
    # WS 通道,内置通道地址统一指向网关(压缩 token 也进配额统计)。
    if ($inTop -and $line -match '^(model_provider|model|model_catalog_json|openai_base_url)\s*=') { continue }
    $out.Add($line)
  }
  if (-not $printed) { $out.Add($topBlock); $out.Add("") }
  $out.Add(""); $out.Add($provBlock)
  $nl = [string][char]13 + [char]10
  $new = ($out -join $nl) + $nl
  if ($new.Length -gt 0 -and $new.Contains("[model_providers.ccteam]")) {
    [System.IO.File]::WriteAllText($configPath, $new)
  } else { Rollback }
} else {
  $nl = [string][char]13 + [char]10
  [System.IO.File]::WriteAllText($configPath, $topBlock + $nl + $nl + $provBlock + $nl)
}

# 内置通道(remote compact)的凭据:auth.json 的 OPENAI_API_KEY 必须是本网关虚拟 Key。
# 已是则不动(幂等);否则整文件重写为 apikey 模式 —— 原内容(含 ChatGPT 登录态)先备份。
$authPath = Join-Path $codex "auth.json"
$authBak = $null
$authAction = "created"
$authJson = '{' + [string][char]13 + [char]10 + '  "OPENAI_API_KEY": "__CC_KEY__",' + [string][char]13 + [char]10 + '  "auth_mode": "apikey"' + [string][char]13 + [char]10 + '}'
if (Test-Path $authPath) {
  if ((Get-Content $authPath -Raw).Contains('"__CC_KEY__"')) {
    $authAction = "kept"
  } else {
    $authBak = "$authPath.backup-ccteam-$ts"
    Copy-Item $authPath $authBak
    [System.IO.File]::WriteAllText($authPath, $authJson)
    $authAction = "replaced"
  }
} else {
  [System.IO.File]::WriteAllText($authPath, $authJson)
}

Write-Host "[3/3] 检查网关连通性 ..."
try {
  $null = Invoke-WebRequest -UseBasicParsing -Uri "__CC_ORIGIN__/v1/models" -Headers @{ Authorization = "Bearer __CC_KEY__" } -TimeoutSec 8
  Write-Host "[OK] 网关连通正常"
} catch {
  Write-Host "[提示] 连通检查未通过——请确认本机可以访问 __CC_ORIGIN__（配置本身已完成）"
}

Write-Host ""
Write-Host "========== 本次操作摘要 =========="
Write-Host "1. 备份："
if ($configBak) { Write-Host "   原配置   → $configBak" }
if ($modelsBak) { Write-Host "   原模型目录 → $modelsBak" }
if ($authBak) { Write-Host "   原 auth.json → $authBak" }
if (-not $configBak -and -not $modelsBak -and -not $authBak) { Write-Host "   （首次安装，无需备份）" }
Write-Host "2. 写入 $modelsPath"
Write-Host "   内容：方案配置的模型别名目录__CC_MODEL_NOTE__"
Write-Host "3. 更新 $configPath"
Write-Host "   只改了 model_provider / model / model_catalog_json / openai_base_url 四行顶层键，"
Write-Host "   并在末尾追加 [model_providers.ccteam] 一段；你的其他配置未动。"
Write-Host "   顶层 openai_base_url 已指向本网关 —— Codex 内置通道与 remote compact(会话压缩)"
Write-Host "   由此走网关(网关已支持其 WS 协议),压缩的 token 也进配额与统计。"
if ($authAction -eq "replaced") {
  Write-Host "   另:auth.json 的 OPENAI_API_KEY 已写为本网关虚拟 Key(原内容备份在 $authBak,"
  Write-Host "   复制回原名即可恢复 ChatGPT 登录态)。"
} elseif ($authAction -eq "created") {
  Write-Host "   另:创建了 auth.json(内置通道凭据=本网关虚拟 Key)。"
}
Write-Host "----------------------------------"
Write-Host "下一步：完全退出 Codex 后重新打开即可使用。"
Write-Host "如需恢复原配置：把对应 .backup-ccteam-$ts 文件复制回原名即可。"__CC_MODEL_TAIL__`
