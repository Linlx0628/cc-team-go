# 验证记录：多数据库、迁移与压测基线

本文件记录发布前在开发机（macOS / Apple Silicon / Go 1.27.3 / Docker 24.0.2）上的实测结果与
可复现命令。数据只代表"网关自身开销 + 本地 mock 上游"，不含真实公网上游 RTT。

## 1. 多数据库矩阵

旧版生产数据：`token-monitor/data.db`（SQLite，32 张表，10,263 行，400 天使用记录）。
统一用 `cc-etl` 迁入目标库后启动 `bin/cc-team` 做读路径冒烟。

| 目标 | DDL | ETL 行数 | 幂等重跑 | ETL -verify | 运行冒烟 |
|---|---|---|---|---|---|
| SQLite（lite） | 通过 | 10,263 | 0 重复 | 一致 | `/health` ready、`/api/stats` 有 6 用户 / 96 天 |
| PostgreSQL 18 | 通过 | 10,263 | 0 重复 | 32 表全部一致 | `/health` ready、`/api/stats` 有真实数据 |
| MySQL 8.4 | 通过 | 10,263 | 0 重复 | 32 表全部一致 | `/health` ready、`/api/stats` 有真实数据 |

复现（PG18 / MySQL8 任选）：

```bash
docker run -d --name cc-pg -e POSTGRES_PASSWORD=cc -e POSTGRES_DB=cc_team -p 15432:5432 postgres:18-alpine
docker run -d --name cc-mysql -e MYSQL_ROOT_PASSWORD=cc -e MYSQL_DATABASE=cc_team -p 13306:3306 mysql:8.4
make build
./bin/cc-etl -source /tmp/cc-legacy.db -target-driver postgres \
  -target-dsn "postgres://postgres:cc@127.0.0.1:15432/cc_team?sslmode=disable"
./bin/cc-etl -source /tmp/cc-legacy.db -target-driver postgres \
  -target-dsn "postgres://postgres:cc@127.0.0.1:15432/cc_team?sslmode=disable" -verify
./bin/cc-team -config /tmp/cc-pg.yaml   # /health /readyz /api/stats
```

MySQL 方言要点（已在 DDL 中固化）：utf8mb4 下主键/唯一索引列使用 `VARCHAR(64)`（5 列复合主键
仍 < 3072 字节上限）、TEXT 列不能带 DEFAULT、TEXT 不能直接建索引；`key`/`status` 等保留字用反引号。

## 2. 网关压测基线

工具：`cmd/cc-load`；被测进程 `bin/cc-team`（单实例，SQLite，异步批量记账）；上游为同机 Go
mock（非流式 <1ms、流式 6 个 SSE 事件）。命令：

```bash
./bin/cc-load -url http://127.0.0.1:6796/v1/messages -key jx-bench -n 3000 -c 300 -model glm-4-plus
./bin/cc-load -url http://127.0.0.1:6796/v1/messages -key jx-bench -n 1200 -c 120 -model glm-4-plus -stream
```

| 场景 | 请求数 | 并发 | 失败 | 吞吐 | p50 | p95 | p99 | max |
|---|---|---|---|---|---|---|---|---|
| 非流式 | 3,000 | 300 | 0 | 24,642 rps | 11ms | 17ms | 22ms | 24ms |
| SSE 流式 | 1,200 | 120 | 0 | 12,987 rps | 8ms | 14ms | 17ms | 20ms |

说明：

- 压测前需把 `proxy.ipRateLimitPerMinute` / `rateLimitPerMinute` 调到足够大，否则会被限流
  （默认 120/min/IP 与 60/min/用户是产品默认值，不是性能故障）。
- 熔断器默认 5 次失败/30s；mock 上游重启窗口内的请求会把熔断打开，压测前先确认上游健康。
- 记账走内存队列 + 500ms/200 条批量写库，因此 `cc-load` 的延迟不含落库时间；落库正确性由
  `internal/app` 端到端测试（代理 → 记账 → /api/stats）与 `internal/store` 测试覆盖。
- 与旧 Node 版对比需在相同上游/相同机器复测；旧版单进程同步写库 + 同步 gzip 是主要差异点。

## 3. 其它已验证项

- `go test ./...`：全部包通过（config/db/auth/gateway/store/policy/admin/member/review/…）。
- `go test -race ./internal/gateway ./internal/store`：通过。
- 三角色冒烟：`cmd/cc-team` 单进程、`cmd/gateway`（仅数据面 + /health）、`cmd/admin`（控制面）、
  `cmd/worker`（后台任务）均可启动；review-worker 需要 git/OCR CLI 才能跑真实评审。
