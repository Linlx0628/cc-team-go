# CC Team 部署与运维手册

> 适用版本：cc-team-go `main`（2026-11-30 验收）｜读者：运维/值班/SRE
> 目标：30 分钟内完成一套**可上线**的部署，并给出日常巡检、备份、升级、扩容与故障处置的固定动作。
> 相关文档：架构与验收见 `docs/QA-REPORT.md`，性能见 `docs/PERFORMANCE.md`，多实例 LB 见 `docs/LB-TEST.md`。

---

## 0. 一分钟选型

| 场景 | 形态 | 组件 | 命令入口 |
| --- | --- | --- | --- |
| 试用 / 10 人以内 / 单机 | **lite** | 单进程 + SQLite + 本地盘 | `deploy/dev/docker-compose.yml` 或原生二进制 |
| 正式团队 / 需要可靠备份 / 多实例 | **standard** | PostgreSQL 18 + Redis 7 + S3/本地盘 | `deploy/compose/docker-compose.yml` |
| 已有 K8s / 需要滚动升级与弹性 | **HA** | K8s + 外部 PG/Redis/S3 | `deploy/helm/` |

**硬性前提（standard/HA）**：多实例必须同时满足
1. `state.driver=redis`（限流/并发/粘性/熔断/选主共享）；
2. `blob.driver=s3` 或共享文件系统（评审工作区/导出产物共享）；
3. 数据库为 PostgreSQL/MySQL（SQLite 仅单实例）；
4. LB **不需要 sticky**（会话是服务端 Cookie，粘性只影响上游缓存命中，不影响正确性）。

---

## 1. 架构与进程

```
浏览器 ──TLS──> Nginx/Ingress ──> gateway ×N  (/v1/messages, /v1/responses, /v1/models, WS)
                                      │  Redis(限流/并发/粘性/熔断/选主)
                                      │  PostgreSQL(记账/配置/审计)
                                      │  S3/本地盘(评审工作区/导出)
Client(Claude Code/Codex) ──────> gateway
管理员 ────────────────────────> admin (/api/*, SPA, /wiki, /mcp)
后台任务 ───────────────────────> worker（单活跃，Redis 选主）
代码评审 ───────────────────────> review-worker ×N（任务租约）
```

单进程 `cc-team` = 以上全部角色；镜像里同时提供 `gateway/admin/worker/review-worker` 四个入口，可用同一镜像按角色拆 Deployment。

**状态分布（排障必读）**

| 状态 | 位置 | 丢失影响 |
| --- | --- | --- |
| 方案/成员/Key/配额/点数/记账/审计/评审记录 | PostgreSQL | 业务数据，必须备份 |
| 限流窗口、并发计数、粘性绑定、熔断冷却、gzip 探测结论、worker 选主 | Redis（`cc:` 前缀） | 可丢失：重启/删除后限流清零、粘性失效，不影响账务 |
| 评审工作区、导出文件、图片桥缓存 | S3 或本地 `blob` 目录 | 可重建，但建议备份 |
| 前端 SPA | `/usr/share/cc-team/web`（镜像内）/ `web/` 目录 | 缺失只影响页面，可用 `CC_WEB_DIR` 指向 dist |

---

## 2. 资源规格建议

| 规模 | 典型请求 | 建议 |
| --- | --- | --- |
| <20 人、<5k 请求/天 | 偶发 SSE | 2 vCPU / 4 GB，SQLite 或 PG 单机，50 GB 盘 |
| 20–100 人、1–5 万请求/天 | 峰值 20–50 并发 SSE | 4 vCPU / 8 GB，PG 18（2 vCPU/4 GB）+ Redis 7（1 GB），100 GB SSD |
| 100–300 人、10 万+ 请求/天 | 峰值 100–300 并发 | gateway 2×（4 vCPU/8 GB）+ admin 2×（2 vCPU/4 GB），PG 4 vCPU/16 GB，Redis 2 GB，LB 前置 |
| 超大流量 | —— | gateway 无状态水平扩；PG 读写分离/连接池（PgBouncer）；S3 走内网 |

要点：
- SSE 是长连接，`LimitNOFILE` 设 **1048576**（systemd 单元已带）；容器需 `ulimit nofile` 调高。
- gateway 进程内存 ≈ 100 MB 基线 + 在途请求体；**不要**按并发数 1:1 放大内存，Go GC 会自动回收。
- PG 连接池默认 `maxOpenConns 20`；多实例时按实例数 × 20 预留 PG `max_connections`，或上 PgBouncer。
- 带宽：客户端响应默认 gzip（JSON/SSE），实测出网降 99%+；上游请求体 gzip 由 auto 探测决定。

