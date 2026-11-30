# 负载均衡与 HTTP/2 部署要点

CC Team 数据面/控制面均为无状态进程，水平扩展只需保证 **共享状态** 与 **流式直通**：

1. **共享状态**：`state.driver=redis`、`database.driver=postgres|mysql`、`blob.driver=s3`（或 MinIO）。
   限流、并发槽、粘性会话、熔断、额度快照都在 Redis，任何实例可处理任意请求，**不需要 sticky**。
2. **流式直通**：`/v1/*` 是 SSE/长连接。代理必须关闭响应缓冲（nginx `proxy_buffering off`、HAProxy 不要 `option http-buffer-request`），
   并把读超时调到小时级（示例 3600s）。WebSocket compact 需要透传 `Upgrade`。
3. **压缩归属**：控制面 JSON 由应用做 gzip + ETag/304；代理层请关闭自己的 gzip，避免二次压缩/ETag 失效。
   `/v1/*` 的响应压缩默认开启（`proxy.responseGzip`），SSE 逐事件压缩并 flush。
4. **客户端 HTTP/2**：在 LB 终止 TLS 并启用 h2，可显著减少小请求握手与队头阻塞；后端到网关保持 HTTP/1.1 keep-alive 即可。
5. **健康检查**：`/health` 只反映进程存活；`/readyz` 会 ping 数据库，用作 LB 的健康检查。
6. **真实 IP**：设置 `server.trustProxyHeaders: true` 后才会信任 `X-Forwarded-For` 首段与 `X-Forwarded-Proto`；
   只允许可信代理写入这些头，否则登录限流可被伪造绕过。

压测建议：

```bash
./scripts/bandwidth-test.sh -n 200 -c 32   # 单实例出网压缩收益
# 多实例：先起 Redis+PG+S3（deploy/compose），再用 cc-load 对 LB 地址压测
./bin/cc-load -url http://lb.example.com/v1/messages -key jx-... -profile <suffix> -n 3000 -c 300
```
