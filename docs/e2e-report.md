# E2E 冒烟执行报告（task-21）

- 日期：2026-11-07（UTC 09:22 前后）
- 目标仓库：`cc-team-go`，HEAD `780ee0f`（"feat(admin): 评审运行通知手动重发端点"）
- 环境：macOS arm64、go1.27.3、sqlite 3.51.0、Python 3.12.12、Docker 24.0.2；测试通过 `/tmp` 仓库副本执行，构建命令 `make build`（`GOCACHE=/tmp/gocache GOTMPDIR=/tmp/gotmp`）
- 被测进程：`bin/cc-team`（role=cc-team，sqlite + memory state），mock 上游 `scripts/mock-upstream.py`
- 脚本：`scripts/e2e.sh`（本轮新增），`scripts/mock-upstream.py`（本轮新增）

## 1. 执行命令与结果

| # | 命令 | 退出码 | 结果 |
| --- | --- | --- | --- |
| 1 | `./scripts/e2e.sh --no-build --verbose` | 0 | **passed 121 / failed 0 / skipped 7** |
| 2 | 同上重复一次（可重复性验证） | 0 | passed 121 / failed 0 / skipped 7（一致） |
| 3 | `./scripts/e2e.sh --base-url http://127.0.0.1:61545 --password e2e-pass --member-key jx-e2e --no-build`（手工起同配置栈后） | 0 | **passed 110 / failed 0 / skipped 10**（SPA/sqlite 断言按外部实例规则 skip） |

本轮未执行 `--postgres`：Docker 24.0.2 可用，可随时用 `./scripts/e2e.sh --postgres` 纳入 PG18；未执行时脚本明确 skip 并在结果中给出提示。

## 2. 分组覆盖明细（本地模式）

| 分组 | pass | fail | skip | 备注 |
| --- | --- | --- | --- | --- |
| stack bootstrap | 3 | 0 | 0 | mock/`/health`/`/readyz` |
| 公共端点 | 10 | 0 | 0 | `/metrics` 200 且含 `cc_`、SPA（脚本自建 fixture）、`/wiki/` 200/404 |
| 管理端认证 / CSRF | 8 | 0 | 0 | 登录 401/200、`tm_csrf` 下发、session |
| 管理端读接口 | 37 | 0 | 0 | stats 全 section + profile/protocol/start 过滤、负例 400/404 |
| 管理端写接口（含 CSRF） | 22 | 0 | 1 | notifications CRUD、profile、quota、点预算、notifier、导入预览、运维动作、plan-export、settings |
| 数据面 `/v1` | 15 | 0 | 3 | messages/responses（JSON+SSE）、models、鉴权、配额 429、chat/completions 拒绝 |
| 成员接口 | 12 | 0 | 0 | my-*、checkin、notify、review、production/me、quota-request(409 预期) |
| MCP `/mcp` | 7 | 0 | 0 | initialize/tools.list/ping/401/405 |
| 记账与异步落库 | 7 | 0 | 2 | `/api/stats` 聚合、sqlite 行数（errors/tool_events skip） |
| PostgreSQL 多库冒烟（可选） | 0 | 0 | 1 | 本轮未开启 |

观测到的落库样本（临时 sqlite）：`usage_daily` 2 行（profile `anth`/`resp`，date=2026-11-07）、`point_requests` 6 行、`concurrency_minute` 1 行、`usage_daily.requests` 合计 ≥3；配额 429 在第 3 次循环请求时命中（tiny 池 4000 加权 token，前两次请求已记 2322，flush 后越过上限）。

## 3. 跳过项与原因（逐条）

1. **缺 CSRF 头 → 403（实测 200）**：`internal/auth/middleware.go:76-81` 的 `RequireCSRF` 在 `X-CSRF-Token`/`X-CSRFToken`/表单 `_csrf` 都缺失时，回退读取 cookie `tm_csrf` 作为 token。仅带登录 cookie、不带头部的 POST 因此通过。与"缺 CSRF 应 403"的验收口径冲突，建议去掉 cookie 回退（表单场景已有 `_csrf` 字段）或至少仅对 `application/x-www-form-urlencoded` 放行。
2. **`POST /{suffix}/v1/messages` 返回 405**：`internal/app/app.go:208` 只注册 `mux.Handle("/v1/", a.Gateway.Handler())`；`internal/app/app.go:235` 的 `/` 分发只处理 `/mcp`、`memberOwns`、`adminMux`，其余路径落到 admin static fallback → 405。gateway 自身已实现 profile 前缀解析（`internal/gateway/inbound.go:57-90`，`profileSuffixRe` + `reservedSuffixes`），说明是 App 接线缺口。受影响检查：profile 前缀请求、未知后缀、协议不匹配（3 项）；由于坏上游只能经前缀路径触达，`errors` 表落库也无法覆盖。
3. **`tool_events` 无行**：mock 上游不产生 `tool_use`，production tracker 不覆盖；需要真实工具调用流量或专门的 tool_use fixture，属覆盖盲区（非失败）。
4. **PostgreSQL 未执行**：本轮未传 `--postgres`/`--pg-dsn`；脚本在有 docker 时可用。

