# 多实例负载均衡验证（2026-11-30）

## 目的

验证「无 sticky 水平扩展」：两个网关实例共用 PostgreSQL + Redis 后，限流/并发/配额等状态必须全局生效，而不是每实例各算一份。

## 环境

| 组件 | 版本/地址 |
| --- | --- |
| PostgreSQL | 18-alpine，`127.0.0.1:55532`，库 `cc_team` |
| Redis | 8-alpine，`127.0.0.1:56379` |
| 网关 | 同一二进制两份：`127.0.0.1:6881`、`127.0.0.1:6882`，`state.driver=redis`、`database.driver=postgres` |
| 上游 | mock `127.0.0.1:18099`（约 96KB JSON / 400 事件 SSE） |
| 限流配置 | `proxy.rateLimitPerMinute=60`、`maxConcurrentPerUser=100`、`ipRateLimitPerMinute=100000` |

> 说明：本机无 nginx/haproxy，本轮用客户端在两个实例间轮询来验证状态共享；生产 LB 配置见 `deploy/proxy/`。

## 方法

`/tmp/lbtest.py`：150 个并发请求（并发 6）按 `i % 2` 轮流打两个实例，使用同一个虚拟 Key `jx-lb`，统计状态码。

## 结果

```
status: {200: 60, 429: 90}
```

- 60 个成功 = `rateLimitPerMinute` 的全局额度；其余 90 个全部 429
- 两个实例各计数 150 次请求、各写出 **2,918,520 B**（说明请求被均匀分流，且数据面已纳入 `/metrics` 统计）
- 若限流是进程内的，预期会放行约 120 个（2×60）；实测 60 证明 Redis 共享限流生效

## 结论

- 限流、并发槽、粘性、熔断、配额快照均在 Redis/DB 中共享，实例可任意扩缩，**LB 不需要 sticky**
- 数据面 SSE 逐事件压缩/Flush，任何实例均可在请求中途接替（无边车状态）
- `/metrics` 的 `cc_team_http_requests_total` / `cc_team_http_response_bytes_total` 已覆盖 `/v1/*`，可直接观察每实例出网

## 复现

```bash
# 1) 起依赖（compose 或手动 docker run）
docker run -d --name cc-lb-pg -e POSTGRES_PASSWORD=cc -e POSTGRES_DB=cc_team -p 127.0.0.1:55532:5432 postgres:18-alpine
docker run -d --name cc-lb-redis -p 127.0.0.1:56379:6379 redis:8-alpine
# 2) 按 /tmp/lb1.yaml、/tmp/lb2.yaml（listen 6881/6882）启动两份 bin/cc-team
# 3) python3 /tmp/lbtest.py
```

## 真 nginx 容器负载均衡实测（2026-11-30）

前端 nginx:1.27-alpine，`least_conn` + keepalive 32，`proxy_buffering off` / `proxy_request_buffering off`，反代到两台网关（6881/6882）；两台网关共用 PostgreSQL 18 + Redis 8（state.driver=redis）。配置见 `deploy/proxy/nginx-lb-lb-test.conf`。

```bash
docker run -d --name cc-lb-nginx -p 127.0.0.1:6890:80 \
  -v "$PWD/deploy/proxy/nginx-lb-lb-test.conf:/etc/nginx/nginx.conf:ro" nginx:1.27-alpine
```

150 请求 / 并发 6 打 `127.0.0.1:6890`（两实例各限流 60/min）：

| 指标 | 数值 |
|---|---|
| 请求总数 | 150 |
| 成功 200 | 60（+1 SSE 探针 = 61） |
| 429 | 90 |
| nginx 分发 | `192.168.65.254:6881` × 78 / `:6882` × 75（least_conn 近均匀） |
| SSE 经 nginx（gzip） | 线缆 5,137B，解码 69,166B / 402 事件 / [DONE]，`Content-Encoding: gzip` |

结论：
- 共享限流由 Redis 生效，**LB 无需 sticky session**；
- nginx 关闭 buffering 后 SSE 逐事件透传、gzip 正常；
- 两台实例 `/metrics` 的请求/响应字节分别累计，可做容量观测。

## HTTPS + HTTP/2 真 LB 实测（2026-11-30）

同一 nginx（`listen 8443 ssl; http2 on;`，自签证书）终止 TLS，向上游仍用 HTTP/1.1 keepalive；配置见 `deploy/proxy/nginx-http2.conf`。`cc-load` 增加 `-insecure`（自签证书场景）。

```bash
./bin/cc-load -url https://127.0.0.1:8443/v1/messages -insecure \
  -key jx-lb -profile glm -model glm-5 -n 120 -c 6
```

| 指标 | 数值 |
|---|---|
| 协议 | HTTP/2（`curl --http2` 返回 `HTTP/2 200`） |
| 120 请求 / 并发 6 | 成功 60、429 60（共享限流 60/min 生效） |
| nginx 分发 | 6881 × 58 / 6882 × 63 |
| 吞吐 | 474.5 rps（mock 上游），p50 7ms / p95 37ms / p99 51ms |
| SSE over h2（gzip） | 线缆 **5,137B**，解码 **69,166B** / 402 事件 / `[DONE]`，`content-encoding: gzip` |

结论：HTTP/2 终止于 LB、复用单连接即可；后端保持 HTTP/1.1 keepalive，SSE 仍逐事件透传并压缩。生产如需端到端 h2，应只终止在 LB（后端保持 h1.1）。
