## 一键脚本（compose 目录）

```bash
cd deploy/compose
./deploy.sh            # 首次部署（自动识别 external/standard、同步前端、等待 readyz）
./update.sh            # 一键更新（git pull + 前端 build + 重建）
./status.sh            # 健康与容器状态
./logs.sh --errors     # 错误日志
./backup.sh            # 数据库 + config + .env 备份
```

# deploy

三种交付形态共用同一二进制、同一配置 schema 与同一迁移集：

- `dev/`：本地开发 / 单机 lite（SQLite + 本地 blob），`docker compose up`。
- `compose/`：标准部署（PostgreSQL 18 + Redis 7，可选 MinIO），支持按角色拆进程做水平扩展。
- `helm/`：K8s Helm chart（默认 all-in-one Deployment，`replicaCount>1` 水平扩展；标准 HA 需 PG/Redis/S3）。
- `packaging/`：deb/rpm 风格安装包 + systemd 单元（原生直接启动）。

## 一键脚本（deploy/compose）

服务器上进入 `deploy/compose` 后，常用操作都有脚本，不需要记 compose 参数：

```bash
cd deploy/compose

./deploy.sh                 # 首次部署：校验 .env、同步前端、构建、启动、等 /readyz
./deploy.sh --external      # 使用外部 PostgreSQL/Redis（已在 .env 配 CC_DB_DSN）
./update.sh                 # 一键更新：git pull + 构建前端 + 重建容器 + 健康检查
./update.sh --backup        # 更新前先备份数据库/配置
./status.sh                 # 容器、/health、/readyz、首页、资源、最近错误
./logs.sh                   # 跟踪日志；--errors 只看错误；--no-follow 看最近
./backup.sh                 # 备份 PG + config/ + .env（默认保留 14 份）
```

脚本会自动识别使用 `docker-compose.external.yml` 还是标准 `docker-compose.yml`
（`COMPOSE_FILE` 环境变量或 `--external/--standard` 可强制）。`deploy.sh` 会自动把
前端 `dist` 同步到 `web/` 根目录，避免出现 `web/dist/index.html` 导致 `spa_unavailable`。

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

## 使用已有 PostgreSQL / Redis（不启动本地数据库容器）

如果服务器已有云数据库或自建 PG/Redis，不要用 `docker-compose.yml`（它会额外启动 postgres/redis）。用 external compose：

```bash
cd deploy/compose

# 直接复用现有 .env，在文件末尾追加（不要提交 .env）：
cat >> .env <<'EOF'
CC_DB_DSN=postgres://user:pass@host:5432/db?sslmode=disable
# 单实例不需要 Redis；要多副本/负载均衡再加：
# CC_REDIS_URL=redis://:pass@host:6379/0
# CC_STATE_DRIVER=redis
CC_STATE_DRIVER=memory
EOF
chmod 600 .env

docker compose -f docker-compose.external.yml up -d --build
docker compose -f docker-compose.external.yml ps
```

`docker compose` 会**自动读取同目录下的 `.env`**，所以不需要再准备第二个 env 文件；`.env.external.example` 只是给“想单独放配置”的人用的可选项。

要点：

- 容器里的 `127.0.0.1` 是容器自身，不是宿主机；同机 PG/Redis 请写 `host.docker.internal`（已自动加 host-gateway）；
- 云端数据库直接写内网/公网地址，按需加 `?sslmode=require`；
- Redis 密码写成 `redis://:password@host:6379/0`，TLS 用 `rediss://`；
- DSN 密码有 `@ : / ?` 等字符必须 URL 编码；
- 该文件只启动 `cc-team` 一个容器，不会创建 postgres/redis/minio；
- **单实例默认 `CC_STATE_DRIVER=memory`，不需要 Redis**；只有多副本/负载均衡才填 `CC_REDIS_URL` 并设 `CC_STATE_DRIVER=redis`，否则每个实例各算各的限流。

### 数据库和本系统在同一台服务器、且数据库由 Docker（1Panel 等）管理

不要用公网 IP 或 127.0.0.1 连，容器里 127.0.0.1 是容器自己，公网 IP 还会碰到回环/NAT 超时。让应用加入数据库容器所在的 Docker 网络，用**容器名 + 容器内端口**连接：

```bash
# 1) 查数据库容器名与网络（1Panel 一般是 1panel-network）
docker inspect 1Panel-postgresql-gSpf   -f '{{range $k,$v := .NetworkSettings.Networks}}{{$k}}{{"
"}}{{end}}'

# 2) .env 追加（示例，换成实际容器名/库名）
cat >> .env <<'EOF'
DB_DOCKER_NETWORK=1panel-network
CC_DB_DSN=postgres://pro:密码@1Panel-postgresql-gSpf:5432/cc-team-pro?sslmode=disable
CC_STATE_DRIVER=memory
EOF

# 3) 用 external + same-host-db 两个 compose 叠加
docker compose -f docker-compose.external.yml   -f docker-compose.same-host-db.yml up -d --build
```

