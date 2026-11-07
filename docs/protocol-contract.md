# CC Team 双协议保真契约（v1.0）

> **定位**：本文件锁定 Claude Code（Anthropic Messages `/v1/messages`）与 Codex（OpenAI Responses `/v1/responses`）两条代理链路的**用户可见行为契约**。新后端 `cc-team-go` 的一期目标是与旧版 `token-monitor` **字节级兼容**（REFACTOR-PLAN §5 L0 清单），任何偏离都必须在本文件登记并同步 Lead。
> **来源**：`refactor-plan/notes/01-data-plane.md`（343 行）、`notes/02-control-plane.md`、`REFACTOR-PLAN.md` §5/§14（D8/D9）；证据行号均指旧版 `token-monitor` 仓库（只读契约来源）。
> **图例**：`file:line` = 旧版实现证据；【测试锚点】= 现成测试断言位置，新后端须逐条移植/等价覆盖；⚠️ = 极易踩坑；「待确认」= 旧版行为无法在现有代码中确认，已同步 Lead。

---

## 1. 入口路由与鉴权

### 1.1 路径分类（`classifyInboundPath`，server.mjs:3199-3230）

| 分类 | 规则 | 行为 |
|---|---|---|
| Anthropic（A） | 路径以 `/v1` 开头且不是 `/v1/responses` | 走 Anthropic 协议代理 |
| Responses（R） | `/v1/responses`、`/responses`（别名） | 走 Responses 协议代理 |
| 模型列表 | 精确 `/v1/models` | **本地合成，绝不触上游**（§9） |
| 明确拒绝 | `/chat/completions`、`/responses/{id}`（带子路径） | 404，不代理 |
| 方案后缀 | `/{suffix}/v1/messages`、`/{suffix}/v1/responses`、`/{suffix}/v1/models` | 按 suffix 选方案；不存在 404 `{type:"error",error:{type:"not_found_error"…}}`（`profile_not_found`） |
| 其它 | 未匹配的 `/v1/*` 或任意路径 | 落数据面代理入口（server.mjs:1713），由上面规则再分派 |

⚠️ 后缀即方案 `suffix`，不是显示名；多成员组且非超管、非默认入口时，固定后缀访问组内方案返回 **403 `group_member_restricted`**（lib/proxy-core.mjs:181-213）。

### 1.2 鉴权

- 取 Key：`Authorization: Bearer <key>` 优先，其次 `x-api-key`（lib/proxy-helpers.mjs:6；lib/proxy-core.mjs:133-171）。
- 缺失 Key：**404 `text/plain` "Not found"**（不用 401，故意隐藏端点）；日志里 user 记为 `unknown`。
- 未知/失效/禁用 Key：404 `text/plain`（同上）。
- 成员无任何可用方案：401/403 JSON（见 §6.3/§6.4 的协议差异）。
- 虚拟 Key（`jx-*`）**绝不出网**：上游请求头替换为真实上游 Key（§2）。

---

## 2. 请求头改写（必须逐条一致）

**保留**：客户端原始头 + `anthropic-version`、`anthropic-beta`、`openai-beta`、`x-app`、`User-Agent`、会话头。
**修改**：`host` → 上游 host；`content-length` → 重算值。
**删除**：`connection`、`transfer-encoding`、`accept-encoding`。
**覆盖**：`authorization: Bearer <真实上游 Key>`；`x-api-key: <真实上游 Key>`（两者同时设置，兼容不同上游）。
证据：lib/proxy-core.mjs:618-631。

⚠️ 不做 `accept-encoding` 透传是有意为之：代理自己处理上游压缩（§11）；客户端声明的编码与上游压缩策略解耦。

---

## 3. 请求体处理与自愈链

### 3.1 缓冲策略

| 场景 | 策略 |
|---|---|
| 非流式 | 整体读取请求体（上限 50MB，超限 413 纯文本；Go 用 `MaxBytesReader`） |
| 流式（`stream:true` 或 `Accept: text/event-stream`） | 默认**直通**转发（不解析 body） |
| 需要改写（自愈链、图片桥、compact） | 才整体解析为 JSON，改写后重算 `content-length` |

### 3.2 自愈链（顺序固定：tool-pattern → thinking → empty-input，共用一次重试机会）