---

## 3. 准备前端产物（必做，否则后台 404/未构建页）

前端在独立仓库 `cc-team-vue`。**构建镜像/发行包前**同步到 `web/`：

```bash
cd cc-team-go
./scripts/sync-web.sh                 # 默认构建 ../cc-team-vue 并复制 dist → web/
# 或已有 dist：./scripts/sync-web.sh /path/to/cc-team-vue/dist
ls web/index.html                     # 必须存在
```

运行时查找顺序（`internal/admin/static.go`）：`CC_WEB_DIR` → `./web` → `../cc-team-vue/dist` → `dist` → `/usr/share/cc-team/web` → `/var/lib/cc-team/web`。
> Compose 已把 `../../web` 只读挂载到 `/usr/share/cc-team/web`；Helm 用带 `web/` 的镜像即可，持久卷不会覆盖该路径。

---

## 4. 方式一：Docker Compose（standard，推荐正式环境）

### 4.1 首次部署

```bash
cd cc-team-go
./scripts/sync-web.sh

cd deploy/compose
cat > .env <<'ENV'
POSTGRES_PASSWORD=<强随机密码>
CC_ADMIN_PASSWORD=<后台强密码>
CC_PORT=6789
ENV
docker compose up -d --build
docker compose ps
curl -fsS localhost:6789/health   | jq
curl -fsS localhost:6789/readyz   | jq
```

访问 `http://<server>:6789/`，管理员登录后：

1. 设置 → 方案配置：填上游地址、真实 Key、模型别名（或导入旧版 `config.json`）。
2. 设置 → 用户管理：建成员/虚拟 Key（`jx-` 前缀）。
3. 设置 → 方案组调度：默认组/Responses 组顺序。
4. 数据管理：如从旧版迁移，先执行 §8 的 ETL 再导入。

### 4.2 启用对象存储（可选）

`docker compose --profile s3 up -d` 启动 MinIO，然后在 `.env` 增加：

```
CC_BLOB_DRIVER=s3
CC_BLOB_S3_ENDPOINT=http://minio:9000
CC_BLOB_S3_BUCKET=cc-team
CC_BLOB_S3_ACCESS_KEY=...
CC_BLOB_S3_SECRET_KEY=...
```

### 4.3 TLS 与反向代理（必须）

Nginx 关键点（SSE 不能被缓冲）：

```nginx
server {
  listen 443 ssl http2;
  server_name cc.example.com;
  ssl_certificate     /etc/nginx/tls/fullchain.pem;
  ssl_certificate_key /etc/nginx/tls/privkey.pem;

  client_max_body_size 50m;          # 对应 server.maxRequestBodyMB
  proxy_http_version 1.1;
  proxy_set_header Host $host;
  proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
  proxy_set_header X-Forwarded-Proto $scheme;

  location / {
    proxy_pass http://127.0.0.1:6789;
    proxy_buffering off;             # SSE 必须关闭
    proxy_read_timeout 610s;         # > proxy.streamTimeout(600s)
    proxy_send_timeout 610s;
    gzip off;                        # 网关自己压缩，避免二次压缩
  }
}
```

> 若前面还有云 LB/WAF：同样关闭响应缓冲/压缩，健康检查用 `GET /health`（不要用 `/readyz` 做 liveness，DB 抖动会误杀）。

### 4.4 升级与回滚

```bash
git pull && ./scripts/sync-web.sh
docker compose build cc-team
docker compose up -d --no-deps cc-team   # 单实例滚动
docker compose logs -f --tail=100 cc-team
```

回滚：`docker compose down` 后切回上一镜像 tag（`image: cc-team:<old>`）；数据库迁移只做向前兼容的增表/加列，回滚旧版本前先 `pg_dump` 备份。

---

### 4.1 一键脚本（deploy/compose）

进入 `deploy/compose` 后可直接使用（脚本自动识别 external/standard compose）：

```bash
cd deploy/compose

./deploy.sh                 # 首次部署：校验环境/同步前端/构建/启动/等待 readyz
./deploy.sh --external      # 已有外部 PG/Redis（.env 配 CC_DB_DSN）
./update.sh                 # 更新：git pull + 前端构建 + 重建 + 健康检查
./update.sh --backup        # 更新前先备份（推荐生产）
./status.sh                 # 容器/健康/首页/资源/最近错误
./logs.sh --errors          # 只看错误日志
./backup.sh                 # PG dump + config/ + .env，默认保留 14 份
```

