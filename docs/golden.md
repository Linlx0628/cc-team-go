# Golden Fixtures：旧 Node 版录制 → Go 版回放

本目录（`internal/golden/`）是数据面的「黄金验收」：把**旧版 Node 网关**（`token-monitor/server.mjs`）在固定场景下的真实行为录制成 NDJSON，再用 Go 版 `internal/gateway` 回放同一客户端请求，逐字段比对客户端可见结果与上游请求序列，证明双协议行为等价。

- fixture：`testdata/golden/<case>.ndjson`（当前 14 个 case，每个 1.7–5.5 KB，预算 ≤200 KB）
- 回放器：`internal/golden/fixture.go`、`compare.go`、`replay_test.go`
- 录制器：`scripts/record-old.sh` + `recorder/{cases,mock-upstream,record}.mjs`（staging 布局；落位后 recorder 放 `scripts/record/`）

## 1. 覆盖矩阵

| case | 协议 | 场景 | 上游调用 | 客户端期望 |
| --- | --- | --- | --- | --- |
| anthropic-nonstream | Anthropic | 非流式成功透传 | 1× anth-ok 200 | 200 JSON |
| anthropic-stream | Anthropic | 流式 SSE 透传 | 1× anthropic SSE 200 | 200 `text/event-stream` |
| anthropic-models | — | `/v1/models` 本地合成 | 0 | 200 JSON（data 按 id 排序归一） |
| anthropic-missing-key | Anthropic | 缺 Key | 0 | 404 `text/plain` `Not found` |
| anthropic-unknown-key | Anthropic | 未知虚拟 Key | 0 | 旧版 403 JSON；Go 404 纯文本（已知差异 1） |
| anthropic-unsupported-endpoint | Anthropic | `/v1/chat/completions` 不支持入口 | 0 | 404 `{"error":{"code":"unsupported_endpoint",…}}` |
| anthropic-429-plan-failover | Anthropic | 套餐额度 429 → 组内 failover | 429 → 200 | 200 JSON |
| anthropic-502-retry | Anthropic | 上游 502 同上游重试 3 次 | 4× 502 | 502 JSON + `X-Proxy-Retry: 3` |
| anthropic-toolpattern-strip | Anthropic | tool-pattern auto 剥离 | 1× 200 | 200 JSON（上游请求体差异为已知差异 2） |
| anthropic-thinking-heal | Anthropic | 400 thinking 回传 → 自愈重发 | 400 → 200 | 200 JSON + `X-Proxy-Retry: 1` |
| responses-nonstream | Responses | 非流式成功透传 | 1× 200 | 200 JSON |
| responses-stream | Responses | 流式 SSE 透传 | 1× SSE 200 | 200 SSE |
| responses-empty-input-heal | Responses | 空 input 400 → 注入占位重发 | 400 → 200 | 200 JSON + `X-Proxy-Retry: 1` |
| responses-stream-failover | Responses | 200 SSE 首帧 `response.failed` → failover | 200(failed) → 200 | 200 SSE |

未覆盖（需要时按 §3 新增）：403 组内直连限制、频率类 429 重试、`retry429Mode="retry-after"`、gzip 探测降级、图片桥、Codex remote compact WS(`/v1/responses` upgrade)、粘性会话、并发/限流、记账落库（`Recorder` 事件内容）。

## 2. 如何运行

### 2.1 回放（Go 测试）

仓库落位后：

```bash
go test ./internal/golden/ -v          # 跑全部 case
go test ./internal/golden/ -run 'TestReplayGolden/anthropic-stream' -v
```

- 测试用 `httptest` 起 mock upstream（按 fixture 记录的上游响应顺序回放）与 Go 网关（`gateway.New` + `state.NewMemory`）。
- 每个 case 用 fixture 里的**完整旧版 config.json** 构造配置：写临时目录 → 重写 `profiles[*].upstream` 的 `http://127.0.0.1:7002` 为 mock 地址 → `config.Load`（顺带验证旧配置对 Go 配置加载器仍可用）→ `gateway.New(func() *config.Config { return cfg }, gateway.Deps{State: state.NewMemory("golden:")})`。
- 禁止联网：mock 只在 `127.0.0.1`，网关配置里没有任何公网 upstream。
- `TestFixtureLoaderSanity` 校验 fixture 结构完整性（≥14 case、一 case 一 client、config 可序列化等）。

