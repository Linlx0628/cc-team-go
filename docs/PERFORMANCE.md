# 出网带宽与请求链路性能优化

本文记录 CC Team Go 网关在「外网出网占用过高、整机变慢」问题上的诊断、修复与量化结果。
对应提交：`perf(egress): 客户端响应 gzip（JSON/SSE）、控制面 ETag/304、静态资源预压缩与稳定列表排序`。

## 1. 诊断结论

旧版 Node 与 Go 重构版存在同一类结构性浪费，且都不是「语言慢」，而是**字节数**问题：

| # | 现象 | 根因 |
|---|------|------|
| 1 | 数据面每个 SSE / JSON 响应都是明文 | 网关转发时把 `Content-Encoding` 当作 hop-by-hop 丢弃，同时剥离上游 `Accept-Encoding`，客户端永远收到 identity |
| 2 | 管理后台轮询把整份快照反复传输 | `/api/stats` 单次约 208 KB（1000 成员规模可达 MB 级），30s 一刷，且无 ETag / 304 |
| 3 | 每次进入后台都重新下载全部前端资源 | 静态文件没有 gzip，`/assets/*.js` 直接 242 KB 原样输出 |
| 4 | 上游请求体大、连接复用不足会叠加慢 | 大 prompt 每轮上传；连接池若默认值过低会频繁 TLS 握手 |

对一台同时跑多个服务的机器，1、2、3 会持续占满出口带宽，表现为「所有服务都慢」。因此修复优先级是
**减少字节数 + 让重复请求变成 304 + 复用到上游的连接**，而不是换语言或加机器。

## 2. 已实施

- **数据面响应压缩**（`internal/httpzip` + `internal/gateway`）：
  - 非流式 JSON：≥512 B 且客户端声明 `Accept-Encoding: gzip` 时压缩；
  - SSE 流式：按客户端协商压缩，**每个事件 Flush**，保持逐 token 的实时性；
  - 开关：`proxy.responseGzip`（默认开）+ 环境变量 `CC_PROXY_RESPONSE_GZIP`。
- **控制面缓存**（`internal/httpcache`）：
  - GET JSON 计算弱 ETag（内容哈希），支持 `If-None-Match` → `304`（0 字节）；
  - ETag 计算剥离 `generatedAt/serverTime` 等易变字段，避免「数据没变但每次换 ETag」；
  - 所有 profile 列表按 `(suffix,name)` 稳定排序（修复 Go map 随机顺序导致的 ETag 抖动）。
- **静态资源预压缩**（`internal/admin/static.go`）：
  - 启动/首次读取时按 `Accept-Encoding` 预压缩并缓存；
  - 内容哈希资源 `Cache-Control: immutable, max-age=604800`；
  - `index.html` 与所有静态文件支持 ETag / `If-None-Match` → 304。
- **前端条件请求**（`cc-team-vue src/api/client.ts`）：
  - 所有 GET 自动带上次 ETag；`304` 直接复用内存 body；
  - 任意写请求、切换成员 Key、登出会整体失效缓存。
- **上游连接池**（`internal/gateway/gateway.go` `defaultTransport`）：
  - `MaxIdleConns=200`、`MaxIdleConnsPerHost=50`、`IdleConnTimeout=90s`、`ForceAttemptHTTP2=true`，
    避免高并发下反复建连/TLS 握手；`DisableCompression=true` 由网关自行控制编码。

## 3. 量化结果（本机 mock 上游，避免真实计费）

| 场景 | 优化前 | 优化后 | 降幅 |
|------|--------|--------|------|
| `/api/stats`（15 方案/96 天数据） | 208,358 B | 33,693 B（gzip） | **-83.8%** |
| `/api/stats` 轮询（ETag 命中） | 33,693 B | **0 B（304）** | **-100%** |
| 静态 `assets/index-*.js` | ~242 KB | 90,766 B（gzip）+ 7 天 immutable | **-62.5%** |
| `/v1/messages` 非流式（合成大 JSON） | 96,968 B | 673 B | **-99.3%** |
| `/v1/messages` SSE（400 事件合成流） | 69,166 B | 5,137 B | **-92.6%** |
| 12 个控制面 API 合计（dashboard 一次浏览） | 380,756 B | 66,305 B | **-82.6%** |
| 流式首事件延迟 | — | 压缩后仍逐事件 Flush，无额外等待 | 不变 |

> 合成文本重复度高，真实模型输出通常可省 60%–75%（真实代码/中文文本压缩率低于重复串）。
> 关键收益不是单次压缩比，而是**所有持续流量都变小**：SSE 长连接、后台 30s 轮询、静态资源重复下载。