要点：DSN 里的主机是**数据库容器名**，端口是容器内 `5432`，不是宿主机映射的 `9234`。

### 外部数据库连不上（timeout / connection refused）

容器日志出现 `dial error: timeout` 时，先区分是 **宿主机** 还是 **容器内部** 连不上：

```bash
# 宿主机测试（把地址/端口换成实际值）
timeout 5 bash -c '</dev/tcp/数据库地址/端口' && echo host-open || echo host-blocked

# 容器内部测试（Alpine 自带 busybox nc）
docker compose -f docker-compose.external.yml run --rm   --entrypoint /bin/busybox cc-team nc -vz -w 5 数据库地址 端口
```

- **宿主机也 timeout**：云数据库白名单/安全组没放行本机出口 IP。把 `curl -s ifconfig.me` 得到的服务器公网 IP 加到 PG 白名单，并确认端口已开放。
- **宿主机通、容器 timeout**：CentOS/RHEL 上常见 firewalld 拦截 Docker 转发。检查并修复：

```bash
sudo sysctl -w net.ipv4.ip_forward=1
sudo firewall-cmd --permanent --zone=trusted --add-interface=docker0
sudo firewall-cmd --permanent --add-masquerade
sudo firewall-cmd --reload
sudo systemctl restart docker
```

- 仍不通可临时验证是否 Docker 网络问题：`docker run --rm --network host alpine:3.22 /bin/busybox nc -vz -w 5 数据库地址 端口`；host 网络能通而 bridge 不通，就是上面的转发/防火墙问题。
- 若云库不允许改白名单，可改用宿主机原生二进制部署（systemd），与宿主机共享网络，或使用 SSH 隧道 / 内网专线。

## 国内网络构建（Go module 拉取失败）

如果 `docker compose up -d --build` 报：

```
go: ... Get "https://proxy.golang.org/...": dial tcp ... i/o timeout
```

说明构建容器访问不了 Go 官方代理。Dockerfile 已支持构建参数，默认走 `goproxy.cn`：

```bash
cd deploy/compose
cp .env.example .env && chmod 600 .env
# 可选：确认 .env 中以下三行存在（默认值即如此）
# GOPROXY=https://goproxy.cn,direct
# GOSUMDB=sum.golang.org
# ALPINE_MIRROR=dl-cdn.alpinelinux.org
docker compose build --no-cache cc-team
docker compose up -d
```

Docker Hub 也拉不动时，在 `.env` 取消注释换镜像代理：

```bash
GOLANG_IMAGE=docker.m.daocloud.io/library/golang:1.27-alpine
ALPINE_IMAGE=docker.m.daocloud.io/library/alpine:3.22
APK_MIRROR=mirrors.aliyun.com
```

完全离线/极为受限的服务器：不要在这些机器上编译，改在一台能联网的机器上生成 Linux 二进制包（`./deploy/packaging/build-release.sh v0.1.0`）后上传，用 `install.sh` + systemd 部署；或本地 `docker build` 后 `docker save` 到服务器 `docker load`。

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

前端源码在独立仓库 `cc-team-vue`。构建产物由 `admin` 进程托管，查找顺序：

1. 显式 `CC_WEB_DIR`
2. `./web`（仓库约定目录）
3. `../cc-team-vue/dist`、`dist`、`../web`
4. `/usr/share/cc-team/web`、`/var/lib/cc-team/web`（容器/发行包安装路径）

**打包前必须先同步 SPA**，否则管理后台只显示「前端未构建」页：

```bash
./scripts/sync-web.sh          # 构建 ../cc-team-vue 并复制到 web/
# 或：./scripts/sync-web.sh /path/to/cc-team-vue/dist
docker build -t cc-team:latest .  
```

- Docker/Compose：镜像会 `COPY web/` 到 `/usr/share/cc-team/web`；compose 同时把 `../../web` 只读挂载进去，方便不重建镜像更新前端。
- **目录结构必须是 `web/index.html` + `web/assets/`，不能是 `web/dist/index.html`**。用 rsync 时注意本地路径结尾加斜杠：`rsync -avz dist/ host:/path/web/`（拷贝内容），不要 `rsync -avz dist host:/path/web/`（会生成 web/dist）。
- Helm：用带 `web/` 的镜像构建（或把 dist 打进自有基础镜像）；`/usr/share/cc-team/web` 在持久卷之外，不会被 PVC 覆盖。
- systemd/发行包：`build-release.sh` 会把 `web/` 打进 tar 包，`install.sh` 安装到 `/usr/share/cc-team/web`。
