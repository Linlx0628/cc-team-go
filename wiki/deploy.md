# 部署与运维

CC Team 是一个 Go 单仓库多进程项目：同一份代码编译出 `cc-team`、`gateway`、`admin`、`worker`、`review-worker` 五个角色二进制（另有 `cc-etl` 迁移工具、`cc-load` 压测工具）。所有角色共用同一份 `config.yaml` 与同一套数据库迁移。

> 本文默认部署 Linux（amd64/arm64）；页面与报表时间口径为北京时间（UTC+8）。

## 部署形态总览

| 形态 | 目录 | 适用 | 数据库 | 共享状态 |
| --- | --- | --- | --- | --- |
| lite（本地/小团队） | `deploy/dev/` | 单机、单进程 | SQLite | memory + 本地 FS |
| standard（推荐生产） | `deploy/compose/` | 单机或小集群 | PostgreSQL 18 | Redis 7 + 对象存储 |
| 原生二进制 + systemd | `deploy/packaging/` | 自管主机 | 任选 | 任选 |
| Kubernetes | `deploy/helm/`（Helm chart，多副本需 PG/Redis/S3） | 大规模 | PG/MySQL | Redis + S3 |

三种形态共用同一二进制、同一 schema、同一迁移集，区别只在 `config.yaml` 的 `database` / `state` / `blob` 三段。

## 一、Docker Compose

### 1. lite（SQLite，单进程）

```bash
cd deploy/dev
docker compose up -d --build
# 打开 http://localhost:6789/settings
```

要点：

- 容器内跑的是 `cc-team`（all-in-one），数据卷 `appdata` 挂到 `/var/lib/cc-team`，SQLite 文件与 blob 都在这里。
- 默认管理员口令来自 `CC_ADMIN_PASSWORD`（缺省 `change-me-now`），**首次部署务必覆盖**：
  `CC_ADMIN_PASSWORD='强口令' docker compose up -d --build`