## 4. 与 sub2api / new-api 的做法对照

| 能力 | new-api | sub2api | 本实现 |
|------|---------|---------|--------|
| 面向浏览器的 JSON/HTML gzip | `/api` 与 dashboard 启用 | 前端静态资源压缩 | 数据面 JSON + SSE + 控制面 + 静态全部覆盖 |
| `/v1` 中转流压缩 | 不压缩（避免代理链问题） | 不压缩 | **压缩 SSE/JSON**（HTTP 层透明解压，逐事件 Flush） |
| 条件请求 | 公共 JSON 内容 ETag + 304 | — | 控制面全部 GET + 静态资源 304 |
| 静态资源 | 启动预压缩缓存 + immutable | 预压缩/缓存 | 预压缩缓存 + immutable + ETag |
| 上游连接 | Go 默认池 + 可配 | 240/120 idle + HTTP2 | 200/50 idle + HTTP2 + 90s |
| 请求体解压 | gzip/br/zstd 中间件 | — | 暂未启用（见 backlog） |

说明：new-api/sub2api 不压缩 `/v1` 主要是担心「客户端/中间代理不透明解压」；HTTP 规范里
`Content-Encoding` 由客户端 HTTP 栈透明处理，Claude Code（Node undici）与 Codex（Rust reqwest）
都会自动解压，因此本实现默认开启，且提供 `proxy.responseGzip` 一键回退。

## 5. 部署建议（出口带宽敏感场景）

1. **反向代理再压一次**：Nginx `gzip on; gzip_types text/event-stream application/json; proxy_buffering off;`
   （或直接依赖 Go 侧压缩，避免双重压缩；二选一即可）。
2. **静态资源交给 CDN/Nginx**：`/assets/` 直接由前置代理返回，带 immutable 缓存。
3. **Redis 共享状态**：多实例时 `state.driver=redis`，否则各实例限流/粘性/熔断独立，导致流量分配更差。
4. **连接池与超时**：默认值已针对 100+ 并发调优；若上游为同一域名多 Key，可再调大 `MaxIdleConnsPerHost`。
5. **监控出口**：`cc_team_http_requests_total` 与 `/metrics` 观察 QPS/字节；`egress` 面板看每日出网。

## 6. 后续 backlog（按收益排序）

1. ~~**上游请求体压缩**~~：实测 DeepSeek 等上游拒绝 gzip 请求体（400），不启用；见下文「上游请求体压缩」小节
   （旧 Node 版已有该机制，可移植）。可再省 50%+ 上行，尤其大仓库上下文场景。
2. **SSE 增量统计/日志降噪**：网关日志已按请求写一行结构化 slog（本地 stdout，不占外网）；如接入集中日志，建议按 10% 采样或异步批写。
3. **图表接口按需返回**：`/api/stats` 支持更细 section（已具备），前端已按工作区请求；可进一步把
   `profileDaily` 等大数组改成按需拉取。
4. **上游 HTTP/2 复用验证**：对支持 h2 的上游开启并压测首字节/吞吐。
5. **前端资源拆包**：已试过 vendor + chart.js 手动分包——首屏 gzip 从 151KB 升到 216KB（Rollup 共享压缩被拆散），已回退；正确方向是按路由 lazy（设置/成员页已拆）而非按依赖拆。

## 上游请求体压缩（2026-11-30 实测结论）

结论：**不启用**。我们对真实上游做了最小请求探测（DeepSeek Anthropic 端点，1 token 输出）：

| 请求 | 结果 |
| --- | --- |
| 明文 JSON | 200 |
| 同 body gzip + `Content-Encoding: gzip` | **400** `Failed to parse the request body as JSON` |

说明主流兼容 Anthropic 协议的网关并不解压请求体；旧版 Node 的 `requestGzip=auto` 探针若失败会明文重发并粘性禁用，收益不稳定、还会引入双请求与额外延迟。因此新版保持「上游请求明文、客户端响应压缩」的策略：把带宽优化放在真正占大头的下行（SSE/JSON）与静态资源上。

如未来某上游明确支持 gzip 请求体，可在 `gateway` 出站前按 host 白名单开启（16KB 阈值 + 400 回退一次 + 6h 粘性禁用），默认关闭。

## 量化汇总（2026-11-30 晚，真实数据）