脚本会检查 `web/index.html` 是否存在（不是 `web/dist/index.html`），
`deploy.sh` 会自动把前端 `dist` 同步到 `web/` 根目录；`update.sh` 在缺少 pnpm
或前端源码时会沿用现有 `web/`。`COMPOSE_FILE` 或 `--external/--standard` 可强制
选择 compose 文件；同机 Docker 数据库会按 `.env` 的 `DB_DOCKER_NETWORK` 自动叠加
`docker-compose.same-host-db.yml`。

## 5. 方式二：单机 lite（SQLite，最省事）

```bash
cd cc-team-go && ./scripts/sync-web.sh
cd deploy/dev
CC_ADMIN_PASSWORD=<强密码> docker compose up -d --build
```

数据在 `cc-team-lite_appdata` 卷（`/var/lib/cc-team/{data.db,blobs,config.yaml}`）。

**备份（SQLite）**：

```bash
# 一致性备份：先停写 1 秒以内，再 VACUUM INTO
docker compose stop cc-team
docker run --rm -v cc-team-lite_appdata:/data -v "$PWD":/backup alpine \
  sh -c 'apk add -q sqlite && sqlite3 /data/data.db "VACUUM INTO '\''/backup/data-$(date +%F).db'\''"'
docker compose start cc-team
```

> lite 的 `state.driver=memory`：限流/并发/粘性不跨实例；**不要**对 lite 配多副本。

---

## 6. 方式三：原生 systemd（无容器）

```bash
# 1) 构建 release 包（含前端 web/）
cd cc-team-go && ./scripts/sync-web.sh
./deploy/packaging/build-release.sh v1.0.0
# 产物：dist/cc-team-v1.0.0-linux-amd64.tar.gz

# 2) 目标机安装
tar xzf cc-team-v1.0.0-linux-amd64.tar.gz -C /tmp/cc-team
sudo /tmp/cc-team/install.sh --config /tmp/cc-team/config.example.yaml
# install.sh 会：建 cc-team 用户、装二进制到 /usr/local/bin、web → /usr/share/cc-team/web、
# 单元写到 /etc/systemd/system、enable --now

# 3) 改配置后重启
sudoedit /etc/cc-team/config.yaml
sudo systemctl restart cc-team
journalctl -u cc-team -f
```

生产配置建议（`/etc/cc-team/config.yaml` 关键段）：

```yaml
server:
  listen: ":6789"
  trustProxyHeaders: true
  shutdownTimeoutSeconds: 20
database:
  driver: postgres
  dsn: "postgres://cc:cc@127.0.0.1:5432/cc_team?sslmode=disable"
redis: { url: "redis://127.0.0.1:6379/0" }
state: { driver: redis }
blob:  { driver: fs, fsDir: "/var/lib/cc-team/blobs" }
log:   { level: info, format: json }
admin: { sessionTTLHours: 168, cookieSecure: auto }
proxy:
  responseGzip: true
  upstreamRequestGzip: auto
```

systemd 单元已含 `LimitNOFILE=1048576`、`TimeoutStopSec=45`（优雅退出等待在途 SSE 与记账批次）、`ProtectSystem=strict` + `ReadWritePaths=/var/lib/cc-team`。

---

## 7. 方式四：Kubernetes（Helm）

```bash
# 前置：PG 18 / Redis 7 / S3 由外部提供；镜像已带 web/
cd cc-team-go
helm upgrade --install cc-team deploy/helm \
  -n cc-team --create-namespace \
  --set image.repository=registry.example.com/cc-team \
  --set image.tag=v1.0.0 \
  --set replicaCount=2 \
  --set database.dsn="postgres://cc:cc@pg.example.com:5432/cc_team?sslmode=disable" \
  --set redis.url="redis://redis.example.com:6379/0" \
  --set state.driver=redis \
  --set blob.driver=s3 \
  --set blob.s3.endpoint="https://s3.example.com" \
  --set blob.s3.bucket=cc-team \
  --set blob.s3.accessKey=... --set blob.s3.secretKey=... \
  --set ingress.enabled=true --set ingress.className=nginx \
  --set 'ingress.hosts[0].host=cc.example.com' \
  --set 'ingress.tls[0].secretName=cc-team-tls'
```