- `database.autoMigrate` 默认开启（不显式配置即执行内嵌迁移），lite compose 纯环境变量启动也会自动建表；要关闭请显式写 `autoMigrate: false` 并自行管理 schema（详见[数据库与迁移](#六数据库与迁移)）。
- 健康检查用 `wget -qO- http://127.0.0.1:6789/health`。
- SQLite 无法水平扩展，多实例必须换 PostgreSQL/MySQL + Redis。

### 2. standard（PostgreSQL 18 + Redis 7，可选 MinIO）

```bash
cd deploy/compose
POSTGRES_PASSWORD='db-pass' CC_ADMIN_PASSWORD='强口令' docker compose up -d --build
```

compose 文件包含 `postgres:18-alpine`、`redis:7-alpine`、`minio/minio`（`--profile s3` 时启用）与 `cc-team` 本体，环境变量示例：

```yaml
environment:
  CC_LISTEN: ":6789"
  CC_DB_DRIVER: postgres
  CC_DB_DSN: "postgres://cc_team:${POSTGRES_PASSWORD}@postgres:5432/cc_team?sslmode=disable"
  CC_REDIS_URL: "redis://redis:6379/0"
  CC_STATE_DRIVER: redis
  CC_ADMIN_PASSWORD: "${CC_ADMIN_PASSWORD}"
  CC_LOG_LEVEL: info
  CC_LOG_FORMAT: json
```

> ⚠️ 注意：`applyEnv` 只识别「环境变量」一节列出的变量。`CC_ADMIN_USERNAME`、`CC_BLOB_S3_ENDPOINT/BUCKET/ACCESS_KEY/SECRET_KEY/REGION/FORCE_PATH_STYLE` 已在 v2 生效（见下表），但更推荐把 S3 凭据放进 `config.yaml` 或 secrets。

### 3. 拆分角色

standard 形态也支持把角色拆开（同一镜像换 command）：

```yaml
command: ["/usr/local/bin/gateway"]        # 数据面，可横向复制
command: ["/usr/local/bin/admin"]          # 控制面 + SPA，可横向复制
command: ["/usr/local/bin/worker"]         # 定时任务（单活跃）
command: ["/usr/local/bin/review-worker"]  # 代码评审队列（可多副本，任务级租约）
```

拆分后建议把 `config.yaml` 以只读方式挂进容器，并用 `-config /etc/cc-team/config.yaml` 指定。

## 二、原生单二进制 + systemd

```bash
make build                     # 产物在 bin/
sudo cp bin/cc-team /usr/local/bin/
sudo mkdir -p /etc/cc-team /var/lib/cc-team
sudo cp config.example.yaml /etc/cc-team/config.yaml
sudo vi /etc/cc-team/config.yaml
sudo /usr/local/bin/cc-team -config /etc/cc-team/config.yaml
```

生产建议写 systemd unit（`deploy/packaging/cc-team.service` 可直接参考）：

```ini
[Service]
User=cc-team
WorkingDirectory=/var/lib/cc-team
ExecStart=/usr/local/bin/cc-team -config /etc/cc-team/config.yaml
Restart=on-failure
TimeoutStopSec=45
LimitNOFILE=1048576
Environment=CC_LOG_FORMAT=json
```

常用运维命令：

```bash
systemctl enable --now cc-team
systemctl status cc-team
journalctl -u cc-team -f
```

## 二·五、Kubernetes（Helm）

`deploy/helm/` 提供可直接安装的 chart（all-in-one 镜像，`replicaCount>1` 即可水平扩展）：

```bash
helm upgrade --install cc-team deploy/helm -n cc-team --create-namespace -f my-values.yaml
```

- 默认从 values 生成 `config.yaml`（`server.listen` / `database` / `redis` / `state` / `blob`）；也可用 `config:` 直接提供完整配置
- 管理口令用 `adminPassword`（写入 Secret 并以 `CC_ADMIN_PASSWORD` 注入，首次启动自动哈希；留空则需在配置里提供 `admin.passwordHash`）
- 探针：`/health`（liveness）、`/readyz`（readiness，DB ping）、`/metrics`（Prometheus）
- 标准 HA 模式要求 `database.driver=postgres|mysql`、`state.driver=redis`、`blob.driver=s3`；多副本时不要用 `state.driver=memory`
- lite 模式用 `replicaCount=1` + `database.driver=sqlite` + `state.driver=memory` + `persistence.enabled=true`
- 详细示例与升级/回滚说明见 `deploy/helm/README.md`

## 三、deb/rpm 风格安装包

`deploy/packaging/build-release.sh` 会构建 linux 发行包（tar.gz + sha256，内含 5 个角色二进制、systemd unit 与 `install.sh`）：

```bash
./deploy/packaging/build-release.sh v0.1.0
# 产物：dist/cc-team-v0.1.0-linux-amd64.tar.gz
sudo ./dist/cc-team-v0.1.0-linux-amd64/install.sh --config /path/to/config.yaml
```

`install.sh` 会创建 `cc-team` 用户、`/var/lib/cc-team`、`/etc/cc-team`，安装二进制与 unit，`daemon-reload` 后 `enable --now`。

## 四、角色与进程

| 二进制 | 角色 | 职责 | 是否可横向扩展 |
| --- | --- | --- | --- |
| `cc-team` | all-in-one | 全部功能（lite 与小团队） | SQLite 时否 |
| `gateway` | 数据面 | `/v1/messages`、`/v1/responses`（含 WS）、`/v1/models` | 是（无状态） |
| `admin` | 控制面 | 管理 API + SPA 静态资源 | 是（无状态） |
| `worker` | 后台任务 | 剪枝、自动调额、上游额度刷新、告警、导出（单活跃） | 否（选主） |
| `review-worker` | 代码评审 | 评审队列、OCR 子进程、工作区清理 | 是（任务级租约） |

`worker` 与 `review-worker` 需要数据库；`gateway` 需要数据库 + Redis（多实例时）。

## 五、配置文件

- 路径由 `-config` 指定，缺省 `config.yaml`；**同一份 YAML/JSON 都能读**，旧版 `config.json` 可直接 `-config /path/to/config.json`（字段名兼容）。
- 所有键可选，未写则使用 `internal/config` 内置默认值；建议从 `config.example.yaml` 复制后只改部署相关段。
- 内置段（`profiles` / `users` / `quotaPools` / `checkIn` / `pointBudgets` …）由管理后台维护，通常不需要手改。

### 1. 关键默认值（代码默认，非示例值）

| 段 | 键 | 代码默认 | 说明 |
| --- | --- | --- | --- |
| `server` | `listen` | `:6789` | 由顶层 `port` 推导 |
| | `readHeaderTimeoutSeconds` / `idleTimeoutSeconds` | 10 / 120 | |
| | `shutdownTimeoutSeconds` | 15 | 优雅退出上限 |
| | `maxRequestBodyMB` | 50 | |
| | `trustProxyHeaders` | false | 反代后开启 |
| `database` | `driver` | `sqlite` | `postgres` / `mysql` / `sqlite` |
| | `dsn` | `cc-team.db` | SQLite 是文件路径 |
| | `maxOpenConns` | 4（SQLite）/ 20（其他） | |
| | `connMaxLifetimeSeconds` | 1800 | |
| | `autoMigrate` | 未配置即 true | 启动时自动迁移（显式 false 关闭） |
| `state` | `driver` | 空→有 `redis.url` 则 `redis`，否则 `memory` | 多实例必须 `redis` |
| `redis` | `prefix` / `timeoutMs` | `cc-team` / 1000 | |
| `blob` | `driver` | 空→有 `s3.bucket` 则 `s3`，否则 `fs` | |
| | `fsDir` | `blobs` | |
| `admin` | `username` / `sessionTTLHours` / `cookieSecure` | `admin` / 168 / `auto` | |
| `log` | `level` / `format` | `info` / `json` | |
| `proxy` | `timeout` / `streamTimeout` | 180000 / 600000 ms | |
| | `maxRetries` / `retryDelay` | 3 / 1000 ms | |
| | `maxConcurrentPerUser` / `rateLimitPerMinute` | 5 / 60 | |
| | `ipRateLimitPerMinute` | 120 | |
| | `circuitBreakerFailures` / `circuitBreakerCooldown` | 5 / 30000 ms | |
| | `streamIdleTimeout` / `stickySessionTtlSeconds` | 120000 / 300 | |
| | `rateLimitFallbackSeconds` | 120 | |

> ⚠️ `config.example.yaml` 里的 `proxy.timeout: 191000`、`maxConcurrentPerUser: 10`、`shutdownTimeoutSeconds: 20` 等是**示例值**，与代码默认值不同；以代码默认值为准。

### 2. 管理员口令

有三种来源，按优先级：

1. `admin.passwordHash`：scrypt 哈希（推荐，生产写这个）。
2. `CC_ADMIN_PASSWORD` 环境变量：写入 `dashboardPassword`，**首次启动自动哈希进 `passwordHash` 并清空明文**。
3. 旧版 `dashboardPassword` 明文（仅迁移用，首启同样自动哈希并清空）。

以上都为空时管理 API **免登录**，只适合本机开发。

### 3. 环境变量（仅这些生效）

| 变量 | 作用 |
| --- | --- |
| `CC_LISTEN` | 监听地址，覆盖 `server.listen` |
| `CC_PORT` | 端口，覆盖 `port` |
| `CC_ADMIN_PASSWORD` | 管理员口令（首启转哈希） |
| `CC_DB_DRIVER` / `CC_DB_DSN` | 数据库驱动与 DSN |
| `CC_REDIS_URL` | Redis 地址（给 `state=redis` 用） |
| `CC_STATE_DRIVER` | `memory` / `redis` |
| `CC_BLOB_DRIVER` | `fs` / `s3` / `memory` |
| `CC_BLOB_FS_DIR` | 本地对象存储根目录（默认 `./data/blobs`） |
| `CC_BLOB_S3_ENDPOINT` / `CC_BLOB_S3_BUCKET` / `CC_BLOB_S3_ACCESS_KEY` / `CC_BLOB_S3_SECRET_KEY` / `CC_BLOB_S3_REGION` / `CC_BLOB_S3_FORCE_PATH_STYLE` | S3/MinIO/OSS 等对象存储配置 |
| `CC_ADMIN_USERNAME` | 管理员用户名（默认 `admin`） |
| `CC_PROXY_RESPONSE_GZIP` | `true`/`false`，客户端响应 gzip 开关（默认 true） |
| `CC_LOG_LEVEL` / `CC_LOG_FORMAT` | 日志级别 / 格式 |
| `CC_LOG_REQUEST_SAMPLE_RATE` | 访问日志采样率 0–1（0 关闭；高流量建议 0.01–0.1），字段 method/path/status/bytes/ms/ip |
| `CC_CLAUDE_PROJECTS_DIR` | 可选，Claude Code 本机会话目录（默认 `~/.claude/projects`），用于会话标题增强 |
| `CC_CODEX_DIR` | 可选，Codex 本机会话目录（默认 `~/.codex`），用于会话标题增强 |

运行时附加（由具体角色读取，不写进 `applyEnv`）：

| 变量 | 作用 | 默认 |
| --- | --- | --- |
| `CC_WEB_DIR` | SPA 构建目录 | 自动探测 `web/`、`../cc-team-vue/dist` 等 |
| `CC_WIKI_DIR` | wiki 目录 | `wiki` |
| `CC_EXPORT_DIR` | 报表导出目录 | `./data/exports` |
| `CODE_REVIEW_TICK_MS` | 评审调度 tick | 60000 ms |

## 六、数据库与迁移

- **PostgreSQL 18**（生产推荐）：`driver: postgres`，DSN 形如 `postgres://user:pass@host:5432/cc_team?sslmode=disable`。
- **MySQL 8.x**：`driver: mysql`，注意 `utf8mb4`；主键/唯一索引列是 `VARCHAR(64)`；MySQL 不支持给 `TEXT` 建直接索引/默认值。
- **SQLite**（lite）：`driver: sqlite`，DSN 是文件路径；驱动自动加 `busy_timeout`、WAL、`synchronous=NORMAL`、`foreign_keys=1`。单进程可用，不可水平扩展。

> **迁移开关**：`database.autoMigrate` 未配置时默认 **true**，启动时自动执行未应用的迁移；显式设为 `false` 则进程照常启动但**不会建表**（已自行管理 schema 的部署才需要），此时统计/用户/审计等接口会报 `no such table: …`。
> 迁移是逐文件、单事务、记录在 `schema_migrations`，可重复执行。

迁移文件按方言内嵌在二进制里（`migrations/embed.go`），启动时若 `database.autoMigrate: true` 会自动执行未应用的迁移（每文件一个事务，记录在 `schema_migrations`）。首次部署建议保持 `autoMigrate: true`；生产后续升级建议先备份再迁移。

> 注意：`admin` 角色只在 `autoMigrate` 为 true 时迁移；`review-worker` 启动时会强制迁移（保证评审队列能跑）。`gateway`/`worker` 跟随配置。

## 七、多实例与负载均衡

要横向扩展 `gateway`/`admin`，必须同时满足：

1. `state.driver: redis`（限流、并发计数、粘性会话、熔断、选主都放 Redis）。
2. `blob.driver: s3`（导出报表产物等生成文件进对象存储；评审工作区仍要求 worker 本地卷/任务亲和）。
3. 负载均衡**不要求 sticky**（管理会话是服务端 Cookie，不依赖连接粘性）。

反向代理要点（nginx）：

面板 JSON/静态资源本身不压缩，可在同一 server 块开启（SSE 不会被压缩）：

```nginx
gzip on;
gzip_types application/json application/javascript text/css text/plain;
gzip_min_length 1024;
```

```nginx
location /v1/responses {
    proxy_pass http://cc_team_gateway;
    proxy_http_version 1.1;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
    proxy_set_header Host $host;
    proxy_read_timeout 3600s;
    proxy_buffering off;
}
location / {
    proxy_pass http://cc_team_admin;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_read_timeout 300s;
}
```

- WebSocket（`/v1/responses`）必须透传 `Upgrade`/`Connection`，并调大 `proxy_read_timeout`，否则长连接会被反代掐断。
- 只有反代可信时才开启 `server.trustProxyHeaders: true`（否则客户端可伪造 `X-Forwarded-For` 绕过 IP 限流）。

## 八、健康检查、就绪与指标

| 路径 | 说明 |
| --- | --- |
| `GET /health` | 所有角色都有：`{status, ready, role, version, uptime_seconds, time}`；数据库 ping 失败时 `status=degraded`、`ready=false`，HTTP **503** |
| `GET /readyz` | 就绪探针：依赖正常 `{"status":"ready"}`；失败 503 `{"status":"unready","error":"database unavailable"}` |
| `GET /metrics` | Prometheus 文本（HTTP 请求、上游延迟、并发等） |

> ⚠️ 当前 `/readyz` 与 `/metrics` 只在 **all-in-one（`cc-team`）** 进程挂载。拆分角色（`gateway`/`admin`/`worker`/`review-worker`）只有 `/health`——用 `/health` 做存活/就绪探针。
> ⚠️ `/health` 与 `/readyz` 的就绪只做**数据库连接 ping**，不校验 schema：未执行迁移时它们仍可能返回 ready，而业务接口报 `no such table`。首次部署请先按[数据库与迁移](#六数据库与迁移)建表。

日志默认 JSON 到 stdout（`log.format: json`，`level: info`），可直接被容器日志采集。健康检查示例：

```bash
curl -fsS http://127.0.0.1:6789/health
curl -fsS http://127.0.0.1:6789/readyz
curl -fsS http://127.0.0.1:6789/metrics | head
```

## 九、优雅退出

进程收到 `SIGINT`/`SIGTERM` 后停止接受新连接、等待在途请求与后台任务，超时由 `server.shutdownTimeoutSeconds` 控制（代码默认 15s，示例 20s）。systemd 的 `TimeoutStopSec=45` 已留出余量；**不要用 `kill -9`**，会丢失在途流式响应与内存中的并发计数。

## 十、备份与恢复

> ⚠️ 当前 Go 版**没有内置自动备份**。请用外部定时任务：

```bash
# PostgreSQL（每日）
pg_dump -Fc "$DSN" > /backup/cc-team-$(date +%F).dump

# SQLite（每日，服务停机或用 .backup 在线备份）
sqlite3 /var/lib/cc-team/data.db ".backup '/backup/cc-team-$(date +%F).db'"

# 配置
cp /etc/cc-team/config.yaml /backup/config-$(date +%F).yaml
```

恢复：停服 → 还原数据库 → 还原 `config.yaml` → 启动（迁移会补齐缺失表）。跨版本回滚不保证兼容新 schema，升级前务必先备份。

## 十一、从旧版迁移数据（cc-etl）

旧版 Node 的 SQLite 文件（`data.db`）可用 `cc-etl` 一次性导入新库：

```bash
./bin/cc-etl \
  -source /path/to/old/data.db \
  -target-driver postgres \
  -target-dsn "postgres://cc_team:pass@localhost:5432/cc_team?sslmode=disable" \
  -verify
```

| 参数 | 说明 |
| --- | --- |
| `-source` | 旧 SQLite `data.db`（必填） |
| `-target-driver` | `postgres`（默认）/`mysql`/`sqlite` |
| `-target-dsn` | 目标 DSN |
| `-tables` | 只迁移指定表（逗号分隔） |
| `-batch` | 每批行数，默认 1000 |
| `-dry-run` | 只读校验，不写目标 |
| `-verify` | 写完后逐表比对行数/校验和 |

特性：幂等，可重复执行（第二次导入 inserted 0）；SQLite → SQLite / PG18 / MySQL 8.4 三库验证过一致（见 `docs/VALIDATION.md`）。

## 十二、压测（cc-load）

```bash
./bin/cc-load -url http://127.0.0.1:6789/v1/messages -key jx-yourkey \
  -profile glm -model glm-4-plus -n 3000 -c 300
./bin/cc-load -stream -n 1200 -c 120
```

输出吞吐与 p50/p95/p99/max 延迟。参考基线（单实例 SQLite + 同机 mock 上游）：非流式 3000 请求/并发 300 ≈ 24,642 rps（p95 17ms）；SSE 流式 1200/120 ≈ 12,987 rps（p95 14ms）。压测前先把 `proxy.ipRateLimitPerMinute`（默认 120）与 `proxy.rateLimitPerMinute`（默认 60）调大，否则会打到限流。

## 十三、代码评审的系统依赖（可选功能）

代码评审由 `review-worker` 调外部 OCR CLI 完成，不属于网关运行时依赖；启用前确认：

| 依赖 | 要求 | 安装 |
| --- | --- | --- |
| Git | ≥ 2.41 | 系统包管理器 |
| OpenCodeReview（OCR） | 最新版 CLI，登录可用 | `npm i -g @alibaba-group/open-code-review` |
| OpenSSH client | 私有仓库克隆 | 系统包管理器 |

容器镜像只装了 `ca-certificates`、`tzdata` 与 5 个角色二进制；**若在容器里跑评审，需要自行在镜像中安装 git/openssh/OCR**。评审工作区默认落在 `code-review-workspaces/`，大仓库注意磁盘与 inode。

评审引擎行为要点（排障用）：OCR 以独立 HOME 运行（`HOME=<工作区>/ocr-home`）；自定义 provider 的 `url` 是 **API base**（实际请求 `POST <url>/messages`）；`--exclude` 逗号分隔；`--timeout` 是每个子任务的分钟数；`--max-tokens-budget 0` 表示不限，超预算时任务以 `status=partial` 结束（退出码 0，网关可 resume 续评）；`--resume` 会校验 standard 身份；单请求超时用 `OCR_LLM_TIMEOUT`（默认 300s）；即使评审失败也会产出 JSON。

### Webhook 自动评审的网络要求

- 代码平台必须能访问网关的 `POST /api/code-review/webhook`；容器部署时填**宿主机可达地址**，不要填 `127.0.0.1`。
- 推荐用 https 反向代理域名；自签证书需在平台侧关闭 SSL 校验。
- 在设置页点「测试」应返回 2xx，否则先查网络与 secret。

## 十四、前端资源（SPA）

前端在独立仓库 `cc-team-vue`，构建产物 `dist/` 由 `admin`（或 all-in-one）托管：

- 目录解析顺序：`Options.StaticDir`（代码内嵌时）→ `CC_WEB_DIR` → 依次找含 `index.html` 的 `web/`、`../cc-team-vue/dist/`、`dist/`、`../web/`。
- ⚠️ 当前 Go 版**未把 SPA 嵌入二进制**（`go:embed` 只有迁移与评审标准）。发布镜像/安装包需额外带 `dist/` 并用 `CC_WEB_DIR` 指向它，否则页面 503（API 仍可用）。
- 缓存策略：`assets/` 或带 8+ 位 hash 的静态资源 `Cache-Control: public, max-age=604800, immutable`；`index.html` 不缓存 + ETag。
- 未知路径回退 `index.html`（SPA 路由）；`/api`、`/v1`、`/health`、`/readyz`、`/metrics` 永不回退。

wiki 静态站点（docsify）默认从进程工作目录下的 `wiki/` 提供，可用 `CC_WIKI_DIR` 改；wiki 免登录访问（`/wiki/`）。

## 十五、升级与回滚

1. 备份数据库与 `config.yaml`（见「备份与恢复」）。
2. 替换二进制（或拉新镜像）→ `systemctl restart cc-team`（拆分部署则逐个角色滚动重启）。
3. 观察 `/health` 与日志；`autoMigrate` 会自动补迁移。
4. 回滚：换回旧二进制 + 还原备份数据库。**不保证**旧二进制能直接读新 schema，回滚必须连数据库一起回滚。

## 十六、常见运维问题

| 现象 | 排查 |
| --- | --- |
| 页面 503 / `spa_unavailable` | 未找到 SPA 构建目录，设置 `CC_WEB_DIR` |
| 接口报 `no such table` / 统计全空 | 检查是否显式设置了 `database.autoMigrate: false`（默认开启）；开启后重启即可自动补迁移 |
| 管理 API 直接放行 | `admin.passwordHash` 与 `dashboardPassword` 都为空——设置口令 |
| 多实例后限流失效 | `state.driver` 仍是 `memory`，改 `redis` 并确认 `CC_REDIS_URL` |
| 流式响应被反代中断 | nginx 未透传 `Upgrade`/`Connection` 或 `proxy_read_timeout` 太小 |
| 连接数打满/文件句柄报错 | 调 `LimitNOFILE`、`database.maxOpenConns`、`proxy.maxConcurrentPerUser` |
| 客户端 IP 都是反代 IP | `server.trustProxyHeaders: true` 且反代传 `X-Forwarded-For` |
| 评审任务堆积 | `review-worker` 未启动 / `codeReview.maxParallelJobs` 太小 / OCR 登录失效 |