- 前端 `pnpm typecheck / test / build / format:check` 通过；E2E（Playwright）2/2。
- 端到端 HTTP 冒烟：`./scripts/e2e.sh --no-build` → passed 125 / failed 0 / skipped 3
  （覆盖公共/管理读写含 CSRF/数据面 SSE+JSON/成员/MCP/记账落库/配额 429/`/{suffix}/v1/*` 旧入口）；
  `./scripts/e2e.sh --no-build --postgres` 额外验证 PostgreSQL 18 建表与冒烟，见 `docs/e2e.md`。
- golden 回放：`go test ./internal/golden` 14/14（旧版录制 fixture，含流式/失败切换/自愈/重试）。

## 4. 尚未覆盖

- PostgreSQL/MySQL 的长时间并发写 soak（>1h）与故障切换演练。
- TLS 终止、真实公网上游 RTT 下的容量数字。
- 多实例（Redis + S3）横向扩展压测。
- 代码评审真实 OCR CLI 全链路（依赖私有 npm 包与 git ≥2.41）。

## 持续压测（soak，2026-11-30）

环境：单实例 `cc-team`（sqlite + memory state，本机 macOS），mock 上游（非流式 96KB JSON / 流式 400 事件 69KB 解码），客户端 `cc-load`（默认 gzip）。

| 场景 | 请求 | 并发 | 失败 | 吞吐 | p50 / p95 / p99 / max | 出网 body |
|---|---|---|---|---|---|---|
| 非流式 | 8,000 | 50 | 0 | 5,538 rps | 7 / 20 / 29 / 50 ms | 775.7 MB |
| SSE 流式 | 3,000 | 20 | 0 | 241 rps | 82 / 98 / 106 / 180 ms | 207.5 MB（解码后） |
| 第二轮非流式 | 4,000 | 50 | 0 | 5,323 rps | 8 / 20 / 54 / 104 ms | — |

进程内存（RSS）：启动 25.5MB → 首轮 soak 峰值 103.1MB → 空闲 20s 仍 103.1MB → 第二轮后 106.2MB（无持续增长；Go 堆保留 arena 属正常）。
`/metrics` 计数与请求数一致（11,200 次、响应体计数为压缩后字节）。

注意：本轮为 mock 上游本机回环，不含公网 RTT；生产容量仍需按真实上游与 LB 拓扑复测。复现：

```bash
python3 /tmp/bigmock.py &                 # mock 上游 :18099
./bin/cc-team -config /tmp/cc-bench2.yaml &
./bin/cc-load -url http://127.0.0.1:6797/v1/messages -key jx-bench -profile bench -model m -n 8000 -c 50
./bin/cc-load -url http://127.0.0.1:6797/v1/messages -key jx-bench -profile bench -model m -n 3000 -c 20 -stream
```

## 对象存储（S3 / MinIO）端到端

默认 `blob.driver=fs`（本地目录）。切到 S3 后，报表导出产物不再写本地目录，而是按 `exports/<jobId>-<kind>` 写入对象存储，下载走流式。

### 本地复现（rclone 提供 S3 兼容端点）

```bash
brew install rclone
mkdir -p /tmp/s3data
rclone serve s3 --addr 127.0.0.1:59090 --auth-key foo,bar /tmp/s3data &

# 驱动级测试（建桶 → Put/Get/Stat/List/Delete）
CC_TEST_S3_ENDPOINT=http://127.0.0.1:59090 CC_TEST_S3_BUCKET=cc-team \
CC_TEST_S3_ACCESS_KEY=foo CC_TEST_S3_SECRET_KEY=bar \
go test ./internal/blob -run TestS3Live -count=1

# 服务级端到端：生成导出并下载
CC_PORT=6798 CC_BLOB_DRIVER=s3 CC_BLOB_S3_ENDPOINT=http://127.0.0.1:59090 \
CC_BLOB_S3_BUCKET=cc-team CC_BLOB_S3_ACCESS_KEY=foo CC_BLOB_S3_SECRET_KEY=bar \
./bin/cc-team -config data/config.json &
# 登录后 POST /api/plan-export，再 GET /api/plan-export/file?job=…&kind=html|xlsx|csv
```

实测结果（2026-11-30）：TestS3Live PASS；导出 job `exp-mx3ddagi-acd5` 三格式下载 200（html 8,437B / xlsx 6,806B / csv 897B），对象落在 `<bucket>/exports/exp-mx3ddagi-acd5-{html,xlsx,csv}`，本地 `data/exports` 为空。