要点：
- 生产建议 `configFromSecret` 挂完整 `config.yaml`（含上游 Key），不要用 `--set` 传敏感值（`--set` 会进 release 记录）。
- `persistence.enabled` 仅 lite/单副本模式使用；HA 用 S3，避免 ReadWriteOnce 争抢。
- 探针：liveness `/health`，readiness `/readyz`；`terminationGracePeriodSeconds: 45`。
- worker 是**单活跃**：多副本没事，Redis 选主只有一个执行定时任务；review-worker 可多副本（任务租约）。
- 滚动升级 `maxUnavailable:0 / maxSurge:1`；升级前确保数据库迁移向后兼容（仅加列/加表）。
- 不要求 Ingress sticky；若使用云 LB，关闭 buffering/压缩。

---

## 8. 从旧 Node 版迁移（cc-etl，正式切换 SOP）

```bash
# 0) 选低峰，通知停写；先备份旧库与 config.json
# 1) 旧进程停写（或只读）
# 2) 迁移数据（幂等可重跑；先 DryRun 看数量）
cd cc-team-go
./bin/cc-etl -source /path/to/token-monitor/data.db \
  -target-driver postgres \
  -target-dsn "postgres://cc:cc@127.0.0.1:5432/cc_team?sslmode=disable" \
  -dry-run -verify

./bin/cc-etl -source /path/to/token-monitor/data.db \
  -target-driver postgres \
  -target-dsn "postgres://cc:cc@127.0.0.1:5432/cc_team?sslmode=disable" \
  -verify
```

- `cc-etl` 只读源库、保留自增 id/引用、`ON CONFLICT DO NOTHING` 可重跑；`-verify` 行数不符会失败。
- 旧 `config.json` 可直接 `-config` 指向启动（Go 版兼容读取）；确认无误后再把上游 Key 迁到新配置/保密管理。
- 切换：LB/端口把流量从旧 Node（6789）切到新 Go（6790）；旧进程保留 24h 只读以便回滚。
- 回滚：切回旧进程端口即可；PG 中的新数据不影响旧 SQLite（期间产生的用量会缺一段，可再用 ETL 反向补？**不支持反向**，回滚窗口内用量需手工对账）。

---

## 9. 配置字典（高频项）

| 配置 | 默认 | 说明 |
| --- | --- | --- |
| `server.listen` | `:6789` | `CC_LISTEN` 覆盖；`CC_PORT` 简写 |
| `server.maxRequestBodyMB` | 50 | 大上下文请求体上限 |
| `database.driver/dsn` | postgres | `CC_DB_DRIVER/CC_DB_DSN`；sqlite/mysql 亦支持 |
| `database.maxOpenConns` | 20 | 多实例需 PG 连接数 ≥ 实例×20+余量 |
| `redis.url` / `redis.prefix` | localhost / `cc:` | 多实例共享状态；`state.driver=redis` 才生效 |
| `state.driver` | memory | 多实例必须 redis |
| `blob.driver` | fs | `fs`/`s3`；多实例用 s3 或共享 FS |
| `proxy.responseGzip` | true | 客户端下行 gzip（JSON/SSE/静态）；`CC_PROXY_RESPONSE_GZIP=false` 关闭 |
| `proxy.upstreamRequestGzip` | auto | 上游请求体 gzip：auto 探测 / on / off；`profiles.*.requestGzip` 覆盖 |
| `proxy.timeout` / `streamTimeout` / `streamIdleTimeout` | 191s / 600s / 120s | 非流式/流式总超时/流式空闲断流 |
| `proxy.maxRetries` / `retryableStatusCodes` | 3 / 429,5xx | 同上游重试；429 可跨候选 failover |
| `proxy.maxConcurrentPerUser` / `rateLimitPerMinute` | 10 / 60 | 每用户并发/每分钟；`IPRateLimitPerMinute` 另配 |
| `admin.sessionTTLHours` / `cookieSecure` | 168 / auto | 会话；HTTPS 下 auto=secure |
| `log.level` / `format` / `requestSampleRate` | info / json / 0 | 访问日志采样 0–1；`CC_LOG_REQUEST_SAMPLE_RATE` |
| `upstreamQuota.*` | 关闭 | 巡检间隔/缓存/阈值；控制台令牌类需回环地址 |
| `codeReview.*` | 关闭 | 启用需 `git`、`ocr` 可执行文件与工作区目录 |

完整示例见 `config.example.yaml`；环境变量覆盖清单见 `internal/config/config.go:applyEnv`。

---

## 10. 日常运维

### 10.1 健康与监控

```bash
curl -fsS localhost:6789/health    # 存活（进程）
curl -fsS localhost:6789/readyz    # 就绪（DB/Redis 探测）
curl -fsS localhost:6789/metrics   # Prometheus 文本
```

建议告警（Prometheus 规则示例）：

