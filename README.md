# CC-Team AI网关系统（Go 后端）

面向 Claude Code 与 Codex 团队的 AI 编码网关 + 管理后台。数据面把 Anthropic Messages
（`/v1/messages`）与 OpenAI Responses（`/v1/responses`）请求透明转发到多个上游，控制面提供
成员/方案/额度/点数/统计/代码评审等全部管理能力。

- 后端：Go 1.27（`go.mod` 要求 1.26+），单二进制、多角色
- 数据库：PostgreSQL 18（默认）/ MySQL 8 / SQLite（lite 单机）
- 共享状态：Redis（standard/K8s 多实例）或进程内内存（lite）
- 对象存储：本地 NVMe FS（默认，性能最高）/ S3 兼容（MinIO、OSS、COS、OBS）
- 前端：独立仓库 `../cc-team-vue`（Vue 3 + TypeScript），按本仓库 `contracts/openapi` 生成类型
- 用户手册：`wiki/`（docsify，`/wiki/` 免登录，Go 版已按实际行为重写）

## 架构

| 入口 | 角色 | 职责 |
|---|---|---|
| `cmd/cc-team` | all | lite 单进程：网关 + 管理 + 后台任务 |
| `cmd/gateway` | gateway | 数据面 `/v1/*`（无状态，可水平扩展，LB 无需 sticky） |
| `cmd/admin` | admin | 控制面 `/api/*`、SPA 静态资源、接入脚本、MCP |
| `cmd/worker` | worker | 定时任务（剪枝、上游额度刷新、自动配额、评审 tick） |
| `cmd/review-worker` | review-worker | 独立代码评审池，消费 `code_review_runs` 持久队列 |
| `cmd/cc-load` | — | 压测工具（延迟分位/吞吐） |
| `cmd/cc-etl` | — | 旧版 SQLite → PG/MySQL/SQLite 数据迁移 |

多实例部署时：gateway/admin 可复制多份，Redis 承担限流/并发/粘性/熔断/领导选举，对象存储
承担评审工作区与导出产物，代码评审任务由 review-worker 池消费，无需 sticky LB。

## 快速开始（lite，SQLite）

```bash
make build
cp config.example.yaml /tmp/cc-team.yaml   # 或自定义
./bin/cc-team -config /tmp/cc-team.yaml    # 默认 :6789
curl -s localhost:6789/health | jq
curl -s localhost:6789/readyz | jq
curl -s localhost:6789/metrics | head
```

首次启动会自动执行 migrations（`database.autoMigrate: true`）。管理密码：设置
`admin.passwordHash`（scrypt）或沿用旧版明文 `dashboardPassword`（启动时自动哈希并清空）。
两者都为空时管理 API 免登录（仅建议本地开发）。

前端联调：

```bash
cd ../cc-team-vue && pnpm install && pnpm dev   # 代理 /api /v1 /health /mcp /wiki 到 :6789
```

## 配置

配置读取顺序：YAML/JSON 文件 → 环境变量覆盖（`CC_LISTEN`、`CC_PORT`、
`CC_ADMIN_PASSWORD`、`CC_DB_DRIVER`、`CC_DB_DSN`、`CC_REDIS_URL`、`CC_STATE_DRIVER`、
`CC_BLOB_DRIVER`、`CC_BLOB_DIR`、`CC_BLOB_S3_ENDPOINT/BUCKET/ACCESS_KEY/SECRET_KEY/REGION/FORCE_PATH_STYLE`、
`CC_ADMIN_USERNAME`、`CC_LOG_LEVEL` 等）。完整示例见 `config.example.yaml`，
旧版 `token-monitor/config.json` 可直接被 `Load` 兼容读取（测试：`legacy_compat_test.go`）。

关键运维目录（建议挂载持久卷）：

| 路径 | 内容 |
|---|---|
| `database.dsn` 指向的库 | 全部业务数据（35 张表） |
| `blob.dir`（默认 `/var/lib/cc-team/blobs`） | 评审工作区/导出产物/图片缓存 |
| `wiki/`（或 `CC_WIKI_DIR`） | 用户手册（docsify，`/wiki/` 免登录） |
| `logs/` | 如启用请求日志时的 JSONL |

## 部署

- **Docker Compose（standard）**：`deploy/compose/docker-compose.yml`（PG18 + Redis + MinIO profile）
- **Docker Compose（lite）**：`deploy/dev/docker-compose.yml`（SQLite + memory state + FS blob）
- **systemd 原生**：`deploy/packaging/cc-team.service` + `install.sh`
- **deb/rpm 发行包**：`deploy/packaging/build-release.sh`（按角色/架构产出 tar.gz）
- **K8s**：`deploy/helm/`（Helm chart；默认 all-in-one 多副本，HA 需 PG/Redis/S3）


### 出网带宽与压缩

- 客户端响应默认 gzip（`proxy.responseGzip`，也可 `CC_PROXY_RESPONSE_GZIP=false`）：控制面 JSON、静态资源、`/v1` JSON 与 **SSE**（逐事件 flush）；GET JSON 带 ETag，轮询命中 304 不重传。实测 `/api/stats` 208KB→33.7KB、SSE 69KB→5.1KB。
- 静态资源构建时预压缩 + 7 天 immutable；上游连接池 HTTP/2、`MaxIdleConns 200 / per-host 50`。
- 上游请求体压缩：`proxy.upstreamRequestGzip` 默认 `auto`。首次按方案后台探测（gzip 的 `max_tokens=1` ping）；被拒（GLM/DeepSeek/Coding Plan 实测 400）自动回退明文并缓存 6h，未知方案不阻塞、不发压缩请求。`profiles.<name>.requestGzip` 可覆盖为 `on/off`。
- 诊断、量化结果与反代建议见 [`docs/PERFORMANCE.md`](docs/PERFORMANCE.md)。

