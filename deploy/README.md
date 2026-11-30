# deploy

三种交付形态共用同一二进制、同一配置 schema 与同一迁移集：

- `dev/`：本地开发 / 单机 lite（SQLite + 本地 blob），`docker compose up`。
- `compose/`：标准部署（PostgreSQL 18 + Redis 7，可选 MinIO），支持按角色拆进程做水平扩展。
- `helm/`：K8s Helm chart（默认 all-in-one Deployment，`replicaCount>1` 水平扩展；标准 HA 需 PG/Redis/S3）。
- `packaging/`：deb/rpm 风格安装包 + systemd 单元（原生直接启动）。

## 快速开始

```bash
# 1) lite：单机 SQLite
cd deploy/dev && docker compose up -d --build

# 2) standard：PG18 + Redis
cd deploy/compose && POSTGRES_PASSWORD=... CC_ADMIN_PASSWORD=... docker compose up -d --build

# 3) 原生二进制（tar 包）
./deploy/packaging/build-release.sh v0.1.0
sudo ./dist/cc-team-v0.1.0-linux-amd64/install.sh --config /path/to/config.yaml
```

## 角色与进程

| 命令 | 职责 | 水平扩展 |
|---|---|---|
| `cc-team` | 全功能单进程（lite / 单机标准） | 否（SQLite 时） |
| `gateway` | 数据面：`/v1/messages`、`/v1/responses`、`/v1/models`、WS | 是，无状态，前面挂 LB |
| `admin` | 控制面 API + SPA 静态资源 | 是，无状态 |
| `worker` | 定时任务：剪枝、自动调额、上游额度、告警、导出 | 单活跃（选主） |
| `review-worker` | 代码评审队列与 OCR 子进程 | 是，带租约的任务级并发 |

多实例部署时：`state.driver=redis`（限流/并发/sticky/熔断共享）、`blob.driver=s3`（共享产物）、LB 不使用 sticky（会话为服务端 Cookie）。

## 配置

- 完整示例：仓库根 `config.example.yaml`；旧版 `config.json` 可直接用 `-config` 指向。
- 端口/密码/数据库等支持 `CC_*` 环境变量覆盖（见 `internal/config/config.go` 的 `applyEnv`）。
- 生产建议：`CC_ADMIN_PASSWORD` 首启动后自动转 scrypt 哈希写入配置；之后可清空该环境变量。

## 健康检查与可观测性

- `GET /health`：存活 + 依赖就绪（DB/Redis 探测），返回 `{status,ready,role,version,uptime_seconds}`。
- `GET /metrics`：Prometheus 文本指标（HTTP/上游/延迟/并发）。
- 日志：JSON（`log.format=json`）到 stdout；请求日志文件仅 lite/单机模组使用。

## 前端

前端源码在独立仓库 `cc-team-vue`，构建产物 `dist/` 由 `admin` 进程托管（`server.webDir`，默认 `../cc-team-vue/dist`；发布镜像中已嵌入）。