```yaml
- alert: CCTeamHigh5xx
  expr: rate(cc_team_http_errors_total[5m]) > 0.2
  for: 10m
- alert: CCTeamUpstreamStalled
  expr: increase(cc_team_upstream_requests_total[5m]) == 0 and increase(cc_team_http_requests_total[5m]) > 0
  for: 10m
- alert: CCTeamInFlightHigh
  expr: cc_team_http_in_flight > 200
  for: 5m
```

关键指标：`cc_team_http_requests_total`、`..._errors_total`、`..._in_flight`、`cc_team_upstream_requests_total`、`cc_team_http_latency_ms_total`、`..._request_bytes_total`、`..._response_bytes_total`（gzip 后）。
业务层：后台 → 数据看板「错误记录/并发监控/上游额度」；`/api/stats` 带 ETag，前端 30s 轮询命中 304 不耗流量。

### 10.2 备份与恢复（standard）

```bash
# PostgreSQL（每日 + 变更前）
pg_dump -Fc -h 127.0.0.1 -U cc cc_team > /backup/cc_team-$(date +%F-%H%M).dump
# 恢复演练（空库）
createdb -h 127.0.0.1 -U cc cc_team_restore
pg_restore -h 127.0.0.1 -U cc -d cc_team_restore /backup/cc_team-xxx.dump

# S3/MinIO（评审工作区/导出产物，可选）
mc mirror --overwrite cc/cc-team /backup/s3/cc-team

# 配置自动备份：危险操作（导入覆盖/清空数据）前写入 <config 目录>/backups/
ls -lh /etc/cc-team/backups/ | tail
```

- Redis 是缓存/状态，**不备份**；故障后限流/粘性归零可接受。
- SQLite（lite）：停写后 `VACUUM INTO`（见 §5），同时复制 `blobs/`。
- **RPO/RTO 目标**：PG 每日全量 + 每小时 WAL 归档（可选）；RTO < 30 分钟（空库恢复 + 启动迁移）。

### 10.3 扩缩容

```bash
# Compose：默认单进程；多实例请用 Helm，或自行按角色拆 service（同镜像 command ["/usr/local/bin/gateway"]）
# Helm
helm upgrade cc-team deploy/helm -n cc-team --reuse-values --set replicaCount=4
```

前提：`state.driver=redis`、`blob.driver=s3`、PG 连接数足够；扩完后确认 `/readyz` 全绿、`worker` 仍只有一个活跃（Redis 锁）。

### 10.4 升级

1. `pg_dump` 备份；
2. 构建带新前端的新镜像/二进制（`sync-web.sh` → build）；
3. Compose：`docker compose up -d --no-deps cc-team`；Helm：`helm upgrade`（滚动 `maxUnavailable:0`）；
4. 观察 5 分钟：5xx、在途、上游成功率、SSE 首字延迟；
5. 出问题切回上一版本镜像；DB 迁移只加不删，可直接回退应用。

### 10.5 密钥与证书

- 管理员口令：首次用 `CC_ADMIN_PASSWORD` 环境变量；启动后自动转 scrypt 哈希写入配置，**随后删除该环境变量**。重置：重启一次带 `CC_ADMIN_PASSWORD=<新密码>`，再移除。
- 上游真实 Key：优先放在 Secret/配置中心；后台 UI 只回显掩码（`sk-****`）。
- TLS 证书：Ingress/Nginx 层续期；`admin.cookieSecure=auto` 在 HTTPS 下自动 Secure。

### 10.6 日志与时区

- JSON 到 stdout（`log.format=json`），由容器/journald 收集；访问日志采样 `log.requestSampleRate`（默认 0）。
- 全系统统计口径为**北京时间（UTC+8）**；服务器时区可任意，但 `TZ=Asia/Shanghai` 便于日志对照。
- 错误记录 7 天、会话统计 90 天、评审保留天数可在设置中调整。

---

## 11. 故障排查 Runbook

