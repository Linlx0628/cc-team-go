# CC Team 重构版功能矩阵（Go + Vue 3）

> 对应旧版 `token-monitor`（Node.js 单进程）。口径：**功能 1:1 复刻旧版行为，UI 用 Vue 3 重写，数据全部走 Go 接口**。
> 状态：✅ 已实现并有测试/验证 ｜ ⚠️ 已实现但有已知边界 ｜ ⛔ 非目标（经确认不做）。
> 最后更新：2026-11-30。证据索引见 `docs/VALIDATION.md`、`docs/PERFORMANCE.md`、`docs/LB-TEST.md`、`docs/golden.md`、`docs/e2e.md`。

## 一、数据面（代理网关）

| 能力 | 状态 | 说明 / 证据 |
| --- | --- | --- |
| Anthropic Messages（`/v1/messages`、`/{suffix}/v1/messages`） | ✅ | SSE 原样透传、64KB prelude、流式失败再 failover；`internal/gateway` 30 用例 |
| OpenAI Responses（`/v1/responses`、`/{suffix}/v1/responses`） | ✅ | 含 `response.failed` 首帧 failover、Codex compact v2 双向翻译 |
| `/v1/models` 本地合成 | ✅ | 方案 allowedModels ∪ 别名；需虚拟 Key |
| Responses WebSocket（`GET /v1/responses` Upgrade） | ✅ | 手写 RFC6455、64MB 帧、SSE→WS 帧；`ws.go` |
| 虚拟 Key（jx-）鉴权 / 成员禁用/过期 | ✅ | `internal/auth` + gateway |
| 方案解析、组调度（override→rules→base）、failover、熔断、粘性 | ✅ | `internal/schedule`、gateway resolve/policy；黄金回放覆盖 429 failover |
| 重试（同上游 maxRetries、429 retry-after）、429 跨候选 | ✅ | `policy.go`/`proxy.go` |
| 三层自愈（tool-pattern→thinking→empty-input） | ✅ | `heal.go`；toolPatternCompat 三态 auto/always/off |
| 图片桥（多模态别名→文字转述） | ✅ | `internal/visionbridge`：辅助模型路由、sha256 全局缓存 5000 行、预算/失败降级 |
| 上游 gzip 请求体 | ✅ | `auto` 探测：2026-11 实测 GLM/DeepSeek/阿里云 Coding Plan 拒绝 gzip（400）→ 自动回退明文；结论按方案缓存 6h，未知方案保持明文；`gzip_probe.go` |
| 客户端响应压缩（JSON/SSE 流式 gzip） | ✅ | 实测 `/api/stats` 208KB→33.7KB（-83.9%）、SSE 69KB→5.1KB（-92.6%）、304=0B；`docs/PERFORMANCE.md` |
| 记账（9 表 + 点数）、异步批量、完成时刻冻结倍率 | ✅ | `internal/store`；积分公式与旧版逐行对齐（policy 测试） |
| 配额/点数预检（池配额、个人配额、方案点数上限） | ✅ | `internal/policy`；429 体、Retry-After、X-CC-Points-Reset 对齐 |
| 并发/限流/登录锁定/IP 限流（多实例走 Redis） | ✅ | `internal/state`；LB 实测 150 请求 → 60×200/90×429（跨实例共享） |
| SSE 流式守护（idle 120s、断连释放上游） | ✅ | gateway proxy |
| 错误记录（errors 7 天、200 条） | ✅ | store + admin |

## 二、控制面（管理后台）