| 步骤 | 触发条件（上游 4xx 报错特征） | 动作 | 证据 |
|---|---|---|---|
| ① tool-pattern | 400 报 regex/schema 类错误，提示 `pattern` 不被支持 | 递归删除 `tools[].input_schema.pattern` / `tools[].parameters.pattern` 后重发；成功后置 `toolPatternsActive`；`auto` 模式由 6h 探测预剥离 | lib/tool-pattern-compat.mjs:24-234 |
| ② thinking 回传 | 400 报 thinking 回传不支持 | 删顶层 `thinking` 与历史 `content[].thinking` 块后重发 | lib/thinking-passback.mjs:26-70 |
| ③ empty-input | R 协议 `input:[]` 被上游拒绝 | 注入占位 user message 重发；成功后置 `requiresInputItems` 粘性（后续请求持续注入） | lib/empty-input-compat.mjs:22-70 |

⚠️ 三步**共用一次**重试机会：任一步生效后不再进入下一步；全部失败按原错误透传。R 协议自愈只作用于 `/v1/responses`。

---

## 4. SSE 流式契约（最高风险区）

### 4.1 判定与透传

- 判定：请求 `Accept: text/event-stream` 或 JSON body `stream:true`。
- **事件名、JSON 字段原样透传**，不重组、不改写、不重排序；代理只逐行扫描提取 `usage`、`model`、流内错误。
- 上游返回**单个 JSON** 时也顶着 `content-type: text/event-stream` 写回（旧版行为，客户端按 SSE 解析）。

### 4.2 响应头（writeHead 后不可改）

```
content-type: text/event-stream
cache-control: no-cache
connection: keep-alive
（删除 transfer-encoding / content-encoding / content-length）
```

### 4.3 64KB prelude 规则（failover 的最后窗口）

- 上游 200 之后、**首个真实事件**之前，代理最多缓冲 **64KB** 的响应字节。
- 缓冲期内若收到上游错误帧（如首帧 `response.failed` / `error`），**尚未 writeHead** → 仍可跨候选 failover。
- R 协议忽略 `response.created`（不算「真实事件」，不提前结束缓冲）。
- 超过 64KB 或收到首个真实事件 → 立即 `writeHead(200)` 并开始透传。
- 证据：lib/proxy-core.mjs:1256-1425。
- 【测试锚点】tests/codex-responses-proxy.test.mjs:340（流式 byte-for-byte）、:461（200 流内首帧失败 failover）。

### 4.4 计时与中断

| 项 | 默认 | 说明 |
|---|---|---|
| 上游 idle 看门狗 | **120s** | 连续 120s 无字节 → 中断上游并结束客户端流 |
| 上游整体超时 | **600s** | `proxy.streamTimeout` |
| HTTP server timeout | 660s | 预留余量 |
| 客户端断连 | 立即 | 销毁全部在途上游请求；该请求**视为已服务**（继续记账/不重试） |
| 背压 | 无 | `res.write` 返回值忽略（旧版行为，新库保持语义，可后续加背压但不得改事件） |

- 已 `headersSent` 后的错误：直接 `res.end()`，不再发 JSON 错误体。
- ⚠️ 流内错误只能透传，不能变成 4xx/5xx 状态码（状态码已发出）。

### 4.5 记账时机

- 流式：在 `message_delta`（A）/ `response.completed`（R）拿到 usage 时记账；上游只给 `total_tokens` 时把差值记入 output。
- 非流式：响应 JSON 内 usage 记账。
- 归一公式见 §15。

---

## 5. 非流式契约

- 状态码**原样透传**上游（200/4xx/5xx）；响应体原样返回（不重排 JSON）。
- 同上游重试：仅 `retryableStatusCodes`（默认 `[429,502,503,504]`）最多 `maxRetries=3` 次，退避 `min(1000×2^n, 10000)ms ±25%`。
- `retry429Mode="retry-after"` 时：若上游 429 带 `Retry-After > 20s`，**不重试**，原样透传上游 429（含其 Retry-After）。
- ⚠️ 三层重试**不可合并**：
  1. 同上游重试（仅上述状态码）；
  2. gzip 编码被拒后的明文重发（§11）；
  3. **跨候选 failover**——只对「候选级预检失败 / 套餐限额类 429（含流内首帧）/ 200 后首帧失败」触发；普通 5xx/网络错误**不跨候选**，只做同上游重试。
  证据：lib/proxy-core.mjs:907-1068、1433-1425。

---

## 6. 错误体形状（两协议必须各自保真，D9：一期不统一）