健康检查：`GET /health`（活）、`GET /readyz`（DB 就绪）、`GET /metrics`（Prometheus 文本）。
优雅退出等待后台任务与记账批次落库；建议 `TimeoutStopSec=45`。

## 数据迁移（旧 Node 版 → Go 版）

```bash
./bin/cc-etl -source /path/to/data.db -target-driver postgres \
  -target-dsn "postgres://cc:cc@localhost:5432/cc_team?sslmode=disable" -verify
```

特性：只读源库、批量 INSERT、`ON CONFLICT DO NOTHING`/`INSERT IGNORE` 幂等可重跑、
保留自增 id 与引用、DryRun、行数校验。正式切换前先停写旧进程并备份，再 ETL → 校验 → 切流量。

## 开发与测试

```bash
make build       # 编译全部入口到 bin/
make test        # go test ./...
make vet
make fmt-check
go test -race ./internal/gateway ./internal/store
```

测试栈：SQLite 临时库 + `migrations.FS` 跑真实 DDL；gateway 用 `httptest` mock 上游覆盖
非流式/流式/重试/failover/自愈链/WS；`internal/app` 有端到端测试（代理 → 异步记账 →
`/api/stats` → 成员用量 → 接入脚本 → `/{suffix}/v1/*` 旧路径）；`internal/etl` 覆盖幂等与引用完整性；
`internal/golden` 有 14 个旧版录制 fixture 回放；端到端冒烟脚本：

```bash
./scripts/e2e.sh              # 本地一键：构建 + sqlite 栈 + mock 上游 + 全量 HTTP 冒烟
./scripts/e2e.sh --postgres    # 额外冒烟 PostgreSQL 18（docker）
./scripts/e2e.sh --base-url http://127.0.0.1:6789 --password ... --member-key jx-e2e
```

压测：

```bash
go run ./cmd/cc-load -url http://127.0.0.1:6789/v1/messages -key jx-demo \
  -n 2000 -c 200 -model glm-4-plus
```

## API 契约

- 全量 OpenAPI 3.1：`contracts/openapi/openapi.yaml`（150 paths / 154 operations / 59 schemas）
- 数据字典：`docs/data-dictionary.md`
- 双协议保真清单：`docs/protocol-contract.md`
- golden 回放说明：`docs/golden.md`；多库/压测验证：`docs/VALIDATION.md`；端到端冒烟：`docs/e2e.md`
- 前端类型生成：`cd ../cc-team-vue && pnpm gen:api`

鉴权：管理端为服务端会话 cookie + CSRF；成员端为虚拟 Key（`jx-...`，Bearer/Authorization/
`?key=`）；`/wiki/`、`/health`、`/readyz`、`/metrics` 与接入脚本匿名访问；`/mcp` 仅 POST+成员 Key。

## 单管理员与安全

按产品决策不实现多管理员：单账号 + 服务端可撤销会话 + 改密；上游真实 Key 只存服务端、所有
管理读接口掩码返回；会话令牌与 CSRF 校验使用常量时间比较；代码评审 webhook 校验 HMAC 与
delivery-id 幂等。

## 状态

已实现：双协议网关（SSE 流式/重试/failover/熔断/粘性/自愈链/WS compact/图片桥真实转写（辅助模型路由 +
image_bridge_cache 缓存 + 失败降级）/gzip 降级/并发采样）、记账与统计（`/api/stats` 全旧形状 + 掩码 + 配额矩阵）、配额/点数/签到/加量、
方案与调度、额度池、上游额度查询（21 平台，10 个已实现查询）、通知（6 渠道）、代码评审
（持久队列 + 独立 worker + 管理/成员端点/webhook/通知）、成员自助 API、MCP、接入脚本、
产出质量分析（工具事件采集→指标/项目归因/告警/成本/HTML 报告）、报表导出（HTML/XLSX/CSV +
export_jobs，产物可落对象存储 fs/S3/MinIO）、方案单模型消耗归因（`/api/plan-model-analysis`）、数据管理（导入预览/应用/清空/导出/
统计清理/运维动作）、排行榜 7 维（质量/行数/效率已接 production 指标）、
会话/15 分钟/并发读端点、多库（PG18/MySQL8/SQLite 均完成 DDL+ETL+运行验证）、ETL、部署脚手架、
metrics/readyz、访问日志采样（`log.requestSampleRate`）、会话标题增强（本机 Claude/Codex 会话文件，可选）、golden fixtures 回放（14 例）、
端到端 HTTP 冒烟（SQLite 125 项 / PostgreSQL 132 项，`scripts/e2e.sh`）、多实例 nginx 负载均衡
（HTTP/1.1 与 HTTPS+HTTP/2 均实测，见 `docs/LB-TEST.md`）、客户端响应压缩/ETag（见 `docs/PERFORMANCE.md`）。

压测基线（mock 上游、本机）：非流式 3,000 请求 / 并发 300 → 0 失败、24,642 rps、
p50 11ms / p95 17ms / p99 22ms；SSE 1,200 请求 / 并发 120 → 0 失败、12,987 rps。
持续压测（soak）：非流式 8,000 请求 / 并发 50 → 0 失败、5,538 rps，SSE 3,000 / 并发 20 →
0 失败、241 rps；RSS 峰值约 103MB 后不增长。详见 `docs/VALIDATION.md`。

后续：真实公网上游联调，以及 wiki NOTES 中明确标注「未迁移」的旧版
本机能力（面板一键授权需回环地址访问、本机凭据读取等）。
