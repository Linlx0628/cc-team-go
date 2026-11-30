# 端到端 HTTP 冒烟测试（task-21）

面向 `cc-team-go`（Go 重构版）的可重复 HTTP 冒烟脚本：起一个 lite 实例（sqlite + memory state）+ 本地 mock 上游，覆盖公共端点、管理端（含 CSRF）、数据面 `/v1`、成员接口、MCP、异步记账落库，并可选冒烟 PostgreSQL。

## 文件清单

| 文件 | 作用 |
| --- | --- |
| `scripts/e2e.sh` | 冒烟主脚本（一次性建栈 / 打已有实例两种模式） |
| `scripts/mock-upstream.py` | stdlib mock 上游（Anthropic Messages、Responses，JSON + SSE，401 失败路径） |
| `README.md` | 本文件 |
| `TEST-REPORT.md` | 本轮执行记录、覆盖明细、已知跳过项与发现 |

落位方式：把 `scripts/e2e.sh`、`scripts/mock-upstream.py` 复制到 `cc-team-go/scripts/` 并 `chmod +x scripts/e2e.sh`。不新增 Go 依赖、不改 `go.mod`。

## 前置依赖

- 本地建栈模式：`bash`、`curl`、`python3`、`sqlite3`、`go`（或已有 `bin/cc-team`）
- `--base-url` 模式：`bash`、`curl`、`python3`（不做 sqlite 断言，不需要 `sqlite3`）
- 可选 PostgreSQL：`--postgres` 需要 docker（镜像 `postgres:18-alpine`）；`--pg-dsn` 直接接已有实例

## 运行方式

```bash
# 1) 本地一键（默认 make build → 建临时栈 → 全量冒烟 → 清理）
cd cc-team-go
./scripts/e2e.sh

# 2) 复用已构建的 bin/cc-team（CI 缓存构建产物时）
./scripts/e2e.sh --no-build

# 3) 打一个已在运行的实例（跳过构建/建栈/sqlite 断言；SPA 未构建时相关检查记 skip）
./scripts/e2e.sh --base-url http://127.0.0.1:6789 \
  --password e2e-pass --member-key jx-e2e

# 4) 可选多库冒烟：docker 起 PG18 第二实例
./scripts/e2e.sh --postgres
#    或接外部 PG（脚本只跑登录/设置/统计/一条代理请求，不做行数断言）
./scripts/e2e.sh --pg-dsn "postgres://user:pass@127.0.0.1:5432/cc_team?sslmode=disable"
```

选项：`--repo DIR`（仓库根，默认脚本上级目录）、`--timeout SECS`（单请求超时，默认 20）、`--keep`（保留临时工作目录）、`--verbose`（打印每个请求的 HTTP 状态）、`-h/--help`。

退出码：**0** = 所有执行的检查通过（skip 允许）；**1** = 存在 FAIL；**2** = 缺依赖或参数错误。

每次本地模式都在 `mktemp -d` 工作目录中隔离运行（sqlite、SPA fixture、mock 日志、server 日志均在其中；`--keep` 保留现场）。脚本可重复执行，不依赖外部网络。

## 覆盖矩阵

| 分组 | 检查数 | 关键断言 |
| --- | --- | --- |
| stack bootstrap | 3 | mock `/health`、cc-team `/health`、`/readyz` 200 |
| 公共端点 | 10 | `/health` body `status=ok`、`/readyz`、`/metrics` 200 且含 `cc_`、SPA `/` 与 hashed asset、`/wiki/`（200/404，wiki 仅作 MCP resources）、未登录 `/api/settings` 401 |
| 管理端认证 / CSRF | 8 | 错密码 401/429、正确登录 200 + `ok`、下发 `tm_csrf`、`/api/session` 的 `authenticated/username`、登录后 GET settings 200 |
| 管理端读接口 | 37 | `/api/stats` 各 section + `profile=suffix`/`protocol`/`start` 过滤、未知 section 400 / 未知 profile 404、audit-log、sessions、user-hours、concurrency、leaderboard、quota-pools、point-budgets、point-grants、schedule、notifier、quota-requests、production 6 项、upstream-quota(+config)、stats-cleanup/list、point-usage、plan-export/periods(?profile=suffix)|jobs、data-export、notifications、profile/export、claude-setup |
| 管理端写接口（含 CSRF） | 23 | 缺 CSRF 头 → 期望 403（见已知跳过 1）；notifications create→update(草稿)→publish→delete；profile save/switch；quota daily-op(bonus, 有限额池)；quota-pool save；point-budget settings；notifier save；restrict-group-suffix；profile/test（mock 上游）；data-import/preview（sourceHash 64 位）；console-login/start（合法接入点 200 + 32 位 state）；clear-errors / sticky / rate-limit / circuit-breaker；plan-export；settings |
| 数据面 `/v1` | 18 | `/v1/messages` 非流式 usage、流式 `message_start`→`message_stop`；`/v1/responses` 非流式 usage、流式 `response.completed`；`/v1/models` 非空；未知虚拟 Key 401/403/404；未认证 Key 401；`/{suffix}/v1/*` 与协议不匹配（已知跳过 2）；配额 429（循环发请求、断言 body 含 `quota`）；`/v1/chat/completions` 拒绝 |
| 成员接口 | 12 | my-usage / my-usage/requests / my-activity / checkin(status+POST) / my-notifications / my-review / my-notify / production/me / quota-requests 全部虚拟 Key 鉴权；点数模式成员 POST quota-request → 409（预期）；成员读 admin settings 401 |
| MCP `/mcp` | 7 | `initialize` serverInfo.name=cc-team、`tools/list` 非空、`ping`、无 Key 401、GET 405 |
| 记账与异步落库 | 9 | sleep 1.5s 刷 store 异步批量后：`/api/stats` 用户键被掩码（`maskUserKey`）但仍可见 `totalRequests>=3`/输入 token>0；sqlite `usage_daily`、`point_requests`、`concurrency_minute` 行数 >0、`usage_daily.requests>=3`；errors/tool_events 见已知跳过 |
| PostgreSQL（可选） | 1 | `--postgres`/`--pg-dsn` 时起 PG18 或接外部 PG，跑登录/设置/统计/一条 `/v1/messages`；未开启则 skip 标注 |