> HTTP 状态码与 body 形状同时是契约；客户端（Claude Code / Codex）会按 body 判别错误类型。

### 6.1 Anthropic（A）标准错误

| 场景 | 形状 |
|---|---|
| 主流错误（上游错误/无效请求/模型不可用等） | `{"type":"error","error":{"type":<errType>,"message":<msg>}}` |
| 模型白名单/熔断器/未知错误 | `{"error":"<msg>"}`（**无 type/嵌套**，旧版如此） |
| 频率/并发/IP 限流 | `{"error":"…","type":"rate_limit_exceeded" \| "concurrency_exceeded" \| "ip_rate_limit_exceeded"}` + `Retry-After`（默认 60；并发 1；IP 1） |
| 配额超限（token 额度，非点数） | `{"error":"…","type":"quota_exceeded","quota":{"used":N,"limit":N,"remaining":N,"source":"user_pool\|pool\|…","rawUsed":N,"discounted":N,"rate":R},"usageUrl":"…"}` + `Retry-After` |
| 点数超限 | `{"type":"error","error":{"type":"quota_exceeded","message":"…","points":{"used":N,"limit":N,"remaining":N},"usageUrl":"…"}}` + `Retry-After` + `X-CC-Points-Reset` |
| 组内直连限制 | `403 {"type":"error","error":{"type":"group_member_restricted","message":"…"},"hint":"…"}` |
| 未知 Key / 未匹配路径 | `404 text/plain "Not found"`（不返回 JSON） |

证据：lib/quota.mjs:259-331（quota 结构化 detail）、server.mjs:3502-3554（点数预检 429）、server.mjs:…（错误分支 3331 附近）。

### 6.2 OpenAI Responses（R）统一错误体

```json
{ "error": { "code": "<code>", "message": "<msg>" } }
```

| `code` | 场景 | 附加字段 |
|---|---|---|
| `no_responses_profile` | 无可用 R 方案 | 503 |
| `invalid_request` | 请求不合法/模型不允许 | 400 |
| `group_member_restricted` | 组内成员直连限制 | 403 |
| `model_not_allowed` | 模型不在白名单 | 400 |
| `rate_limit_exceeded` | 频率/并发/IP 限流 | `Retry-After` |
| `quota_exceeded` | token 额度超限 | `Retry-After`、`points`、`usageUrl` |
| `profile_points_exceeded` | 方案点数上限 | `points`、`usageUrl` |
| `upstream_unavailable` | 上游不可用（熔断/全候选失败） | 503 |
| `upload_budget_exceeded` | 上传预算超限 | 413 |

证据：server.mjs:3199-3303、lib/proxy-core.mjs:434-499、lib/quota.mjs:259-331、points 预检 server.mjs:3502-3554。

### 6.3 配额 429 附加头（两协议共用）

| 头 | 含义 | 规则 |
|---|---|---|
| `Retry-After` | 秒数 | 频率限制 60；并发 1；IP 1；配额按「到次日重置秒数」夹紧（旧版实现，新库保持数值语义） |
| `X-CC-Points-Reset` | 点数下次重置时刻 | 仅点数超限响应携带；格式沿用旧版（ISO 北京时间字符串；⚠️ 待确认具体格式，旧版由 `pointsResetLabel()` 生成） |

⚠️ 预检是「读后放行、无预留」，允许极小幅度超发（旧版行为；REFACTOR-PLAN 建议软模式 ≤0.5%，未改契约前按旧版）。

---

## 7. 超时 / 重试 / 熔断 / failover 矩阵

| 项 | 默认值 | 证据 |
|---|---|---|
| 非流式上游超时 | `timeout=180000ms` | config.proxy.timeout |
| 流式整体超时 | `streamTimeout=600000ms` | config.proxy.streamTimeout |
| 流式 idle | 120000ms | `streamIdleTimeout` |
| 同上游最大重试 | `maxRetries=3`；退避 `min(1000×2^n,10000)±25%` | config.proxy |
| 可重试状态码 | `[429,502,503,504]` | `retryableStatusCodes` |
| 熔断 | 每方案独立；连续 **5** 次失败 → OPEN **30s**；半开最多 **2** 探测；冷却按探测失败 **×2 指数扩张，上限 5min** | lib/circuit.mjs:5-36 |
| 熔断过滤 | 候选列表用 `isAvailable()`（非破坏）；派发前 `allowRequest()` | 同上 |
| 429 限额错误 | **不计熔断失败**，只 failover | 同上 |
| failover 触发 | 候选级预检失败 / 套餐限额类 429（含流内首帧）/ 200 后首帧失败 | lib/proxy-core.mjs:434-499、1256-1425 |
| 熔断状态变化 | 写 `audit_log`；重启清零 | server.mjs |
| 用户并发上限 | `maxConcurrentPerUser=5` | config.proxy |
| 用户频率 | `rateLimitPerMinute=60` | config.proxy |
| IP 频率 | 120 req/min/IP | server.mjs |
| 限流兜底窗口 | `rateLimitFallbackSeconds=120` | config.proxy |