| 能力 | 状态 | 说明 |
| --- | --- | --- |
| 登录/会话/CSRF/退出（scrypt、服务端会话表） | ✅ | 单管理员；Cookie HttpOnly+SameSite |
| 方案 CRUD/默认/切换/克隆/重命名/导出导入分享码 | ✅ | 导出弹窗、分享码不含成员与真实 Key |
| 全局代理（超时/重试/熔断/限流/上传预算）、签到/加量申请/自动调额 | ✅ | `SettingsView` 全局代理页 |
| 额度池（池限额、成员限额、今日临时额度、重置/清空） | ✅ | 引用数（profiles）已对齐 |
| 方案级「允许点数成员直连」（组内方案 /后缀/ 豁免） | ✅ | Profile.AllowDirectConnect + 网关守卫 + 配置脚本推荐；额度池成员不豁免 |
| 成员「请求方案」首选（两协议/默认自动/直连复制） | ✅ | /api/my-usage preferredProfiles + POST /api/my-preferred-profile + PreferredSection.vue |
| 方案中心「限额中」手动设到期 | ✅ | POST /api/rate-limit/override，共享 state + 审计 |
| 点数预算（周期/发放/撤销/批量设置/方案上限/全局系数） | ✅ | 授予列表+撤销 |
| 方案组调度（组、规则、手动覆盖） | ✅ | 规则顺序可上移/下移，即优先级 |
| 用户管理（成员、虚拟 Key、禁用、过期） | ✅ | 掩码展示 |
| 统计看板 15 工作区（旧版六卡、趋势、分布、模型、倍率、错误、产出、会话、并发、上游、评审、成本） | ✅ | 图表口径与旧版一致；秒级并发进程内 6h |
| 数据管理（导入预览/合并/覆盖、导出、清空、统计清理、删用户/模型） | ✅ | 覆盖前备份、指纹幂等 |
| 操作日志（audit_log 3000 条） | ✅ | 配置/申请分类 |
| 预算与异常告警（月度预算/7日P95异常/告警确认） | ✅ | `GET/POST /api/budget-alerts*`；`budget_alerts` 表；leader worker 默认 15 分钟巡检，热路径零开销 |
| 评审质量与合并门禁（P0-4） | ✅ | `GET /api/review/quality`（趋势/Top 类型/未解决）、`GET /api/review/gate?repo=`（Bearer Token，统计全部未解决积压）；热路径零开销 |
| 成本归因（P0-3） | ✅ | 项目/仓库/成员加权 Token 与等值成本、CSV；项目来自 `X-CC-Project`，异步记账顺带聚合，零逐请求写 |
| 缓存洞察（P1-3） | ✅ | 模型/成员/会话命中率、写入成本、ROI 与回本需读、自动诊断；只读聚合 |
| 周报/月报（P1-4） | ✅ | 每周/月定时摘要推送，Leader 触发+共享状态去重，手动发送可验证渠道 |
| 旧版数据迁移（页面内上传 data.db） | ✅ | `GET /api/migrations/legacy`、`POST …/analyze`、`POST …/import`；ETL dry-run 预检、MIGRATE 确认+备份勾选、行数校验、可选导入旧 config.json（保留部署配置并备份）；SQLite 魔数校验、512MB 上限、并发互斥、审计 |
| 一键诊断包（Diagnostics Bundle） | ✅ | `GET /api/diagnostics` + `cc-team -diagnostics`；配置/Key/Webhook 脱敏，含 DB/共享状态检查、迁移、最近错误/审计、进程/数据面快照 |
| 通知（飞书/钉钉/企微/ServerChan/Bark/SMTP、站内信） | ✅ | 6 渠道 + incident 去重 |
| 上游额度（21 平台目录、10 个查询实现 + 2 站点型 Sub2API/NewAPI + 百炼控制台两张卡） | ✅ | 缺 AK/SK 时可控制台令牌；浏览器一键授权（回环） |
| 产出质量（工具事件采集、项目归因、成本、告警、HTML 报告） | ✅ | 网关异步上报 + 60s 扫描 |
| 报表导出（HTML/XLSX/CSV、周期 month/week） | ✅ | 可落 fs 或 S3 对象存储 |
| 代码评审（仓库/运行/详情/取消/重跑/resolve/覆盖率、webhook、worker） | ✅ | 持久队列+租约；OCR 子进程 |
| 成员自助（额度/点数/价目/分析/明细/会话/排行榜/评审/通知/接入） | ✅ | `/usage/<key>` 保 URL，无效 Key 专门页 |
| MCP（9 工具 + wiki 资源） | ✅ | 无状态 POST；权限过滤 |
| 接入脚本（Claude Code / Codex，4 个端点 + setup 页） | ✅ | 逐字节 golden |
| 全局代理直连限制、飞书等通知测试、上游额度告警阈值 | ✅ | |

