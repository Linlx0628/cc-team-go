# cc-team-go

CC Team 的 Go 后端仓库：AI 编码网关（Claude Code / Codex 透明代理）+ 管理 API + 统计/配额/点数/通知 + 代码评审调度。

> 状态：**P0 骨架**（可构建、可启动、/health 可用）。完整重构方案见旧仓库 `token-monitor/refactor-plan/REFACTOR-PLAN.md` v1.2；前端仓库为 `../cc-team-vue`，两个独立仓库，无文件交叉。

## 需求

- Go 1.24+（本机开发用 1.27.3 验证）
- PostgreSQL 18（默认）/ MySQL 8 / SQLite（lite）——P1 起接入
- Docker（可选）

## 快速开始

```bash
make build          # 产出 bin/{cc-team,gateway,admin,worker,review-worker}
./bin/cc-team -version
./bin/cc-team -config config.example.json   # 默认 :6789
curl -s localhost:6789/health | jq
make test
make lint
```

进程角色（P1 起按角色拆分部署）：

| 入口 | 角色 | 说明 |
|---|---|---|
| `cmd/cc-team` | all | 单二进制 lite：所有角色同进程 |
| `cmd/gateway` | gateway | 数据面 `/v1/*` 代理 |
| `cmd/admin` | admin | 控制面 `/api/*` 与页面 |
| `cmd/worker` | worker | 记账/统计/配额/通知等后台任务 |
| `cmd/review-worker` | review-worker | 代码评审任务消费者（独立池） |

## 目录

```
cmd/                进程入口
internal/           业务域（gateway/admin/store/config/quota/points/schedule/
                    notifier/upstreamquota/observability/platform/blob/review/worker）
migrations/         PG18 / MySQL 8 / SQLite 三套 DDL（P0-07）
contracts/openapi/  OpenAPI 3.1 契约源（后端为 API 所有者）
deploy/             Compose / Helm / deb·rpm 打包
testdata/fixtures/  golden 契约用例（P0-03）
scripts/            ETL / 回放 / 压测 / 发布
docs/               工程、数据字典、基线、迁移手册
```

## 配置

当前骨架读取 JSON（`config.example.json`）；P0-10 切换为 YAML + 环境变量覆盖，数据库连接支持 `postgres|mysql|sqlite` 与 DSN/账号由部署者提供。

## 路线图

P0 契约冻结与基线（3 周）→ P1 平台骨架 → P2 数据面 → P3 控制面 → P4 前端联调 → P5 迁移 → P6 切换。详见旧仓库 `refactor-plan/P0-TASKS.md`。