【测试锚点】tests/codex-responses-proxy.test.mjs:402/418/440/506/693（failover、429 分类、限额窗口回组头）。

---

## 8. 粘性会话（sticky session）

**信号顺序**（命中即用，`extractSessionSignal`）：显式会话头 `session-id` / `session_id` / `x-session-id` / `x-claude-code-session-id` → R 协议 `prompt_cache_key` → 首轮内容摘要（`dig:` 前缀）。
- 值截断 128 字符；绑定 key = `协议 | 用户Key | 信号`。
- 默认 TTL `300s`；内存上限 `1000` 条 LRU。
- 仅当候选组头（`candidates[0]`）被选中时保留绑定；failover 到非组头方案时**删除绑定**。
- 证据：server.mjs:2120-2199；【测试锚点】tests/codex-responses-proxy.test.mjs:611-673。
- ⚠️ 多实例下进程内绑定失效（REFACTOR-PLAN 建议一致哈希或 Redis；一期按旧版语义，多实例请用 `state.driver=redis`）。

---

## 9. `/v1/models` 本地合成

```json
{ "object": "list", "data": [ { "id": "<model>", "object": "model", "created": 0, "owned_by": "cc-team" } ] }
```

- 不触上游；ids = `allowedModels`（去 `*`）∪ `modelAliases` 键 ∪ 别名目标。
- 响应头：`content-type: application/json`；`HEAD` 返回同头空体。
- 错误：无方案 404 `profile_not_found`；未知 Key 401 `invalid_api_key`；R 入口无 R 方案 503 `no_responses_profile`；点数方案不可用 403 `points_profile_not_allowed`。
- 证据：server.mjs:3246-3303；【测试锚点】tests/codex-responses-proxy.test.mjs:569。

---

## 10. 错误分类与日志

- 请求日志（旧版）：`logs/requests-YYYY-MM-DD.log` JSONL，字段 `t/user/key/ip/proto/src/model/servedModel/profile/group/groupSource/client/in/out/cache/status/ms/aborted/upB/dnB/att/budget`，保留 30 天（server.mjs:4337-4386）。
- 新库：写入 `usage_events`（`request_id` UUIDv7 幂等），请求日志仅作排障旁路。

---

## 11. gzip 探测与降级

### 11.1 上游请求 gzip（`upstream-gzip.mjs`）

- 模式 `auto`（默认）：仅当 body **≥4096B** 且压缩后更小才发 gzip 请求。
- 上游拒绝该编码 → 先**明文重发一次**（同一上游、不计候选 failover）。
- 连续 **2** 次被拒 → **粘性禁用 6h**（探测恢复）。
- `on`：总是压缩；`off`：从不压缩。
- 证据：lib/upstream-gzip.mjs:46-55、62、205-206。

### 11.2 代理响应 gzip（`api-gzip.mjs`）

- `/api/*` 与页面响应按 `gProxy.apiGzip` 开关决定是否 gzip；`/v1/*` 流式响应**一律不压缩**（SSE 不可压缩中转）。
- ⚠️ 上游 SSE 的 `content-encoding` 必须删除（已解压）；不得向客户端回传 `content-encoding`。

---

## 12. 图片桥（Anthropic image / Responses input_image）

- 仅当方案别名显式 `modelMultimodal:false` 时启用；**本轮新图**交辅助视觉模型转文字后替换为文本块；历史轮图片走 300s 缓存（`image_bridge_cache.hash`）。
- 上限：**8 图 / 12MB**；并发 **4**；单调用 **25s**；总预算 **35s**。
- 失败策略：本轮新图失败 → **整体 400**（不降级丢失图片）；历史图失败 → 写占位文本，请求继续。
- 证据：lib/vision-bridge.mjs:18-552；【测试锚点】tests/anthropic-image-bridge.test.mjs、tests/codex-image-bridge.test.mjs。

