# 代理与调度机制

本页解释请求转发层**怎么重试、怎么限流、怎么熔断、怎么调度**。配套阅读：[配额与计费机制](mechanism-quota.md)。

## 超时与重试

参数（设置页 → 全局配置 → 超时 & 重试）：

| UI 名称 | config 字段 | 默认值 | 保存范围 | 作用 |
|---|---|---|---|---|
| JSON 请求超时 | `proxy.timeout` | 180,000ms（3 分钟） | 10s–10min | 非流式上游超时 |
| 流式请求超时 | `proxy.streamTimeout` | 600,000ms（10 分钟） | 1min–30min | 流式 socket 级兜底超时 |
| 最大重试次数 | `proxy.maxRetries` | 3 | 0–10 | 非流式**同一上游**重试次数 |
| 重试基础延迟 | `proxy.retryDelay` | 1000ms | 100ms–30s | 指数退避基数 |
| 可重试状态码 | `proxy.retryableStatusCodes` | 429, 502, 503, 504 | 数字列表，非法项丢弃 | 命中才同上游重试 |
| 流式空闲超时 | `proxy.streamIdleTimeout` | 120,000ms | ⚠️ **无 UI** | 流内多久没数据判死，0 = 关闭 |
| 粘性会话 TTL | `proxy.stickySessionTtlSeconds` | 300s | ⚠️ **无 UI** | 0 = 关闭 |
| 限流回退秒数 | `proxy.rateLimitFallbackSeconds` | 120 | ⚠️ **无 UI** | 上游 429 无恢复信息时的兜底窗口 |
| 上游请求压缩 | `proxy.upstreamRequestGzip` / `profiles.*.requestGzip` | auto（探测） | — | 探测通过才压缩，失败自动回退明文；详见[上游请求体压缩](#上游请求体压缩) |
| 上传预算次数（预留） | `proxy.uploadBudgetAttempts` | 8 | — | Go 版保留配置项，计数尚未接入（见[单请求上传预算](#单请求上传预算)） |
| 上传预算倍数（预留） | `proxy.uploadBudgetBytesMult` | 4 | — | 同上 |
| 客户端响应压缩 | `proxy.responseGzip` / `CC_PROXY_RESPONSE_GZIP` | 开启 | — | `/api/*`、SPA、`/v1/*` JSON 与 **SSE** 均按客户端 `Accept-Encoding` gzip；静态资源预压缩；GET JSON 带 ETag/304 |

> ⚠️ 「无 UI」字段设置页没有输入框，**必须手改 `config.yaml`**；经设置页保存配置会热切换到新配置，直接改文件需重启进程。`retry429Mode` 在 Go 版没有配置入口（Deps 字段预留，恒按指数退避）。

进程级：服务自身超时 = max(流式, JSON) + 60 秒；请求体上限 50MB。

### 重试算法（仅非流式）

```text
attempt = 0 .. maxRetries:
  延迟 = retryDelay × 2^attempt（封顶 10s）± 25% 随机抖动
```

旧版还支持 `retry429Mode = "retry-after"`（**Go 版尚未接配置入口，恒按指数退避**；以下是待补齐的目标语义，只影响频率类 429 的等待节奏，套餐判定/failover 语义一行不动）：

```text
频率类 429 且上游带 Retry-After 头:
  waitMs = clamp( max(Retry-After, 指数退避), 1s, 20s )   # 尊重服务端但设上限
  Retry-After > 20s:
    不再持着 MB 级请求体原地空等 —— 429 原样透传给客户端(带原 Retry-After 头)，
    交给 CLI 自带的指数退避；粘性会话保住，上游缓存前缀不浪费
```

什么情况才走「同上游重试」（判定顺序）：

1. 上游 429 且正文命中**套餐耗尽**特征 → 抛给 failover **换方案**，不原地重试
2. 上游 429 且命中**频率限速**特征（如「速率限制」「too many requests」）→ 突发限速，走重试路径**原地重试**
3. 状态码 ∈ 可重试列表 → 退避重试
4. 网络异常/超时 → 记熔断失败 + 退避重试

重试全部耗尽：超时 → 504，其余 → 502。重试过的响应带 `x-proxy-retry: <次数>` 响应头。

> ⚠️ **流式请求没有网络错误重试**——单次尝试，失败直接抛给 failover 换下一个方案（流已经开始就没法安全重放）。唯一的例外是「工具调用自愈重发」，最多 1 次且不占重试额度。

### 流式请求的三层防护

1. **HTTP 429**：先缓冲完整错误体、**不给客户端写任何字节**；判定为套餐限 → 无缝切下一候选方案（客户端无感）；判定为突发限速 → 原样透传 429
2. **HTTP 200 但流内报错**（SSE 首帧是 `response.failed` / `error`）：响应头发出前最多缓冲 64KB 预备区；对失败帧做同样的 429 分类，命中则切方案
3. **空闲看门狗**：每个上游数据块到达都会重置计时器，`streamIdleTimeout`（默认 2 分钟）内无数据即断开上游；响应头已发出的场景直接截断 SSE

## 流量控制

| 限制 | 默认值 | 实现 | 超限 |
|---|---|---|---|
| 每用户并发 | 5（1–50） | **每用户全局计数，不分方案**；请求结束（含客户端提前断开）即释放 | 429 `concurrency_exceeded`，Retry-After: 1 |
| 每用户频率 | 60 次/分钟（1–600） | 60 秒**滚动窗口**（保留最近 60s 的时间戳） | 429 `rate_limit_exceeded`，Retry-After: 60 |
| IP 限流 | 120 次/分钟（`proxy.ipRateLimitPerMinute`，可配；代码默认 120） | 同上滚动窗口 | 429，Retry-After: 60 |
| 登录尝试 | 5 次失败锁 15 分钟 | 针对后台登录接口 | 锁定期拒绝 |

## 客户端响应压缩（下行）

Go 版**内置**，无需再依赖反向代理：

- 开关：`proxy.responseGzip`，默认 `true`；也可用环境变量 `CC_PROXY_RESPONSE_GZIP=false` 关闭。
- 控制面：`/api/*`、`/wiki/`、`/metrics`、`/readyz` 等 JSON/文本响应，客户端带 `Accept-Encoding: gzip` 且正文 ≥512B 时用 `BestSpeed` gzip，并加 `Vary: Accept-Encoding`。
- 数据面：非流式 JSON 同样压缩；**SSE 也压缩**——按事件写入独立 gzip 流，每个事件 `Flush`，首字延迟不变；`text/event-stream` 不设 `Content-Length`（chunked），Node/undici、浏览器 fetch、Rust reqwest 都会自动解压。上游本身返回压缩内容而客户端不接受时，网关按 identity 转发。
- 静态资源：构建产物预生成 `.gz` 侧车，命中 `Accept-Encoding` 直接返回；`Cache-Control: public, max-age=604800, immutable` + `Vary`。
- ETag/304：GET JSON 生成弱 ETag，`If-None-Match` 命中返回 304（0 字节）。列表排序做了确定性处理，避免「看着没变但 ETag 变了」导致永远 200。
- 实测收益（同一账号、同一份数据）：`/api/stats` 208,346B → 33,570B（-83.9%）；mock SSE 400 事件 69,166B → 5,137B；`/api/stats` 第二次轮询命中 304，0 字节。

## 上游请求体压缩

**为什么值得做**：Claude Code 每轮把全量上下文重放给上游，请求体是出网大头（几百 KB ~ 几 MB），gzip 通常能省 70%~85%。但上游是否接受 gzip 请求体**没有契约**，必须按方案探测：

| 上游（实测） | gzip 请求体 | 明文 |
|---|---|---|
| 智谱 GLM `/api/anthropic` | **400** `{"detail":"There was an error parsing the body"}` | 200 |
| DeepSeek Anthropic 兼容端点 | **400** `Failed to parse the request body as JSON` | 200 |

**机制**（每方案独立，默认 `auto`）：

1. 模式：`proxy.upstreamRequestGzip = auto|on|off`（默认 auto）；`profiles.<名称>.requestGzip` 可单方案覆盖。
2. auto 且结论未知时，**当前请求一律明文**（不阻塞、不重试），后台异步发一个 gzip 压缩的 `max_tokens=1` 探测 ping（超时 8s，全局最多 4 个并发探测）：
   - `200` 且响应体不是 error 结构 → `ok`，粘性 6 小时，之后请求压缩；
   - `400/413/415/422` 且报文命中编码/解析失败指纹（含 `error parsing the body`）→ `no`，粘性 6 小时，期间明文；
   - 其它（429/5xx/网络错误）→ `unknown`，10 分钟后重探，期间明文。
3. 进程启动时后台预热所有 auto 方案的探测，首个真实请求通常已能拿到结论；每方案每 6 小时最多探测一次。
4. 多实例部署：结论写共享 state（Redis），探测用 `SetNX` 租约，避免每个副本各探一次。
5. **兜底（不依赖探测）**：任何请求只要用了 gzip，而上游返回 400/413/415/422，就在同一个客户端请求内透明改发明文重试一次，并把该方案粘性禁用 6 小时。即使探测判断错误、或上游行为变化，用户也不会看到 400。
6. 性能：热路径只读进程内缓存（30 秒），命中约 67ns、0 分配；缓存过期才读一次共享 state，避免每请求打 Redis。
7. `<4KB` 不压缩（收益盖不过 CPU/头开销）；入站请求已带 `Content-Encoding` 时原样透传。

⚠️ 注意：
- 探测是真实上游请求（max_tokens=1），但只读状态码、不记账、不计点数；按次计费的上游成本可忽略。
- `on`（强制压缩）仍服从「已记录 no」的粘性禁用——安全优先。
- 上游返回 4xx 时，网关的透明重试对客户端不可见；只有当明文重试仍失败时才把原始 4xx 透传。

**实测开销**（本机基准，不涉及真实计费）：

| 项 | 数值 |
|---|---|
| 压缩决策（auto，缓存命中） | 67 ns/op，0 alloc |
| 压缩决策（强制 on） | 35 ns/op，0 alloc |
| 64KB 请求体压缩 | 14.3 µs（≈4.5 GB/s），1 次分配、约 300 B |
| 512KB 请求体压缩 | 107 µs，1 次分配、约 2.2 KB |
| 池化前（同基准） | 64KB 55.6 µs / 815 KB；512KB 150 µs / 818 KB |
| SSE 流式 gzip 从 level 6 改 BestSpeed | CPU 125.7 µs→94.0 µs（-25%），压缩比 31.48x→31.37x（-0.35%） |

## 单请求上传预算

**为什么**：重试（同上游最多 4 次）× failover（默认组 3 候选）× 自愈（1~3 种）的最坏链，可把同一个 MB 级请求体上传 **6~12 遍**——上游故障时段的出网放大主要来自这里。预算给「一个逻辑请求的全部上传」设上限，超限直接 503 交给客户端 CLI 自带的指数退避。

**算式**（两个上限任一超限即触发，目标语义）：

```text
次数上限: egress.att ≥ uploadBudgetAttempts        (默认 8, 0=关闭)
字节上限: egress.up + 本次字节 > max(首传字节 × uploadBudgetBytesMult, 8MB)
                                            (默认倍数 4)
```

> ⚠️ **Go 版当前尚未接入上传预算计数**：`proxy.uploadBudgetAttempts` / `uploadBudgetBytesMult` / `uploadBudgetMinBytes` 配置项保留（默认 8 / 4 / 8MB），但网关不会累计上传次数与字节，因此**不会主动返回 503 `upload_budget_exceeded`**。上游/前置代理返回的 413 属于另一类限制。

## 熔断器状态机

每个方案一个熔断器（参数在设置页「流量控制」里）：

| 参数 | 默认 | 范围 |
|---|---|---|
| 熔断失败阈值 `circuitBreakerFailures` | 连续失败 **5** 次 → 熔断 | 1–50 |
| 熔断冷却时间 `circuitBreakerCooldown` | 30 秒 | 1s–5min |

```text
CLOSED（正常）─ 连续失败 ≥ 阈值 → OPEN（熔断）
OPEN ─ 冷却到期后放探测 → HALF_OPEN（半开）
HALF_OPEN ─ 探测成功（并发上限 2 次）→ CLOSED
HALF_OPEN ─ 探测失败 → 冷却翻倍后继续 OPEN
```

- **指数退避公式**：`冷却 = min(30s × 2^连续探测失败次数, 5 分钟)`——即 ×2 递增、封顶 8 倍 / 5 分钟；探测成功清零
- 熔断中的方案**自动退出 failover 候选**，恢复后**自动回到候选列表**——全程无需手工重置
- 设置页/方案中心显示熔断状态与「距下次探测秒数」
- 注意：状态码 <500 一律记为成功（4xx 不算上游故障）；≥500 才累计失败

## 上游套餐限流记忆（429 ≠ 熔断）

上游 429 被判定为**套餐耗尽**时（见 [FAQ 决策表](faq.md#收到-429-了到底是什么限制)），方案被标记限流并**记住恢复时刻**：

```text
恢复时刻优先级：
1. 正文里的重置时刻（中文「限额将在 2026-09-16 20:00 重置」或英文 "reset at ..."，
   英文报文缺时区时默认按北京时间解析）
2. Retry-After 响应头（钳制到 15 秒–600 秒——5 小时级套餐窗口下分钟级估值不可信）
3. 兜底：120 秒（rateLimitFallbackSeconds）
```

- 限流状态**持久化到数据库，重启不清除**；到期**惰性恢复**（检查时发现过期即删，无定时器），写一条「自动恢复参与 failover」审计
- 与熔断互相独立：限流有已知恢复时刻，熔断靠探测恢复
- 全组方案都限流时，客户端收到 429：`所有可用方案均已限额，最早 {时刻} 恢复。`
- 设置页「数据管理 → 清除限流状态」可手动解除

## failover 与组头回切

候选列表 = 生效组成员的定义顺序，经过滤后逐个尝试：

```text
过滤掉：限流标记中的 / 熔断中的 / 用户无权的 / 无 runtime 的
      → 粘性会话把绑定的方案重排到队首（见下节）
      → 逐个尝试；最后一个候选失败才把它的错误返回给客户端
```

**「用户无权」的过滤与门口宽门**（成员只配了部分方案的真实 Key 是常态）：

- 候选构建跳过该用户**没有真实 Key 的方案**，落到他有 Key 的方案上——「组里有他不能用的方案就自动跳过」就是这条过滤
- 默认入口（`/v1`、`/v1/responses`）的组头对该用户无权时**不在门口拦下**：只要生效组里还有任何一个他能用的方案就放行进门，跳过交给候选过滤。组头不是门槛，组里「有没有他能用的方案」才是
- 整个生效组没有一个他能用的方案 → 门口 403：`当前入口的方案组里没有你可用的方案，请联系管理员为你的 Key 分配至少一个组内方案`（未知 Key、禁用、过期各有自己的原因文案，不被这条覆盖）
- `/v1/models` 探测同一口径：按组顺序找第一个该 Key 能用的方案出模型目录；组里有 Responses 方案但全组不可用 → 401「方案组里没有你可用的方案」，组里根本没有 Responses 方案才是 503
- 后缀直连（`/方案后缀/...`）不宽：直连哪个方案就得有权用哪个方案

### 点数成员后缀直连（allowDirectConnect）

组内方案默认被「限制直连」守卫挡住：成员带 `/后缀/` 访问默认组/调度组成员时返回 403 `group_member_restricted`。方案级开关 `allowDirectConnect`（设置 → 方案配置 → 允许点数成员直连，默认关）为该守卫提供**仅点数计费成员**的豁免：

```text
直连放行 = 请求带后缀
        且 成员正在使用点数预算（pointsMode=true）
        且 目标方案 allowDirectConnect=true
额度池成员即使方案勾选也仍 403；协议匹配、canUseProfile、
点数准入（points_profile_not_allowed）与方案点数上限检查都不豁免。
```

- 典型用法：点数成员同时开 Claude Code 与 Codex，各自把 baseURL 配成 `/<方案后缀>/` 与 `/<方案后缀>/v1`，互不挤占组调度。
- 端点仍受「支持点数计费」约束：取消该勾选的方案不能被点数成员直连；已达方案点数上限时直连请求返回 429 `points_profile_limit`。

**虚拟 Key 绝不外漏**（三道闸，层层兜底）：

1. 候选过滤把无权成员挡在列表外（上面第一条）
2. 全部候选被健康过滤掉后的兜底，**只在组头对该用户有权时**兜——组头无权时按空候选原因返回：全被限流/熔断时 429（`当前方案组里可用的方案都被上游限流，最早 … 恢复；这不是你的额度池已用完。` 或熔断提示）；点数成员找不到点数方案、调度组内无可用授权、协议不匹配时 403 并给出对应说明。后端会写一条 `gateway no usable profile` 日志，带每个被跳过方案的过滤原因。无权组头被兜底推出去只会把虚拟 Key 发往上游
3. 派发前的最后硬闸：非超级用户在某候选上取不到真实 Key 时，该候选直接按 403 失败，绝不把虚拟 Key 发往上游（超级用户无 Key 走借用路径，方案一个 Key 都没有时同样拒绝）

**组头回切**的完整语义：

- 组头不可用（限流/熔断）→ 流量由组内下一位**代答**，记一条「failover 切换」（附原因）
- 组头恢复 → 流量**自动切回**组头，记一条「组头恢复接管」
- 一次持续故障只产生一对「切换 + 恢复」记录（状态对比去重，不是每请求一行）
- 全部候选不可用时的兜底：回退到默认入口的基础组头——**宁可服务也不轻易 429**（仅限该用户对组头有权；无权时见上面第 2 道闸，明确 429）

⚠️ **「由别的成员服务」不等于「组头坏了」**：只有组头**真的**被限流或熔断才记「failover 切换」并推告警。以下情形组头是健康的，跳过它属于正常路由，**既不留痕也不推送**：

| 情形 | 说明 |
|---|---|
| 该用户对组头没有真实 Key | 新用户只配部分方案是常态（见上面「用户无权的过滤」） |
| 请求的模型不在组头的白名单 | 换到允许该模型的成员 |
| 组头对该用户的额度用尽 | 候选级额度闸跳过后落到下一位 |
| 粘性绑定 / 调度换组把别的成员排到前面 | 组头健康，只是顺序变了 |

这条区分是必要的：若把上述情形也记成「组头不可用」，它就会与「组头恢复接管」交替成对——**无权用户与有权用户交替请求时，每一对都推一封网关告警**（生产症状：没给某人配某方案的真实 Key，却反复收到该方案的「切换」通知）。

## 粘性会话（缓存亲和）

两协议都是「无状态重放」：每轮把全部对话重发一遍。如果同一个会话的请求被打到不同方案，上游的 prompt 缓存全部冷启动、全额重付。粘性会话就是让**同一会话粘在同一个方案上**。

| 项 | 值 |
|---|---|
| TTL | 300 秒（每轮成功服务即刷新；0 = 关闭）|
| 存储 | 进程内存，上限 1000 条（LRU），**重启即失**；设置页可手动清除 |
| 范围 | 只对协议默认入口（`/v1`、`/v1/responses`）生效；`/后缀` 直连不参与 |

**会话怎么识别**（三级优先）：

1. 请求头 `session-id`（Codex 实际发的是这个连字符形式）/ `session_id` / `x-session-id` / `x-claude-code-session-id`
2. 请求体 `prompt_cache_key` 字段
3. 首轮消息摘要：取（system/instructions + 第一条消息）做 sha256 前 16 位（键名排序后序列化，客户端键序不同不影响）——重放式协议首条消息跨轮不变，所以稳定

**绑定与回切**：

- 会话由**生效组头**服务 → 刷新绑定（保持亲和）
- 会话由 failover 备选代答 → **删除绑定**——组头一旦恢复，对话自然回到组头，不会钉死在备选上
- 可用性永远优先于亲和：绑定的方案限流/熔断时，正常走 failover

## 方案组调度求值

**没有定时器**——每个请求进来实时求值一次「此刻该用哪个组」，跨时间边界无需任何 reload。

```text
1) 成员手动首选（请求方案，仅点数模式且管理员开启自选）→ 该方案单点生效
   ⚠️ 首选方案不可用时直接报 409，不回落组调度
2) 手动指定（override）存在且未到期 → 生效
3) 否则：按数组顺序找第一条命中的时间规则（星期 × 时段匹配）→ 组非空才生效
   ⚠️ 组为空则继续找下一条规则，而不是跳回基础组
4) 兜底：基础组 @base
```

**基础组是哪个组**：基础组不是单独配置的第四种组，而是该协议的**默认方案组**——Anthropic 用「默认方案组」（`defaultProfileGroup`），OpenAI/Codex 用「Responses 方案组」（`responsesProfileGroup`）。规则表为空、或当前时刻没有任何规则命中时，就落回基础组，所以设置页显示「生效：基础组」是正常状态，不是异常。

**手动首选的优先级最高**：只要在「我的用量 → 请求方案」里选了方案，且属点数模式、管理员允许自选，后续 `/v1` 默认入口请求只走该方案（`/<后缀>/` 显式入口不受影响）；改选后立即清掉该协议的粘性绑定，下一个请求生效。

**规则匹配细则**：

- 星期按北京时间判定；**跨午夜窗口归开始日**——「周六 22:00–周日 02:00」在周日 01:00 命中（属周六的规则），周五 01:00 不命中
- `start:end` 配置缺一端、两端相同、时间非法 → **整条规则丢弃**（绝不静默变全天）
- 星期一个都没选 → 规则判非法，同样丢弃
- 规则表为空时功能完全惰性，恒为基础组

**手动指定的到期时刻** = 下一个会**改变生效组**的时间边界（比较的是组名，两条规则同组不算切换）；没有任何翻转边界时退到下一个北京时间零点——**绝不永不过期**。到期收回不是定时器，而是每请求求值时发现过期自然失效。

**下次切换时刻**的算法：扫描未来 8 天内所有规则的起止分钟 + 每天零点，取最早的「生效组名真正改变」的时刻——这就是调度视图里「下次切换时刻」和手动指定到期时间的来源。

## WebSocket 通道（Codex remote compact）

remote compact（会话压缩）是 Codex 的私有服务端压缩协议：客户端对 `wire_api="responses"` 的通道先探测 **WS upgrade**（GET + `Upgrade: websocket`），404 则回落 HTTPS POST+SSE——所以 WS 与 HTTP 并存，互不影响。网关在 `/v1/responses`（含方案后缀路径）上接住 upgrade：

- **鉴权在握手时**：`Authorization: Bearer` / `x-api-key`（也支持 `?key=` 查询参数，给设不了自定义头的 WS 客户端），拒绝时向 socket 写普通 HTTP 401/403 后断开
- **一帧一请求**：连接建立后等客户端发一帧 `response.create` JSON（帧体 = 标准 Responses 请求），合成一次**普通 POST** 走完整代理链路——鉴权、配额、failover、用量记账全部复用；一条连接同时只跑一帧（忙则回 `connection_busy` 错误帧）
- **事件回传**：上游 SSE 的每个 `data:` 事件 JSON 作为 WS 文本帧逐个回传（`event:` 行/空行/`[DONE]` 不传）；错误统一归一化为 `{type:"error",error:{…}}` 帧
- **断开即取消**：WS 客户端断开而请求未完成时，代理的客户端中断路径（markClientAborted）会销毁上游请求
- **帧格式（经 codex CLI 0.145 真机抓帧验证）**：客户端帧为顶层 `{"type":"response.create","model":…,"input":…,"tools":…}`——**平铺**的 Responses 请求体加一个 `type` 标记（非嵌套 `response:{}`）；网关剥掉 `type` 后按普通请求转发。服务端回帧 = 每个 SSE `data:` 事件的 JSON 原文
- **连接复用**：codex 在同一 WS 连接上用 `previous_response_id` 续会话多轮；打开连接时会先发一个 `input:[]` 的 warmup 空请求。⚠️ 部分第三方端点（如 DeepSeek）无状态且**拒绝空 input** —— 网关会自动注入占位（见下方「上游兼容自愈」），`previous_response_id` 则被这类端点静默忽略（上下文靠客户端全量回放历史，属该端点特性）
- **通道选择**：provider 声明 `supports_websockets = false` 时 codex 全程走 HTTP（含 compact）；声明 `true`（或内置通道未声明）时对话与 compact 都走 WS。本网关生成的 ccteam provider 模板保持 `false`（主对话走 HTTP 更成熟），WS 通道服务内置通道的 compact
- **compact 条目合成与回放翻译（Go 版已实现，`internal/gateway/compact.go`）**：客户端要求压缩响应里**恰好一个** `type:"compaction"` 输出条目（`encrypted_content` 必填、是不透明载荷），而第三方 Responses 兼容端点（火山/GLM/DeepSeek）不实现这个 OpenAI 私有类型，只回普通 `message` —— 客户端随即报 `remote compaction v2 expected exactly one compaction output item` 并中止压缩。网关做双向翻译：
  - **识别**：请求 `input` 末尾带 `{"type":"compaction_trigger"}` 即压缩请求（codex-rs 快照实证的固定标志）
  - **响应侧**：把响应里第一个带文本的 `message` 条目合成为 `{"type":"compaction","id":"cmp_<hash>","encrypted_content":"ccteam1:<base64 摘要全文>"}`；`output_item.done` 事件与 `response.completed.output[]` 用**同一条目**（同 id/载荷）。上游本身返回真 compaction 条目时一律原样透传，不再合成第二个
  - **请求侧**：客户端把压缩条目存进历史、后续轮次原样回放时，网关把该条目翻译回带摘要原文的 `message` 再发上游（`ccteam1:` 前缀可解出原文；外部载荷——例如真 OpenAI 的——翻译为占位文本「更早的上下文已压缩」）
  - ⚠️ 合成载荷只有本网关能解：会话中途从第三方方案切到真 OpenAI 方案时，旧压缩项的摘要会退化为占位文本（跨厂商压缩语义本就不可移植）
  - 该变换只在 WS 通道的响应侧生效（当前 codex 的 remote compact 只走 WS）；请求侧回放翻译在 HTTP 与 WS 两条通道都生效
- 传输层是手写的最小 RFC6455 实现（`internal/gateway/ws.go`，纯 text 帧、无压缩），零新依赖；握手已被真实 codex 客户端验证（sec-websocket-accept 计算正确）

## 上游兼容自愈（400 转可服务）

主动兼容：方案表单的「工具模式兼容」三态（`profile.toolPatternCompat`）决定是否在**转发前**剔除 JSON Schema 里第三方上游不接受的正则特性——`auto`（默认）：仅 Anthropic 协议且上游域名不是 `api.anthropic.com`/`*.anthropic.com` 时剥离；`always`：总是剥离；`off`：不主动剥离，只保留下面的 400 自愈。剥离只动 `tools[].input_schema` / `tools[].parameters` 的 `pattern`，不影响其他字段。

第三方兼容端点常对同一份 OpenAI/Anthropic 请求有更严格的校验，网关在**确凿命中特定错误文案**时自动修体重发一次（每次请求至多一次，不叠加、不自旋），把用户看不到的兼容问题就地消化：

| 自愈 | 触发 | 修法 | sticky |
|---|---|---|---|
| tool pattern | 400 文案指向上游不接受某类正则 | 剔除 tools 里的 lookaround pattern 重发（`internal/gateway/heal.go` 的 `healToolPatterns`） | `toolPatternsActive` |
| thinking 回传 | 400 含 `content[].thinking … must be passed back` | 去掉请求顶层 `thinking` 字段并清理历史 thinking 块重发（`internal/gateway/heal.go` 的 `healThinkingPassback`） | 无 |
| 空 input | 400 含 `Input items array must not be empty` | 给空 `input` 注入占位 message 重发（`internal/gateway/heal.go` 的 `healEmptyInput`） | `requiresInputItems` |

> **Go 版说明**：Codex remote compact v2 的 `compaction` 双向翻译已实现（`internal/gateway/compact.go` + `ws.go`）：请求侧把历史 compaction/compaction_summary 转成摘要 user message，响应侧在 `output_item.done` 与 `response.completed.output[]` 合成同一个 `compaction` 条目（上游已有真条目时原样透传）；自愈链见 `internal/gateway/heal.go`（tool-pattern → thinking 回传 → 空 input，顺序尝试，一次尝试只消耗 1 次重试额度）。

- **sticky 的含义**：被该上游实际拒绝过一次后，网关记住「这个上游有此要求」，此后同类请求**直接**按修好的形态发出，不再吃一次 400 往返；配置重载即清零重学（若上游升级后不再严格，行为自动回退）
- 自愈发生时会打 `[自愈] …` 日志；**未命中**的 400 一律原样透传给客户端，并进「错误记录」（带方案与模型，便于定位是哪个上游的问题）
- 空 input 自愈只对**真的拒绝它**的上游生效（GLM/火山等容忍空 input 的端点行为不变）；注入的占位请求会让上游生成一小段回复并照常计入用量——这是真实开销，如实记录

## 相关页面

- [方案组调度](schedule.md) — 调度功能的操作入口
- [设置页](settings.md) — 各参数的配置位置
- [配额与计费机制](mechanism-quota.md) — 请求检查流程中「配额」一道门的细节