| 症状 | 先查 | 处置 |
| --- | --- | --- |
| 客户端返回 `400 {"detail":"There was an error parsing the body"}` | 上游是否 FastAPI 中转；日志有 `upstream gzip probe ... verdict=no` 吗 | **上游拒绝 gzip 请求体**。auto 模式会自动明文并缓存 6h；确认日志无反复 400。若仍出现：设置 → 方案 → `requestGzip: off`，或全局 `upstreamRequestGzip: off`。 |
| 大量 429 / 上游额度不足 | 后台「并发监控」「上游额度」「错误记录」；Redis `cc:rlstate:*` | 等待上游恢复或手工清限流状态：`redis-cli --scan --pattern 'cc:rlstate:*' \| xargs -r redis-cli del  # 也可加 cc:sticky:* / cc:circuit:* / cc:conc:*`；核对方案组顺序/额度池。 |
| 流式响应卡住/首字慢 | Nginx `proxy_buffering off`；`proxy.streamIdleTimeout`；上游状态 | 关闭缓冲/压缩；调大 `proxy_read_timeout`；确认上游 SSE 正常（`curl -N` 直连上游对比）。 |
| 登录 429 / 被锁 | 5 次失败/15 分钟锁定（**进程内**，多实例各自独立）；审计日志 | 等待窗口或重启 admin 进程；确认密码正确。 |
| 页面 404 / “前端未构建” | `web/index.html` 是否存在；`CC_WEB_DIR` | 执行 `./scripts/sync-web.sh` 重建镜像；或把 dist 挂到 `/usr/share/cc-team/web`。 |
| `/readyz` 失败 | PG/Redis 连通、DSN、密码、网络策略 | `pg_isready`、`redis-cli ping`；修复依赖后自动恢复。 |
| 记账延迟/缺记录 | store 异步队列（4096）、PG 慢查询 | 观察日志 `store batch`；检查 PG 锁/慢 SQL；正常 <1s 落库，无需干预。 |
| 评审任务卡住 | `review-worker` 是否运行；`git`/`ocr` 可执行；工作区磁盘 | `journalctl -u review-worker`；清租约/重试；设置里并发与超时。 |
| 上游额度一直“查询失败” | 控制台令牌是否过期；平台是否要求回环地址 | 重新授权（回环地址/SSH 隧道）；或手工填令牌；该功能允许暂缺（见 QA 报告 G5）。 |
| 多实例限流失效（限不住） | `state.driver` 是否 redis；Redis 是否共享 | 改为 redis；确认所有实例同一 `redis.prefix`。 |
| CPU 高但 QPS 不高 | 上游压缩/图片桥/评审 OCR；`/metrics` 字节与延迟 | 关闭图片桥高成本模型、降评审并发；查慢上游导致的 goroutine 堆积。 |

**紧急降级开关**

```yaml
proxy:
  responseGzip: false        # 排除压缩链路问题
  upstreamRequestGzip: "off" # 彻底禁用上游压缩
  imageBridge: { enabled: false }  # （若开启）图片桥降级
```

---

## 12. 安全基线

1. **必须 TLS**（Ingress/Nginx），HTTP 仅内网回环；
2. 管理员口令 ≥16 位随机；`CC_ADMIN_PASSWORD` 只在首次启动使用；
3. 上游 Key 存 Secret/配置中心，UI 掩码回显；禁止写入镜像；
4. `/metrics`、`/wiki` 按需限制来源（Nginx allow/deny 或内网）；
5. 数据库/Redis 不暴露公网，PG 开 SSL；Redis 设密码/ACL；
6. 容器以非 root 运行（chart 已设 `runAsNonRoot` + drop ALL）；
7. 备份加密（`pg_dump | age`），异地留存；
8. 审计日志（设置 → 操作日志）保留 ≥180 天，导出留档。

---

## 13. 压测与验收

```bash
# 一键验收（含 PG/前端/带宽）
./scripts/acceptance.sh

# 数据面压测（非流式）
go run ./cmd/cc-load -url http://127.0.0.1:6789/v1/messages -key jx-demo \
  -model <alias> -requests 20000 -concurrency 300 -json

# SSE 带宽对比
./scripts/bandwidth-test.sh -s -n 200 -c 20
```

基线（验收机，4 vCPU）：24,642 rps / 300 并发；SSE 12,987 rps / 120；8,000 请求 soak 0 失败；出网 gzip 后 -99.6%（详见 `docs/PERFORMANCE.md`）。

---

## 14. 上线检查清单

- [ ] `./scripts/sync-web.sh` 已执行，`web/index.html` 存在
- [ ] TLS 证书有效，Nginx 关闭 `proxy_buffering` / `gzip`
- [ ] `/health`、`/readyz`、`/metrics` 可从监控侧访问
- [ ] 管理员口令已改、`CC_ADMIN_PASSWORD` 已移除
- [ ] 上游方案/成员 Key/默认组配置完成，`/v1/messages` 实测 200
- [ ] Claude Code / Codex 各跑一轮真实请求（流式 + 大上下文）
- [ ] PG 每日备份任务已配置并演练恢复
- [ ] 告警规则已接入（5xx/在途/上游停滞）
- [ ] 多实例场景：`state.driver=redis`、共享 blob、LB 无 sticky
- [ ] 旧数据 ETL 完成且 `-verify` 通过；旧进程保留回滚窗口