---

## 13. Codex remote compact WebSocket

- 入口：`GET /v1/responses`，带 `Upgrade: websocket`（手写 RFC6455，非 library）。
- 帧协议：客户端发文本 JSON 帧 `{"type":"response.create",…}` → 转假 `req` 走同一 `proxyRequest`；上游 SSE 事件逐个包装成 WS JSON 帧回发。
- compact 私有条目（`compaction` / `compaction_summary`）**双向翻译**，客户端不可见差异。
- 约束：一连接同时只处理一帧（`conn._busy`）；文本帧无压缩；单帧上限 **64MB**。
- 错误帧：`{"type":"error","error":{"type":<type>,"code":<code>,"message":<msg>}}`。
- 证据：server.mjs:485-729、lib/ws-server.mjs、lib/compact-bridge.mjs:25-140；【测试锚点】tests/codex-ws-compact.test.mjs、tests/compact-bridge.test.mjs。

---

## 14. 上传预算

- 单请求最多 **8 次**上游 POST（含重试/failover/自愈重发）；
- 累计出网字节 ≤ `max(首次上传字节 × 4, 8MB)`；
- 超限：A 协议 413 纯文本；R 协议 413 `{error:{code:"upload_budget_exceeded",message:…}}`。
- 证据：lib/proxy-helpers.mjs:23-62。

---

## 15. usage 归一与记账

- 归一（server.mjs:3331-3354）：
  - `inp = usage.input_tokens ?? usage.prompt_tokens`
  - `out = usage.output_tokens ?? usage.completion_tokens`（仅给 `total_tokens` 时，差值记为 out）
  - `cacheC = usage.cache_creation_input_tokens ?? 0`
  - `cacheR = usage.cache_read_input_tokens ?? usage.input_tokens_details.cached_tokens ?? usage.prompt_tokens_details.cached_tokens`
  - 全为 0 → `usageHasTokens=false`，**不记账**。
- 计权公式：见 `docs/data-dictionary.md` §1.4；写时冻结（`weighted_tokens`/`billing_weighted_tokens`）。
- 记账事务：`users → usage_daily → usage_model → usage_hourly → usage_daily_model → usage_daily_client → usage_daily_hourly → usage_hourly_model → usage_session`；点数模式再加 `point_usage`（day/week/month 三桶）+ `point_requests`（一条凭证）；每次记账前 `pruneOldDataIfNewDay()`。证据：server.mjs:3369-3462。
- `turn_kind` 判定：lib/proxy-helpers.mjs:117-137（见数据字典 §1.5）。
- `client` 信号：lib/proxy-helpers.mjs:61-100（原文 product token，不白名单校验）。
- 余额/额度读取口径（`checkTokenQuota`，server.mjs:3984-4062）：`used = max(0, SUM(weighted_tokens) - baseline)`；`limit = 用户个人池配额 > 0 ? 个人配额 : 池日限额`，再加当日 `bonus`；`limit <= 0` 视为不限；点数模式忽略个人日配额，只留池护栏。

---

## 16. 接入脚本与页面协议

| 路径 | 方法 | 内容 |
|---|---|---|
| `/api/codex-setup/{key}`、`/api/codex-setup-win/{key}` | GET | `text/plain` 脚本，正文含完整虚拟 Key；仅 Key 有效时 200，否则 **404 + `#` 注释正文**（没有 401） |
| `/api/claude-setup/{key}`、`/api/claude-setup-win/{key}` | GET | 同上（Claude Code 版） |
| `/setup`、`/setup/{key}` | GET | HTML 接入页；`/setup/{key}` 按 Key 状态显示 ok/invalid/no-profile |
| `/usage/{key}`、`/my-usage` | GET | HTML 用量页（公共，Key 自证）；无效 Key 404 整页 |
| `/wiki`、`/wiki/*` | GET | 免登录 docsify 手册；`/wiki` → 301 `/wiki/`；`?scope=member` 切成员版侧栏 |
| `/health` | GET | 公共健康检查（旧版 `{status,uptime,activeConnections,upstream,circuitBreaker}`；新库补 `/readyz`） |