| 路径 | identity | gzip | 节省 |
| --- | --- | --- | --- |
| `/api/stats?section=overview` | 180,482 B | 30,845 B | -82.9% |
| 12 个控制面 API 合计 | 380,756 B | 66,305 B | -82.6% |
| `/v1/messages` 大 JSON（mock） | 96,968 B | 673 B | -99.3% |
| `/v1/messages` SSE 400 事件（mock，合成文本） | 69,166 B | 5,137 B | -92.6% |
| 前端 `index-*.js` | 263,774 B | 90,580 B | -65.7% |
| `index.html` | 1,584 B | 724 B | -54.3% |
| 条件请求（If-None-Match 命中） | 200 | **304 / 0 B** | -100% |

补充：`/metrics` 暴露 `cc_team_http_request_bytes_total` / `cc_team_http_response_bytes_total`，可直接对比上线前后出网；
静态资源 7 天 immutable + 内容哈希，`/assets/*` 二次访问 0 字节；SSE 逐事件 Flush 不攒批。

### SSE 流式场景（`-s`）

同一脚本加 `-s` 用 400 事件的 SSE 响应对比（每事件逐条压缩 + Flush）：

| 指标 | gzip 开 | gzip 关 | 差异 |
| --- | --- | --- | --- |
| 出网字节（20 请求） | **79,260 B** | **1,505,520 B** | **-94.7%** |
| 解码后字节 | 1,505,520 B | 1,505,520 B | 一致 |
| 吞吐（本地 loopback） | 约 200 rps | 约 200 rps | 基本持平 |

说明：SSE 每个事件独立压缩使压缩率略低于整包 JSON，但仍接近 95%；`net/http` + `Flush` 保证事件不被缓冲，客户端 Node/undici、浏览器 EventSource/fetch 均自动解压。

## 可复现压测：客户端响应压缩收益（`scripts/bandwidth-test.sh`）

脚本自动起 mock 上游（约 60KB 中文正文）+ 两个本地实例（`proxy.responseGzip` 开/关），各打 30 请求、并发 6，从 `/metrics` 累计出网字节与 `cc-load` 统计对比：

| 指标 | gzip 开 | gzip 关 | 差异 |
| --- | --- | --- | --- |
| 出网字节（30 请求） | **6,805 B** | 1,084,652 B | **-99.4%** |
| 解码后字节 | 1,080,865 B | 1,080,865 B | 一致 |
| 吞吐（本地 loopback） | 698.7 rps | 770.1 rps | -9.3%（压缩 CPU 成本） |

结论：下行文本/JSON 是出网占用的绝对大头，开启响应压缩收益接近两个数量级；CPU 代价在本地 loopback 上约 9%，真实跨公网场景网络收益远大于该损耗。

复现：`make bandwidth`（等价 `./scripts/bandwidth-test.sh -n 30 -c 6`）。SSE 场景为大代码/长文本时收益更高，但每条事件都会 Flush，吞吐受客户端消费速度约束。

## 传输层与部署建议

- 上游连接池已设 `ForceAttemptHTTP2=true`、`MaxIdleConns=200`、`MaxIdleConnsPerHost=50`、`DisableCompression=true`（我们自己协商，避免双重解压）；高并发部署时可把 `MaxIdleConnsPerHost` 调到 100。
- 网关→客户端：同域部署，静态资源走 7 天 immutable，API 走 ETag/304 + gzip；SSE 按事件 Flush，避免攒批。
- 反向代理/LB：开 HTTP/2（h2）与 keepalive，关闭对 `text/event-stream` 的缓冲（`proxy_buffering off`）；代理层关闭自己的 gzip/ETag，交给应用统一处理（避免二次压缩与 ETag 失效）。示例见 `deploy/proxy/nginx-http2.conf`、`deploy/proxy/haproxy.cfg`、`deploy/proxy/README.md`（多实例无 sticky、Redis/Postgres/S3 共享状态、`/readyz` 健康检查）。

多实例状态共享已实测：两实例共用 Redis 时，150 个并发请求只放行全局 60 个（与单实例一致），其余 429；详见 `docs/LB-TEST.md`。

## 按需 section 的控制面流量（前端口径）

仪表盘每 30s 轮询 `/api/stats` 时只取当前工作区需要的 section（`SECTION_MAP`），避免全量返回。实测（生产账号，gzip 与 identity 对比，字节为响应体）：

| 工作区 / section | identity | gzip | 相对全量(-gzip) |
|---|---|---|---|
| 全量（概览） | 208,346 B | 33,570 B | — |
| `users` | 64,978 B | 11,435 B | -66% |
| `detail` | 38,194 B | 6,631 B | -80% |
| `profiles` / `planrates` | 35,670 B | 5,741 B | -83% |
| `rates` | 17,590 B | 1,906 B | -94% |
| `clients` | 3,004 B | 856 B | -97% |
| `errors` | 52 B | 52 B（低于压缩阈值不压） | -99.8% |

