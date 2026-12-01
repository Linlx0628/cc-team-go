# CC Team 重构版功能验收报告（QA）

> 验收日期：2026-11-30 ｜ 验收人：测试/检验工程角色 ｜ 版本：cc-team-go `main`（提交见文末）
> 对照基线：旧版 `token-monitor`（Node.js，`server.mjs` 9,445 行 / 132 个 API）
> 结论先行：**核心功能已 1:1 迁移并真实可用；发现 4 个功能性缺口（G1–G4）+ 1 个部署缺口（G7，**本轮已修复**）+ 8 个体验/性能待优化项，均不影响数据面转发与记账。建议按文末「上线前回归清单」完成 3 项现场验证后即可切换流量。**

---

## 1. 验收范围与方法

| 维度 | 方法 | 结果 |
| --- | --- | --- |
| 路由级对照 | 旧 `server.mjs` 的 132 个 `/api/*` 与 Go 路由表逐条比对 | 154 个（含新增 25 + 兼容 3），语义缺口 4 个（见 §4） |
| 自动化回归 | `./scripts/acceptance.sh`（gofmt/vet/单测/前端/黄金/e2e/PG/带宽） | **全部 PASS**，详见 `docs/ACCEPTANCE.md` |
| 端到端 | `scripts/e2e.sh`（mock 上游，覆盖数据面/控制面/接入脚本） | SQLite **126 passed / 0 failed / 3 skipped**；PostgreSQL 18 **133 / 0 / 3** |
| 黄金回放 | 旧版录制 fixture（`internal/golden`） | **14/14** |
| 多数据库 | SQLite（lite）、PostgreSQL 18（标准）、MySQL 8（迁移+冒烟，见 `docs/VALIDATION.md`） | 通过 |
| 功能面人手核对 | 15 个看板工作区、13 个设置视图、成员 10 个 tab、接入脚本、wiki、MCP | 页面/接口均在位（细节见 §3） |
| 性能 | 压测 + 多实例 LB + 带宽对比 | 24,642 rps（300 并发）；LB 跨实例限流一致；出网 -99.6%（见 `docs/PERFORMANCE.md`、`docs/LB-TEST.md`） |

环境：macOS arm64（验收机），Go 1.27.3、Node 25.8.2、pnpm 9.12.2、PostgreSQL 18（docker）、Redis 7（docker）。

---

## 2. 与旧版的功能覆盖

### 2.1 结论口径

- **业务功能面：已完成 1:1 迁移**（含旧版隐藏行为：错误体两协议形状、failover 边界、计费冻结时刻、64KB prelude、粘性会话、签到/加量/点数、评审租约与游标）。
- **UI：按新设计系统重写，非像素级复刻**，但信息架构、字段、筛选、操作与旧版对齐（用户已明确的方案）。
- **部署形态：超出旧版**（多实例无状态 + Redis 共享状态 + 对象存储 + Helm/systemd/Compose）。
- **不属于 1:1 范围**：旧版多管理员/RBAC（旧版只有单管理员），旧版已废弃内部接口（`/api/sticky/clear` 等仅保留兼容壳，见 §4）。

### 2.2 数据面（网关）

| 能力 | 状态 | 证据 |
| --- | --- | --- |
| Anthropic Messages（`/v1/messages`、`/{suffix}/v1/messages`） | ✅ | SSE 原样透传、64KB prelude、流内失败 failover；`internal/gateway` 30+ 用例 |
| OpenAI Responses（`/v1/responses` + Codex compact v2） | ✅ | SSE↔WS、compaction 条目翻译、`response.failed` 首帧 failover |
| `/v1/models` 本地合成、后缀旧路径 | ✅ | 方案 allowedModels ∪ 别名 |
| 虚拟 Key 鉴权/禁用/过期、成员/方案解析、组调度 | ✅ | `internal/auth`、`internal/schedule` |
| 重试（同上游 / 429 retry-after / 跨候选）、熔断、粘性会话 | ✅ | `policy.go`、`proxy.go`；golden 覆盖 |
| 三层自愈（tool-pattern→thinking→empty-input）、图片桥 | ✅ | `heal.go`、`internal/visionbridge` |
| 客户端响应 gzip（JSON/SSE/静态）+ ETag/304 | ✅ | 实测 `/api/stats` -83.9%、SSE -92.6%；`docs/PERFORMANCE.md` |
| 上游请求体 gzip（auto 探测） | ✅ | 15 方案探测结论缓存；被拒上游自动明文；`wiki/mechanism-proxy.md` |
| 记账 9 表 + 点数、异步批量写库、并发/限流 | ✅ | `internal/store`、`internal/state`；多实例 Redis 实测 |