## 三、工程与部署

| 能力 | 状态 | 说明 |
| --- | --- | --- |
| 多种数据库（PG18 首选 / MySQL8 / SQLite） | ✅ | 三套 DDL、方言层、ETL（幂等/verify）；SQLite e2e 126、PG e2e 133 |
| 对象存储（local fs / S3 / MinIO） | ✅ | S3 live 测试 + 导出 E2E（rclone）；`docs/VALIDATION.md` |
| 负载均衡（无 sticky、多实例） | ✅ | nginx/haproxy 示例；150 请求跨实例限流 60/90 |
| Docker / 原生单二进制 / deb·rpm / Helm | ✅ | Helm lint + template + 本地启动验证；真实集群未演练 |
| Redis 共享状态（限流/并发/领导锁） | ✅ | `internal/state` Redis 实现 |
| 优雅退出、/health、/readyz、/metrics（含字节指标） | ✅ | `docs/PERFORMANCE.md` |
| 访问日志采样（默认 0，`CC_LOG_REQUEST_SAMPLE_RATE`） | ✅ | 可配置，采样命中路径有单测 |
| 测试：单元/集成/黄金回放/多库 e2e | ✅ | `scripts/acceptance.sh` 一键验收；golden 14/14 |
| 压测基线（吞吐/尾延迟/soak） | ✅ | 24,642 rps（300 并发）、12,987 rps SSE；8,000 请求 soak 0 失败 |
| wiki 使用手册（docsify，23 页） | ✅ | 已按 Go 版行为重写（压缩/ETag/秒级/评审/百炼等） |

## 四、已知边界（不影响 1:1 验收的功能现状）

1. **真实公网上游计费联调**：用 mock 上游验证协议/记账/配额；真实 Key 与额度需现场回归。
2. **真实 Kubernetes 集群**：Helm 仅 lint + render + 本地二进制启动；未做集群安装演练。
3. **百炼控制台令牌**：一键授权需通过回环地址（本机或 SSH 隧道）；服务器无 AK 时需定期重取令牌。团队版席位数据未迁移（旧版为 OpenAPI 席位查询）。
4. **上游请求 gzip**：默认 `auto`（探测门控）。探测到拒绝的方案永远走明文；`unknown`（401/403/网络）保持明文并随请求低频复探；可用 `proxy.upstreamRequestGzip`/`profiles.*.requestGzip` 强制 `on/off`。
5. **Codex compact v2**：已迁移 SSE↔WS 与 compaction 条目翻译；旧版私有条目的少量边角字段未逐字对齐。
6. **非目标**（评审确认不做）：多管理员/RBAC/OIDC、按组织计费、审计合规导出。

## 五、验收方式

```bash
./scripts/acceptance.sh                 # go vet/test + 前端 + golden + e2e(SQLite) + e2e(PG) + 带宽
SKIP_PG=1 ./scripts/acceptance.sh       # 无 Docker 时
./scripts/e2e.sh --no-build --postgres  # 单独跑 PG 多库
./scripts/bandwidth-test.sh -s -n 200 -c 20   # SSE 压缩对比
```

结果自动写入 `docs/ACCEPTANCE.md`。

| 智能路由 v2（P1-2） | ✅ | 后台 30s 打分（延迟+错误率），only方案组内重排；off/observe/active，网关只读快照 |
| 界面主题 | ✅ | 5 套配色，管理后台/成员页共用，按浏览器记忆 |