带 `If-None-Match` 的轮询返回 `304`、0 字节（ETag 由响应内容计算，`generatedAt` 等易变字段已剔除）。前端只在页面可见时轮询（`document.hidden`），隐藏立即停止，进一步降低出网。

## 连接层与负载均衡（实测摘要）

- nginx 终止 TLS 并启用 HTTP/2，后端保持 HTTP/1.1 keepalive（`proxy_http_version 1.1` + `Connection ""`），实测 120 请求/并发 6 分发 58/63、474 rps、p50 7ms（mock 上游），详见 `LB-TEST.md`。
- SSE 经 nginx（`proxy_buffering off`）与 HTTP/2 仍逐事件透传：线缆 5,137B / 解码 69,166B / 402 事件 / `[DONE]`。
- 双实例共享 Redis 限流：150 请求全局放行 60、429 90，说明 LB 无需 sticky；`/metrics` 可按实例观察字节与在途。
- 控制面按 section 取数：`/api/stats?section=users|detail|profiles|rates|clients` 比全量小 1 个数量级（示例 208KB→1.9–11KB），配合 `If-None-Match` 304 可进一步降为 0 字节。

## 上游请求体 gzip：探测门控与热路径开销（2026-11-30）

### 背景

Claude Code 每轮把全量上下文重放给上游，请求体是出口大头的另一侧（之前只优化了下行）。gzip 请求体通常能省 70%~85%，但**上游支持情况没有契约**：实测智谱 GLM 的 Anthropic 端点对 gzip body 返回 `400 {"detail":"There was an error parsing the body"}`，DeepSeek 也返回 `400 Failed to parse the request body as JSON`。此前 Go 版「≥4KB 机会压缩 + 错误指纹回退」的指纹没覆盖 FastAPI 这句报文，导致所有经过 GLM 的 Claude Code 请求持续 400（已由 `fix(gateway): 上游拒绝 gzip 请求体时透明回退明文并粘性关闭` 止血）。

### 实现（等价旧版 Node 的探测门控，并做了热路径优化）

- 模式：`proxy.upstreamRequestGzip = auto|on|off`（默认 auto）；`profiles.<名称>.requestGzip` 单方案覆盖。
- auto 且结论未知：当前请求**明文**（不阻塞、不重试），后台异步发压缩的 `max_tokens=1` 探测 ping（8s 超时、最多 4 并发）：
  - `200` 且非 error 结构 → `ok`，粘性 6h；
  - `400/413/415/422` 命中编码/解析指纹（含 `error parsing the body`）→ `no`，粘性 6h；
  - 其它 → `unknown`，10 分钟后重探。
- 启动时后台预热全部 auto 方案探测（`WarmUpstreamGzipProbes`）；每方案 6h 最多一次探测。
- 多实例：结论写共享 state，探测用 `SetNX` 租约；单实例自动退化为内存。
- 兜底：任何用了 gzip 的请求遇到 400/413/415/422，同一客户端请求内透明明文重试 + 6h 粘性禁用（不依赖探测，防上游行为变化）。
- 热路径：进程内缓存 30s，决策命中 ~67ns / 0 alloc；不再每请求读一次共享 state（Redis 部署时为每请求省一次往返）。

### 基准（Go 1.27，Apple M 系列，不触真实上游）

| 项 | 数值 |
|---|---|
| 决策（auto，缓存命中） | 67 ns/op，0 alloc |
| 决策（强制 on） | 35 ns/op，0 alloc |
| 64KB 请求体压缩（池化后） | 14.3 µs ≈ 4.5 GB/s，1 alloc / ~300 B |
| 512KB 请求体压缩（池化后） | 107 µs，1 alloc / ~2.2 KB |
| 池化前同基准 | 64KB 55.6 µs / 815 KB；512KB 150 µs / 818 KB |
| SSE 流式 gzip level 6 → BestSpeed | CPU 125.7→94.0 µs（-25%），压缩比 31.48x→31.37x（-0.35%） |
| 探测开销 | 每方案每 6h 一次、body 约 200B 压缩后、max_tokens=1；启动预热异步，不阻塞首个请求 |

### 结论

- 探测方案对请求延迟零影响：未知期明文、已知 ok 才压缩；最坏情况也只在上游拒绝时多一次内部重试（客户端无感）。
- 池化后请求压缩的 GC 压力降了三个数量级（818KB → 2.2KB/次），大并发下可直接减少 GC 停顿。
- SSE 下行 gzip 切 BestSpeed 是纯收益：压缩比几乎不变，CPU 降 25%。