---

## 15. 常见问题

**Q：能不能不用 PG，直接 SQLite 上生产？**
A：≤10 人、单实例可以；一旦要多实例或需要在线备份，必须 PG/MySQL。

**Q：为什么 LB 不需要 sticky？**
A：会话是服务端 Cookie；数据面粘性只是把同一会话尽量绑到同一上游方案（提高缓存命中），不做也不影响正确性。

**Q：前端源码为什么不在这个仓库？**
A：前后端分离，前端在 `cc-team-vue`；本仓库通过 `web/` 目录携带构建产物，`sync-web.sh` 负责同步。

**Q：改完配置要重启吗？**
A：后台保存的配置通过 `config.Manager` 热更新实时生效；只有 `server.listen`、数据库、Redis 等基础设施项需要重启。

**Q：如何彻底清空业务数据？**
A：设置 → 数据管理 → 清空数据（需口令，SQLite 自动备份）；PG 场景请先 `pg_dump`，清空后无法在页面撤销。


## 预算告警巡检

「设置 → 预算告警」配置的规则由 worker 的 `budget-alerts` 任务执行，**只读聚合数据，不经过请求链路**。默认每 15 分钟跑一次（设置里可改 1–1440 分钟），多副本只有 leader 实例执行。

```sql
-- 最近的告警
SELECT id, kind, scope, target, level, threshold, period_key, used, limit_tokens, status, created_at
FROM budget_alerts ORDER BY id DESC LIMIT 20;

-- 某成员当月计权用量（与告警口径一致）
SELECT SUM(COALESCE(billing_weighted_tokens, weighted_tokens))
FROM usage_daily
WHERE user_key = 'jx-…' AND date >= date_trunc('month', now())::date;
```

排查：
- 不产生告警：确认「启用预算规则评估」已勾选、规则上限 > 0、目标存在（`jx-…`/后端后缀/`*`），并点「立即评估」看返回的 `checked/created/problems`。
- 重复轰炸：同一 `(kind,scope,target,period_key,level)` 有唯一索引，正常不会重复；若换月后重新提醒属预期。
- 不推送只落库：通知渠道未启用或去重命中；看「通知设置」和 `notifier` 日志。
- 关闭：取消「启用预算规则评估」并保存；历史告警保留，可在页面确认或按运维策略归档。
- 时区：月度/今日均按北京时间计算；数据库里的 `date` 是北京时间日期字符串。

## 旧版数据迁移（后台页面）

从旧 Node.js 网关切换到 Go 版本时，可在后台「设置 → 系统与运维 → 数据迁移」完成：上传 `data.db` → 预检（只读，显示 32 张表行数）→ 勾选备份 + 输入 `MIGRATE` → 导入并显示校验结果。

- 必需文件：旧 `token-monitor/data.db`（SQLite）；可选旧 `config.json`（方案/成员/Key/额度池/通知）。
- 导入旧 config 会接管业务配置，但保留当前部署配置（listen/database/redis/state/blob/admin 口令）及预算/报表/智能路由；覆盖前自动备份为 `<config>.pre-migration-<时间>`。
- 只插入不覆盖，重复执行按主键跳过；正式切换建议停旧进程、`sqlite3 .backup` 快照、在空目标库导入一次。
- 单文件上限 512MB；SQLite 作为目标库时建议低峰执行。
- 等价 CLI：`./bin/cc-etl -source … -target-driver … -target-dsn … [-dry-run|-verify]`。
- 详见 `wiki/migration.md`。

## 诊断包（排障第一入口）

值班遇到 400/429/SSE 卡住/响应慢时，先导出诊断包，不要逐页翻：

```bash
# 方式 A：CLI（推荐，不依赖浏览器；在部署目录执行）
./cc-team -config /etc/cc-team/config.yaml -diagnostics /tmp/cc-team-diag.zip

# 方式 B：后台 → 设置 → 诊断工具 → 生成诊断包
```

包里 7 个文件：

