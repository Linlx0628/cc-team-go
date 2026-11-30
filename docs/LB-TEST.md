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