- Host 头校验：`^[A-Za-z0-9._:\-\[\]]+$`，否则回退 `localhost:<port>`；scheme 取 `x-forwarded-proto`；脚本不设 `Cache-Control`。
- 证据：server.mjs:8542-8636、lib/claude-setup-script.mjs、lib/codex-setup-script.mjs、lib/pages.mjs。

---

## 17. MCP 协议（/mcp）

- 无状态 streamable HTTP JSON-RPC 2.0：每个 POST 独立，无会话、无 SSE（GET → 405）；仅成员 Bearer/MCP Key 可访问。
- 方法：`initialize`（返回 `protocolVersion`、`capabilities:{tools:{},resources:{}}`、`serverInfo:{name:"cc-team",version:"1.0.0"}`）、`ping`、`tools/list`、`tools/call`、`resources/list`、`resources/read`、`notifications/*`（→ 202 空体）。
- 错误码：坏 JSON `-32700`；未知方法 `-32601`；`resources/read` 未知 uri `-32602`；不支持 batch。
- `tools/call` 业务失败：**HTTP 200 + `isError:true`**（不是 JSON-RPC error）。
- 9 工具（评审 3 个仅 `canTrigger` 可见，普通 Key 只看到 6 个）：`my_quota`、`price_list`、`check_in`、`request_quota`、`my_usage`、`leaderboard`、`code_review_list`、`code_review_trigger`、`code_review_findings`。
- 请求体上限 100KB。
- 证据：server.mjs:225-330；接口形状见 `contracts/openapi/openapi.yaml` 的 `/mcp`。

---

## 18. 默认值速查（新后端配置键 ↔ 旧版默认）

| 配置键 | 默认 | 归属 |
|---|---|---|
| `proxy.timeout` | 180000 | 非流式上游 |
| `proxy.streamTimeout` | 600000 | 流式整体 |
| `proxy.streamIdleTimeout` | 120000 | 流式 idle |
| `proxy.maxRetries` | 3 | 同上游重试 |
| `proxy.retryDelay` | 1000 | 退避基数 |
| `proxy.retryableStatusCodes` | `[429,502,503,504]` | 重试状态码 |
| `proxy.maxConcurrentPerUser` | 5 | 用户并发 |
| `proxy.rateLimitPerMinute` | 60 | 用户频率 |
| `proxy.rateLimitFallbackSeconds` | 120 | 限流兜底窗口 |
| `proxy.stickySessionTtlSeconds` | 300 | 粘性会话 |
| 熔断阈值/冷却/半开/上限 | 5 / 30s / 2 / 5min | 每方案 |
| IP 频率 | 120/min | 全局限流 |
| 上传预算 | 8 次 / max(首传×4,8MB) | 单请求 |
| 图片桥 | 8 图 / 12MB / 并发 4 / 25s / 35s / 失败阈值 3 / 冷却 30s | 方案级 |
| 点数 | 1 点 = 10000 计权 token；预算上限 1e7；缓存读 0.1；缓存写 0.01 | pointSettings |
| 请求日志 | 30 天 | 非 DB |
| SSE prelude | 64KB | 缓冲上限 |

---

## 19. 待确认项（与 Lead 对齐）

1. **`X-CC-Points-Reset` 精确格式**：旧版由 `pointsResetLabel()` 生成（北京时间的展示标签），是否作为公开头保持原样字符串（本契约暂按 `string` 记录，未在 OpenAPI 中约束格式）。
2. **错误体统一**：REFACTOR-PLAN D9 决定一期保持两协议各自形状；新库是否在 `/api/v1/*` 管理面用统一 `{error:{code,message}}`（契约已按目标形状描述，但旧版 `/api/*` 仍是 `{error:"中文文案"}`，过渡期以旧版为准）。
3. **`retry429Mode`**：旧版支持 `retry-after` 模式（Retry-After>20s 不重试），是否保留为公开配置；新 OpenAPI 未暴露该键，属内部行为。
4. **图片桥失败策略**：新图失败整体 400 是否保留（REFACTOR-PLAN 建议保留）。
5. **WS compact**：REFACTOR-PLAN 建议保留现有实现（RFC6455 手写 + SSE↔WS 翻译），新后端是否一期实现「待确认」（OpenAPI 已标 101 描述）。
6. **`accept-encoding` 剥离**：是否恢复透传（旧版剥离是为 gzip 自管）；一期保持剥离。
7. **`usage_events` 记账**：新库若先落事件后聚合，需保证与 `/v1` 响应同一事务提交顺序（当前契约按旧版同步记账描述）。