| 文件 | 内容 | 脱敏 |
| --- | --- | --- |
| `meta.json` | 版本、Go 运行时、数据库/状态驱动、生成时间 | — |
| `config.json` | 运行配置快照 | Key/Token/Webhook/密码全部 `***`；upstream URL 的 userinfo 与 `api_key` 参数掩码；成员 Key 只保留数量 |
| `checks.json` | DB/共享状态连通与延迟、迁移版本、核心表行数（单表 1.5s 超时） | — |
| `errors.json` | 最近 100 条错误 | userKey/路径/错误文本中的 `jx-` 令牌掩码 |
| `audit.json` | 最近 50 条管理员审计 | actor/target/detail 中的令牌掩码 |
| `metrics.json` | goroutine/内存/GC/DB 连接池 + 数据面快照（inflight/熔断/限额到期/gzip 探测结论/粘性数量） | — |
| `problems.json` | 生成失败的部件；空数组 = 全部成功 | — |

排查顺序：`problems.json` → `checks.json`（DB/状态是否通、迁移是否一致）→ `errors.json` + `metrics.json`（熔断/限流/gzip）→ `config.json`。
⚠️ 诊断包含上游地址与配置结构，**仅限内部流转**，发给同事后建议删除本地文件。


## 周报/月报（P1-4）

- 页面：设置 → 周报 / 月报；接口 `GET/POST /api/report-settings`、`POST /api/reports/run?kind=weekly|monthly`。
- 调度：worker `reports` 每分钟检查，命中设定星期/小时或每月日期后发送；leader 实例执行，`state.SetNX("report:sent:<kind>:<date>")` 去重。
- 发送走现有通知渠道；渠道未启用时报告跳过（页面提示未发送）。
- 手动发送核验渠道：`curl -X POST -H 'X-CSRF-Token: ...' 'http://<host>/api/reports/run?kind=weekly'`（需管理员会话）。
- 配置保存在 `reports` 段：`enabled/weeklyDay/weeklyHour/monthlyDay`，保存立即生效。

## 缓存洞察（P1-3）

- 页面：设置 → 缓存洞察；接口 `GET /api/cache-insights?days=7|30|90`（也接受 from/to）。
- 只看聚合数据：`usage_daily_model` / `usage_session`，无新写路径。
- 牌价缺失时 ROI 显示 —，同时页脚列出未定价模型；牌价配置见「产出质量 → 产出设置」。
- 核对 SQL：`SELECT profile, model, SUM(cache_read), SUM(input_tokens), SUM(cache_creation) FROM usage_daily_model WHERE date >= date('now','-30 day') GROUP BY 1,2;`

## 成本归因（P0-3）

- 页面：设置 → 成本归因；接口 `GET /api/cost-attribution?dimension=project|repo|member&from&to&format=csv`。
- 项目维度要求客户端注入 `X-CC-Project: <项目名>`（Claude Code：`ANTHROPIC_CUSTOM_HEADERS`）；未注入的流量不进入项目维度。
- 数据表 `project_usage_daily` 由记账异步批次顺带 upsert，无逐请求写；核对：`SELECT date, project, SUM(weighted_tokens) FROM project_usage_daily GROUP BY 1,2 ORDER BY 1 DESC LIMIT 20;`
- 等值成本依赖「产出设置 → 成本牌价」；牌价缺失时页面会标注「未定价」，成本为 0 属预期。

## 评审质量与合并门禁（P0-4）

- 页面：设置 → 评审质量；数据只读聚合 `code_review_runs` / `code_review_comments`，不经过请求链路。
- 门禁接口：`GET /api/review/gate?repo=<仓库ID>`，`Authorization: Bearer <codeReview.gateToken>`；`pass=false` 表示未解决运行/意见超过阈值。
- 门禁统计**全部未解决积压**，不受页面 7/30/90 天窗口影响；关闭「启用质量门禁」时 `pass=true`，只做展示。
- CI 建议：在合并前调用；失败时把 `blocking` 数组打印到日志，便于开发者定位运行 ID。
- 轮换 Token：设置 → 评审质量 → CI Token 填写新值保存；旧 Token 立即失效。
- 排查：门禁 401 检查 Token 是否配置/是否带 `Bearer ` 前缀；`pass` 与页面未解决数不一致时先确认是否选了同一仓库。

## 智能路由 v2（P1-2）

- 页面：设置 → 智能路由；接口 `GET/POST /api/smart-routing`。
- 评分由 leader worker 每 30 秒从进程内计数器汇总，网关热路径只读内存快照，无网络/锁开销。
- 模式：`off` 静态；`observe` 只评分；`active` 组内重排。建议先 observe 1–3 天。
- 回退：把 mode 改回 `off` 立即恢复静态顺序；重启后快照清空，首轮 30 秒内为静态度。
- 评分公式：`latencyMs × weightLatency + errorRate × 1000 × weightErrors`，低分优先。
- 注意：只组内重排，不改变额度池/点数/协议/熔断/失败切换语义；样本 <100 时评分抖动大。