### 2.3 控制面（管理后台）

| 模块 | 状态 | 说明 |
| --- | --- | --- |
| 数据总览/并发/上游/用户/点数/客户端/明细/方案中心/倍率×2/错误/产出/会话/成本/评审（15 工作区） | ✅ | `helpers.ts:48-64`；旧版 15 个工作区一一对应 |
| 设置 13 视图（方案/额度池/点数预算/调度/全局代理/评审/用户/通知×2/上游额度/数据/审计/加量） | ✅ | `settings/helpers.ts:41-53` |
| 方案 CRUD/导入导出/共享码/默认组/别名/倍率/点数/成员真实 Key | ✅ | e2e 覆盖 |
| 数据管理：导入预览+映射、统计清理、清空数据（密码+自动备份）、导出 | ✅ | SQLite 自动 `backups/`；PG/MySQL 提示用 pg_dump/mysqldump |
| 加量申请审批、公告/站内信、操作审计、告警记录 | ✅ | e2e |
| 代码评审：仓库 CRUD、手动/推送运行、范围/覆盖率、意见不处理/已解决、HTML 报告 | ✅ | `internal/review` 14 文件 + admin 端点 |
| MCP（成员/管理端） | ✅ | `internal/mcp` |
| wiki 使用手册 23 页（docsify，免登录） | ✅ | `wiki/`，按 Go 版实际行为重写 |

### 2.4 成员端与接入

| 模块 | 状态 |
| --- | --- |
| 概览/点数/价目/用量分析/请求明细/会话/排行榜/评审/通知/接入（10 tab） | ✅ |
| 签到、申请加量、更换 Key、通知铃铛 | ✅ |
| 接入脚本（Claude Code / Codex，macOS/Linux/Windows，含备份与远程压缩配置） | ✅ |
| 成员直接输入 Key 进入（旧版入口习惯） | ⚠️ 需先访问 `/my-usage?key=` 或从后台跳转；无首页直接输入框（体验项，非功能缺失） |

---

## 3. 已确认「未开发 / 不完整」清单

> 判定标准：旧版有且用户可感知、新版无入口或无实际效果。按影响排序。