### 2.2 录制（旧 Node 版，重新生成 fixtures）

> **安全**：旧版 `server.mjs` 会读写其所在目录的 `config.json` / `data.db`。录制脚本从不直接在 `token-monitor/` 里启动服务，而是复制到 `/tmp/oldrec` 后运行；真实仓库的配置与数据库不会被触碰。

```bash
# staging 布局（token-monitor/refactor-plan/staging/golden）
cd refactor-plan/staging/golden && ./scripts/record-old.sh

# 仓库布局（cc-team-go，recorder 落位到 scripts/record/）
cd cc-team-go && ./scripts/record-old.sh
```

脚本行为：校验旧版 checkout 与 `node_modules` → 复制 `server.mjs`/`production.mjs`/`package.json`/`lib/`/`public/` 到 `/tmp/oldrec`（`node_modules` 软链）→ 检查 7001/7002 端口 → 后台起 mock upstream → 逐 case：写 `/tmp/oldrec/config.json` → 删 `data.db` → 启动旧服务 → 等 `/health` → 重置 mock → 发客户端请求 → 取 mock 捕获 → 写 NDJSON → 关服务 → 汇总行数/体积。

环境变量：`OLD_SRC`（旧版仓库根）、`OLD_REC_DIR`（默认 `/tmp/oldrec`）、`MOCK_PORT`（默认 7002，必须与 `recorder/cases.mjs` 中 upstream 的 `127.0.0.1:7002` 一致）。

## 3. 新增 case

1. 在 `recorder/cases.mjs` 里追加一项：`{name, description, config, request, knownDifferences?}`。
   - `config` 用 `config({profiles, anthropicGroup, responsesGroup, proxy?})` 生成（复用 `profile()` 助手；真实 Key 用 `sk-<profile>` 即可，仅测试）。
   - `request` 固定 headers/body；流式请求带 `accept: text/event-stream` 或 body 里 `stream:true`。
   - 上游行为只能在 mock 里表达：需要新上游形态时，在 `recorder/mock-upstream.mjs` 增加 `/mock/<key>/...` 路由（成功/异常/状态机皆可），然后重新录制。
2. 重跑 `scripts/record-old.sh`，得到新的 `testdata/golden/<case>.ndjson`。
3. `go test ./internal/golden/`，按 diff 修正 Go 实现或（若确属新契约决策）在 case 上声明 `knownDifferences`。
4. 更新本文件 §1 覆盖矩阵。

新增 mock 路由时保持「上游路径 = `/mock/<key>/...`」的约定：录制与回放都把 profile 的 upstream 前缀整体替换为本地 mock 地址，路径本身被逐字节比对。

## 4. Fixture 格式（NDJSON，一行一个记录）

```jsonc
{"type":"case","name":"anthropic-nonstream","description":"…","recordedAt":"…",
 "legacy":{"server":"token-monitor","node":"v25.8.2","recorder":"recorder/record.mjs"},
 "knownDifferences":[], "config":{ /* 完整旧版 config.json */ }}

{"type":"upstream","index":0,
 "request":{"method":"POST","path":"/mock/anth-ok/v1/messages","query":"","headers":{…},"body":"…"},
 "response":{"status":200,"headers":{…},"body":"…"}}

{"type":"client","request":{"method":"POST","path":"/v1/messages","headers":{…},"body":"…"},
 "expected":{"status":200,"headers":{…},"body":"…"}}
```

- `case` 必须且只能 1 行；`client` 1 行；`upstream` 0..N 行按调用顺序。
- 录制时 header 已去掉 `host`、`content-length`、`connection`、`transfer-encoding`、`date`、`server`、`keep-alive`。
- `knownDifferences` 是「已接受的契约差异」的说明数组（见 §5）。

## 5. 比较规则（normalize）

### 5.1 客户端响应

- **status**：必须相等。
- **响应头**：仅比 allowlist（fixture 中出现的才比，缺失即忽略；`content-type` 只比 media type，忽略 `charset`）：
  `content-type`、`content-encoding`、`cache-control`、`connection`、`retry-after`、`x-cc-points-reset`、`x-proxy-retry`。
  旧版附加的 CSP/XFO 等安全头**不**参与数据面契约比较。