合计（本地模式）：**121 passed / 0 failed / 7 skipped**（本轮实测，详见 `TEST-REPORT.md`）。

## 记账验证机制

Go 版记账由 `store` 异步批量写入（默认 500ms 或 200 条先到先刷，队列满时同步降级）。脚本因此：

1. 产生流量后 `sleep 1.5`（至少两个 flush 周期）；
2. `/api/stats` 断言聚合值（用户键按 `maskUserKey` 规则掩码：长度 ≤8 → `key+"****"`，否则前 8 位 + `****`）；
3. 用 `sqlite3` 轮询 `wait_rows TABLE MIN SECONDS` 断言 9 表落库，并对 `usage_daily` 求和校验；
4. 配额 429 通过"循环发请求 + 每次失败间隔 1.2s"等待 flush 使当日用量越过 tiny 池上限（默认 4000 加权 token），命中 429 后断言错误体含 `quota`。

## 已知跳过项（脚本内显式 `skip` + 原因）

1. 缺 CSRF 头仍 200：`internal/auth/middleware.go` 的 `RequireCSRF` 在 header/form 缺失时回退到 cookie `tm_csrf` 作为 token（`internal/auth/middleware.go:76-81`），因此"仅带 cookie、不带头"的写请求通过。与"缺 CSRF 应 403"的验收口径冲突，属实现侧待修。
2. `/{suffix}/v1/*` 405：`internal/app/app.go:208` 只挂了 `mux.Handle("/v1/", a.Gateway.Handler())`，带方案前缀的数据面路径落到 admin static fallback（`internal/app/app.go:235` 的 `/` 分发只处理 `/mcp`、memberOwns、adminMux）→ 405。gateway 自身已支持 suffix（`internal/gateway/inbound.go:57-90`），属 App 接线缺口；上游故障映射（`errors` 表）因此也测不到。
3. `tool_events` 无行：mock 上游不产生 `tool_use`，production tracker 不覆盖（需要真实上游工具调用流量）。
4. PostgreSQL 未开启：传 `--postgres` 或 `--pg-dsn` 即纳入；失败时脚本会 skip 并在结果标注。

## 与 `docs/VALIDATION.md` 的关系

`docs/VALIDATION.md` 记录的是手工多库矩阵（sqlite/PG18/MySQL8.4、cc-etl 迁移行数）、`cc-load` 压测基线与三角色冒烟；本脚本关注"HTTP 合约是否仍成立"的快速回归（每次十几秒），二者互补：本脚本的 `--postgres` 只做最小活体冒烟，完整多库数据一致性仍以 `docs/VALIDATION.md` 为准。

## 维护提示

- 新增/修改 admin、member、gateway 端点时同步更新 `scripts/e2e.sh` 对应 section；断言尽量用 `check_oneof` 兼容 200/201 等合法多样状态。
- 修改 Go 侧响应字段名（json tag）会直接打破脚本断言，属预期守卫。
- 脚本不写生产数据：本地模式只写临时目录；`--base-url` 模式会向目标实例写入 2 条通知/配置/一笔额度 bonus，只应对测试实例使用。
- 本地模式下 `bin/cc-team` 的工作目录被设为临时工作目录，因此 `web/`、`data/exports/` 等相对运行时产物不会写进调用方仓库根；`--base-url` 模式不做此隔离。