| ID | 问题 | 严重度 | 影响 | 位置/证据 | 建议 |
| --- | --- | --- | --- | --- | --- |
| G1 | 方案「限额到期时间」不可编辑 | P1（运维） | 上游 429 后无法按真实恢复时间手工覆盖 | 旧 `POST /api/rate-limit/override` | **已修复（2026-12-01）**：新增 `POST /api/rate-limit/override`（北京时间解析/仅限限额中/共享 state + 审计），方案中心「设到期」弹窗接通 |
| G2 | 评审「一键创建专用虚拟 Key」缺失 | P1（评审易用性） | 管理员需手工建成员/Key 再粘贴；旧版可生成 `jx-review-` 超级用户借用方案真实 Key | 旧 `server.mjs:8364`；新 `ReviewView.vue` 仅 `providerKey` 输入 | 复用旧逻辑：生成隐藏成员 + Key，写入评审配置并展示一次 |
| G3 | 评审「清空评审数据」无入口 | P2 | 迁移/重置评审需手工删表；旧版有密码确认 + 工作区清理 + 备份 | 旧 `server.mjs:8428`；新 `internal/review/maintenance.go:317 ClearData()` 已实现但无路由/UI | 暴露 `POST /api/code-review/data-clear`，前端加危险操作卡片 |
| G4 | 「清理会话粘滞/清理限流计数/重置熔断器」按钮空操作 | P1（运维误导） | UI 提示「立即失效」，实际 `cleared:0`；故障切换后无法手工清状态 | `internal/admin/wave4_ops.go` 三个 handler 恒返回 0；`DataView.vue` 按钮 | admin 与 gateway 共享 State/Runtime：清理 `sticky:*`、`rlstate:*`、breaker 冷却；拆进程时经 Redis 键批量删并回显数量 |
| G5 | 上游额度查询部分来源不可用 | 允许暂缓 | 控制台会话令牌类平台需回环地址/手工令牌；团队版席位未迁移 | `wiki/setup-upstream-quota.md`；用户已同意先放着 | 后续按平台补 AK 自动换令牌 / 席位 API |
| G6 | wiki 无 ETag/304 与 `?scope=member` | P2（带宽/体验） | 文档页反复全量拉取 md，成员可看到管理员向文档 | `internal/app/wiki.go:39-41` 仅 Cache-Control；旧版有 ETag+304 + scope | 对 md/静态资源加弱 ETag（已有 httpcache 可复用），按 scope 过滤侧栏/页面 |
| G7 | 容器/Helm/发行包曾未携带前端产物 | P0（部署，已修复） | 镜像启动后 `/` 显示「前端未构建」，管理后台不可用 | 修复前 Dockerfile 无 `COPY dist`、release 不含 `web/` | **本轮已修**：`web/` 约定 + `scripts/sync-web.sh` + Dockerfile/install.sh/build-release.sh + resolveWebDir 探测 `/usr/share/cc-team/web`；部署文档见 `docs/OPERATIONS.md` |

> 说明：旧版 `/api/sticky/clear`、`/api/rate-limit/clear`、`/api/circuit-breaker-reset` 在新架构里属于「进程内状态」，admin 拆进程后天然无法直连，G4 是架构迁移遗留，需按新架构重新实现而非简单搬代码。

---

## 4. 待优化项（非阻塞）

| ID | 优化点 | 价值 | 建议 |
| --- | --- | --- | --- |
| O1 | `/wiki/**.md` 无 ETag/304，docsify 搜索重复拉取 | 出网/首屏 | 复用 `internal/httpcache` 给 wiki 静态加弱 ETag；命中 304 |
| O2 | 前端主包 260KB、Dashboard 208KB、Settings 172KB（dist 1.1MB） | 首屏 | 路由已分包；继续拆 charts/vendor（`manualChunks`），开 Brotli 预压缩静态 |
| O3 | 上游 gzip 探测 unknown 结论（401/403/网络）不重试，只随下一次请求再探 | 长期压缩率 | 增加低频后台复探（如每 6h 一次，失败不告警） |
| O4 | 多实例秒级并发为各实例自观测（内存环） | 可观测性 | Redis 聚合 1s 桶（成本高，可先做分钟级共享） |
| O5 | 管理端运维操作缺少二次确认/批量（清理限流、重置熔断） | 安全 | G4 修复时一并加确认与结果回显 |
| O6 | parity 审计文档（`cc-team-vue/docs/parity/*.md`）停留在修复前 | 维护者误导 | 标注「历史快照」，或按本报告重建 |
| O7 | README/FEATURE-MATRIX 中「上游请求体压缩默认关闭」已过时 | 文档一致性 | 已在本轮同步为 auto 探测 |
| O8 | 成员首次直达页无 Key 输入框（旧版习惯） | 迁移体验 | 可选：无 Key 时在概览展示输入框，提交后跳转 `?key=` |

---

## 5. 上线前必须完成的 3 项现场回归（自动化覆盖不到）

1. **真实上游计费联调**：用真实 Key 跑一轮 Claude Code/Codex（流式 + 大请求），核对上游账单 token 与 `usage_daily`/点数一致；重点验证响应压缩不改变计量（响应 gzip 只影响传输）。
2. **K8s 真实安装**：Helm chart 仅 lint/render；至少在一个测试集群 `helm install` + Ingress TLS + 2 副本滚动升级 + Pod 驱逐，确认无 sticky LB 依赖、Redis 选主唯一。
3. **备份恢复演练**：PostgreSQL `pg_dump/restore` 到空库后启动，核对 35 张表行数与 `cc-etl -verify`；对象存储桶恢复；记录 RPO/RTO。