- **body**：
  1. 字节相等 → 通过；
  2. SSE（`text/event-stream`，或 body 以 `event:`/`data:` 开头）先 normalize：CRLF→LF、去行尾空白、去尾部空行；事件顺序与 payload 字节必须一致；
  3. JSON 语义比较（`encoding/json` + `UseNumber`，忽略键序与数字格式）；
  4. 其余必须逐字节相等。
- `/v1/models` 特例：`data` 按 `id` 排序后比较（旧版按配置顺序、Go 版排序输出，均非契约）。

### 5.2 上游请求

- 调用次数必须等于录制数；多出的调用 mock 返回 500 并记为差异。
- **method/path** 相等；**query** 先逐字节，否则按 `url.ParseQuery` 语义比较。
- **头** allowlist（同样「fixture 有才比」）：`authorization`、`x-api-key`、`content-type`(media type)、`accept`、`anthropic-version`、`anthropic-beta`、`openai-beta`、`x-session-id`、`session-id`、`session_id`、`x-claude-code-session-id`、`prompt_cache_key`、`x-app`。
  **不比 `user-agent`**：录制端是 Node 客户端、回放端是 Go 客户端，网关只是透传。
- **body**：字节相等 → 通过；否则 JSON 语义相等 → 记 `json-reserialized` 说明（非契约，自愈链重编码时键序不同）；否则报差异。

### 5.3 非契约说明 vs 已知差异

- `sse-normalized`、`json-reserialized`、`models-order-normalized` 是**非契约归一化**，只 `t.Logf("note: …")`，不失败。
- 真正的行为差异必须显式声明：case 行加 `knownDifferences:["说明…"]`；此时差异只记录为 `accepted known difference(s)` 不失败。**没有声明就失败**，防止静默退化。
- 若声明了 `knownDifferences` 但实际无差异，测试输出 `note: known differences declared but no divergence observed`（提示该差异可能已修复，可删除声明）。

## 6. 已知差异清单（当前 2 条）

1. **anthropic-unknown-key**：未知虚拟 Key 旧版返回 `403 {"error":"Unknown API key"}`；Go 版按新契约隐藏未知 Key，返回 `404 text/plain "Not found"`。上游零调用，语义等价（都不放行、不触上游）。该差异来自 `internal/gateway` 的 `writeHiddenNotFound`。
2. **anthropic-toolpattern-strip**：旧版 `toolPatternCompat:"auto"` 对第三方 Anthropic 上游会在**转发前主动剥离** tool schema 的 `pattern`（含 lookaround）；Go 版只在收到上游 400 后按 `tool-pattern → thinking → empty-input` 链自愈，不预先剥离。因此该 case 的首个上游请求体：旧版无 `pattern`、Go 版保留 `pattern`；客户端可见响应（200 JSON）一致。若后续在 Go 版补「auto 主动剥离」，删除此差异并把 fixture 重新录制即可。

## 7. 已知限制

- **时间**：fixture 去掉 `recordedAt`/`date` 等时间字段；若响应体含时间戳会显式 mismatch（当前用例无）。
- **随机/序列号**：mock 固定载荷，不含随机 ID；真实上游的 `msg_*`/`resp_*` 不做字节级校验（本来就是透传）。
- **进程内状态**：每个 case 用全新网关实例（`state.NewMemory`）且旧版录制时每 case 重启服务，粘性/熔断/限额互不干扰；`stickySessionTtlSeconds:0` 进一步关闭粘性。
- **未比对记账**：`gateway.Deps.Recorder` 默认为 Nop recorder，未比对 `UsageEvent`/DB 写入。需要时可在 fixture 中增加 `usage` 行并用自定义 Recorder 断言。
- **并发/慢连接/WS/gzip/图片桥**：当前 14 case 未覆盖，属于后续扩展（见 §1）。
- **启动参数差异**：旧版 `port`/配置字段按 legacy 键名复用；Go `config.Load` 会应用自身默认值（如 `responsesPath` 默认 `/v1/responses`），本套 fixture 不依赖这些默认值的差异。

## 8. 落位映射（staging → 仓库）

| staging 路径 | 仓库路径 |
| --- | --- |
| `staging/golden/internal/golden/*.go` | `internal/golden/` |
| `staging/golden/testdata/golden/*.ndjson` | `testdata/golden/` |
| `staging/golden/scripts/record-old.sh` | `scripts/record-old.sh` |
| `staging/golden/recorder/*.mjs` | `scripts/record/`（或按 Lead 决定保留） |
| `staging/golden/docs/golden.md` | `docs/golden.md` |