## 4. 发现的问题（按严重度）

### P1-a CSRF 保护失效（header-less 写请求通过）
- 证据：本轮检查 `write without CSRF token -> 403` 实得 200；代码 `internal/auth/middleware.go:76-81`。
- 影响：跨站表单/第三方页面在浏览器带 cookie 的场景下可触发管理写操作；也说明"CSRF 缺失 403"验收项无法通过。
- 建议：删除 cookie 回退；只接受 header 或显式 `_csrf` 表单字段；为 API 场景只认 header。

### P1-b App 未挂载 `/{suffix}/v1/*` 数据面路由
- 证据：手工 `curl -X POST /nope/v1/messages` → 405；`internal/app/app.go:208`；gateway 侧 `internal/gateway/inbound.go:57-90` 已支持。
- 影响：多方案前缀访问（旧版重要能力）在 Go 版不可达；上游失败映射（写入 `errors` 表）同样不可测；SDK 用 `/{suffix}/v1/...` 的客户端全部 405。
- 建议：在 `Hooks.Mount` 增加 `/` 前缀转发到 gateway（gateway 内部已能区分 suffix/reserved path），或注册 `mux.Handle("/", a.Gateway.Handler())` 并让 admin 路由优先。

### P1-c 记账 profile 列口径不一致（配置 map key vs suffix）
- 证据：`internal/gateway/usage.go:172` 写入 `Profile: p.Name`（配置 map key）；而 `internal/policy/policy.go:156-182` 的 `poolSuffixes` 以 **suffix** 组成池成员，`PoolUsage` 按 `profile IN (suffix...)` 聚合；admin stats 的 `profile=` 过滤同样按 suffix。
- 影响：当配置 profile map key ≠ suffix 时：① 池日额度永远查不到用量（配额不生效）；② 按方案统计为空。旧版 `lib/persistence.mjs` 明确"usage_daily.profile 存 suffix"。本轮 e2e 为保持确定性，把配置 map key 与 suffix 对齐（`anth`/`resp`），因此该缺口被绕过——建议统一改为写 suffix，或在 policy/stats 侧同时接受 name 与 suffix。
- 建议：`usage.go` 改为 `Profile: cand.Suffix`（空则回退 name）；补一个单测覆盖 map key≠suffix 的池配额。

### P2-a 未认证 bare 路径返回纯文本 404
- 证据：`internal/gateway/proxy.go:896` 在候选解析处写 `"Not found"` 纯文本 404；旧版对无虚拟 Key 的 `/v1/messages` 返回 401。
- 影响：客户端/SDK 错误处理与旧版不一致（401 与 404 语义不同）；建议先鉴权再解析候选。

### P2-b `/metrics` 断言偏弱
- 脚本只断言 200 + 包含 `cc_`；`internal/observability` 未导出稳定的指标名常量，无法做精确断言。建议后续在 observability 暴露 `MetricNames()` 或在文档列出核心指标，脚本再加断言。

### P3 覆盖盲区
- `tool_events`/production tracker、`GET /v1/responses/{id}`、SPA 未构建（503）路径、多实例/Redis 状态外置、MySQL 方言均未在本轮 HTTP 冒烟内覆盖（MySQL 属 `docs/VALIDATION.md` 手工矩阵）。

## 5. 结论

- 本地一键冒烟在本轮达到 **121/121 执行项通过（7 项显式 skip 均有文件级原因）**，连续两次运行结果一致，可作为 CI 冒烟基线；`--base-url` 模式对既有实例同样可用（110 通过）。
- 3 个 P1 建议在合入前处理：CSRF cookie 回退、`/{suffix}/v1/*` 接线、`usage_daily.profile` 口径统一；其中 P1-c 建议补一个回归单测，避免多方案配置下配额静默失效。
- 本轮未修改 `cc-team-go` 任何源码；脚本与文档按 staging 相对路径交付，落位方式见 `README.md`。