---

## 6. 验收证据索引

| 证据 | 位置 |
| --- | --- |
| 一键验收结果 | `docs/ACCEPTANCE.md`（2026-11-30T23:56:54+0800，0 失败） |
| 数据库/多实例/对象存储验证 | `docs/VALIDATION.md` |
| 性能与带宽 | `docs/PERFORMANCE.md` |
| LB/多实例 | `docs/LB-TEST.md` |
| 功能矩阵（历史） | `docs/FEATURE-MATRIX.md`（gzip 行已更新） |
| 旧/新 UI 对照审计（历史快照） | `cc-team-vue/docs/parity/` |
| 用户手册 | `wiki/` |

---

## 7. 总体判定

- **数据面：可上线**。转发、failover、自愈、记账、限流、压缩链路完整，回归与压测通过。
- **控制面：可上线**。15+13+10 页面/端点完整；4 个 P1/P2 缺口（G1–G4）属于运维便利性，不阻塞日常使用，建议切换后 2 周内补齐。
- **部署：修复 SPA 打包后可用**；容器/K8s/原生三条路径都有文档与脚本，按 `docs/OPERATIONS.md` 执行。
- **风险提醒**：真实上游计费、K8s、备份恢复三项必须按 §5 现场验证后再全量切流。

---

> 本轮收尾提交：`docs: QA/运维/产品路线图 + SPA 打包修复 + gzip 文档同步`（见 `git log`）。
## 2026-12-01 第二轮补做（用户反馈 m09899）

| 项 | 状态 | 证据 |
| --- | --- | --- |
| 看板筛选条对齐 + 宽屏自适应 | ✅ | `DashboardView.vue` 12 列 grid；1600/1440/1280/1200/900/768 实测无溢出，内容宽随视口拉伸（`/tmp/v-dash-1600.png`） |
| 后台颜色层级（功能区/按钮/菜单/列表） | ✅ | 语义色 token + 区域色（teal/blue/amber/purple/cyan）+ 侧栏图标底/选中左条 + 徽章语义；设置/看板/成员页统一 |
| 设置左栏固定，右栏独立滚动 | ✅ | `.settings-side { position:sticky; top:72px; max-height:calc(100vh-88px); overflow-y:auto }`，280px（<1280 240px） |
| 设置「默认方案组」展开错乱 | ✅ | 折叠卡行改 `grid minmax(0,1fr) auto`，操作按钮 28px×3 横排；协议 tab 两行 2 列网格不被压缩（截图 `/tmp/v-settings-group.png`） |
| 我的用量：点数用户「请求方案」选择 | ✅ | `PreferredSection.vue` 两协议表 + 默认自动 + 选择/已选/不可选 + POST `/api/my-preferred-profile`；仅 `selfSelect !== false` 显示 |
| 我的用量：点数 vs 额度池页面差异 | ✅ | 点数模式显示点数账户、隐藏签到/加量；额度池模式显示额度/签到、隐藏点数卡与请求方案（用配额池 Key 实测 `hasPreferred=false/hasPoints=false/hasCheckin=true`） |
| 点数成员后缀直连（方案级开关） | ✅ | `Profile.AllowDirectConnect` + 方案表单复选框 + preferredPlans `directConnect/inGroup/auto` + 网关守卫豁免（点数成员 200、额度池成员 403 实测）+ 配置脚本直连推荐 |
| 后端负载均衡 | ✅ | 无 sticky：Redis 共享限流/并发/粘性/熔断；nginx `least_conn` 实测 60 成功/90 个 429（两实例 2×60 未放大），见 `docs/LB-TEST.md` |

> 遗留：G2 评审一键创建专用 Key、G3 评审数据清空 UI/路由、G4 admin 进程内清理仍为空壳、G6 wiki 缺 ETag/304、G5 上游额度部分来源（按用户要求暂缓）。

