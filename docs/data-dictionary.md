# CC Team 数据字典（v1.0）

> **定位**：本文件是新后端 `cc-team-go` 的**数据契约基准**，同时供后端（存储/迁移）、前端（字段映射）、测试（断言口径）共同使用。
> **来源**：旧版 `token-monitor`（只读契约来源）`lib/persistence.mjs:32-258`、`lib/code-review.mjs:304-336`、`lib/notifications.mjs:19-36`、`lib/concurrency.mjs:29-35`、`lib/member-notify.mjs:22-30`、根目录 `production.mjs:43-58`；设计决策见 `refactor-plan/notes/05-storage-runtime-deploy.md`、`notes/02-control-plane.md`、`REFACTOR-PLAN.md` §5/§7。
> **新后端已落地迁移**：`migrations/{postgres,mysql,sqlite}/0001_core.sql`（旧版 32 表同构 + 3 张新表）、`migrations/postgres/0003_review.sql`（评审租约列）。本文标注「已落地」与「待补（0002）」两种状态。
> **修订**：v1.0 / 2026-11-07。所有口径以旧版真实行为为准；与后端实现有出入处标「待确认」并同步 Lead。

---

## 1. 全局约定

### 1.1 命名与语义

| 约定 | 说明 |
|---|---|
| 表名 | 小写 snake_case、复数（`usage_daily`、`code_review_runs`） |
| 列名 | 小写 snake_case；旧版 DB 层即 snake_case，HTTP JSON 层 camelCase（`member_notify` 等表在代码里手写 snake↔camel 映射，不做自动转换） |
| `profile` 列 | **不是方案显示名，而是方案 suffix**（如 `default`、`work`）。所有按方案分区的表都用它；迁移时不得改名。 |
| 外键 | 旧版**无任何 FK**，关联/级联由应用层完成；新库迁移期保持一致（避免迁移顺序耦合），后续可按需补 FK。 |
| 软删除 | 无软删。撤销用 `revoked_at`（点数发放）、`resolved`/`dismissed`（评审）、`status`（站内信草稿/发布）。 |
| 主键 | 旧版：自增 `INTEGER PRIMARY KEY AUTOINCREMENT` 或复合主键。新库：`BIGSERIAL`（PG）/`BIGINT AUTO_INCREMENT`（MySQL）/`INTEGER`（SQLite lite）。业务 ID（`request_id`、`job_id`）为 TEXT。 |
| 布尔 | 旧版 INTEGER 0/1；新库 `BOOLEAN`（PG/MySQL 用 TINYINT(1)）。 |
| JSON | 旧版 TEXT（不依赖 SQLite JSON1）；新库 `JSONB`/`JSON`；读取端仍按字符串解析。 |

### 1.2 类型映射（旧 SQLite → 新库）

| 旧类型 | PostgreSQL | MySQL 8 | SQLite(lite) |
|---|---|---|---|
| `INTEGER PRIMARY KEY AUTOINCREMENT` | `BIGSERIAL PRIMARY KEY` | `BIGINT AUTO_INCREMENT PRIMARY KEY` | `INTEGER PRIMARY KEY AUTOINCREMENT` |
| `INTEGER`（token/计数） | `BIGINT` | `BIGINT` | `INTEGER` |
| `INTEGER`（0/1 布尔） | `BOOLEAN`/`SMALLINT` | `TINYINT(1)` | `INTEGER` |
| `INTEGER`（epoch ms） | `BIGINT` | `BIGINT` | `INTEGER` |
| `REAL` | `DOUBLE PRECISION` | `DOUBLE` | `REAL` |
| `TEXT` | `TEXT` | `TEXT`/`VARCHAR(…)` | `TEXT` |
| `TEXT`（北京日期 `YYYY-MM-DD`） | `CHAR(10)`/`DATE` | `CHAR(10)`/`DATE` | `TEXT` |
| `TEXT`（ISO UTC 时间） | `TIMESTAMPTZ` | `DATETIME(3)` | `TEXT` |
| `TEXT`（JSON 数组/对象） | `JSONB` | `JSON` | `TEXT` |

### 1.3 时间与日期口径（最易踩坑，必须逐条遵守）

| 口径 | 规则 | 例 |
|---|---|---|
| **业务日** | 一律**北京时间 UTC+8** 的 `YYYY-MM-DD` 字符串；所有 `date` / `day` / `period_start` / `bucket_start`（日粒度）字段均为此口径。**绝不存 UTC 日期**。 | `2026-11-07` |
| **周/月周期** | 周起点=周一 00:00，月起点=1 日 00:00（均为北京时区）。周期是**闭区间**：`[start, nextStart-1 天]`，展示层 `end = nextStart - 1 day`。 | 2026-11-07 所在周 = `2026-11-02 ~ 2026-11-08` |
| **15 分钟槽** | `hour` 列存 `HH:00` / `HH:15` / `HH:30` / `HH:45`（24 小时制、2 位补零），例如 `00:15`、`23:45`。用于 `usage_hourly*`、`usage_daily_hourly`。 | `09:00`、`09:15`、`09:30`、`09:45` |
| **事件时间** | 旧版混用两类：① ISO UTC 字符串（`new Date().toISOString()`，如 `time`/`created_at`/`updated_at` TEXT）；② epoch 毫秒整数（`point_usage.updated_at`、`member_profile_preference.updated_at`、`point_requests.created_at`、`point_period_ops.reset_at`）。新库统一为 `*_at TIMESTAMPTZ`（UTC），毫秒语义字段用 `*_ms BIGINT`。迁移时按列逐个映射，**不可统一强转**。 | `2026-11-07T06:39:24.000Z` |
| **峰谷时段** | 用「北京分钟数」判定：`(Date.now() + 8*3600*1000) % 86400000 / 60000`，区间 `[start, end)`；支持跨午夜 `start>end` → `[start,24h) ∪ [0,end)`。 | 22:00–02:00 |
| **每日剪枝** | 旧版懒触发：每天首次记账时 `pruneOldDataIfNewDay()`；新库由 worker 定时任务在**北京时间 00:05** 执行，可重入。 | — |
| **保留期截止日** | 按北京日计算截止字符串（`date < cutoff` 删除），不是按 UTC 时间戳。 | — |

### 1.4 数值与公式口径

| 项 | 规则 |
|---|---|
| `weighted_tokens` | 计权 token（整数）：`round((billableInp + out) × rate)`，**写时冻结**，后续改倍率不回溯。 |
| `billable_inp` | `storeInp + round(cacheInInput × cacheReadQuotaRate)`；`storeInp = inp - cacheInInput`；`cacheInInput = (protocol=="responses" && 0 < cacheR <= inp) ? cacheR : 0`。 |
| `billing_weighted_tokens` | 点数计权（整数，已含点数倍率/用户系数/方案系数）；为 `NULL` 时读取端回退 `weighted_tokens`（`COALESCE`）。 |
| 点数 | `points = billing_weighted_tokens / 10000`（`POINTS_UNIT=10000`）；展示 `round1`，判定用整数。 |
| 倍率 | `quotaRate ∈ [0,10]` 两位小数；点数 `pointRate × userFactor × planFactor`，各 factor ∈ `[0.1,10]`，乘积封顶 `100`。 |
| 缓存系数 | `cacheReadQuotaRate ∈ [0,1]` 默认 `0`；点数 `cacheReadFactor=0.1`、`cacheWriteFactor=0.01` 默认。 |

### 1.5 枚举值总表（DB 存储值 → 语义）

| 枚举 | 存储值 | 说明 |
|---|---|---|
| `protocol` | `anthropic` / `responses` | 上游协议族；方案 `protocol` 字段、代理请求、`usage_*` 的 `profile` 判别均用。 |
| `billing_type` | `coding_plan` / `token_plan` / `on_demand` | 方案计费类型；`on_demand` 走成本估算，不走额度池。 |
| `turn_kind`（`point_requests`） | `user` / `tool` / `""` | `""`=未判定（body 不合法/空）。Responses：末条 `input` 为 `function_call_output`/`custom_tool_call_output`/`local_shell_call_output` → tool，末条 `message`+`role=user` → user；Anthropic：末条 `role=user` 且 `content[]` 含 `tool_result` → tool，字符串 content → user。 |
| `client` | 原文 product token：`claude-cli` / `codex_cli_rs` / `codex_sdk_ts` / `codex-app-server` / `codex_exec` / `unknown` / 其他未识别 token | 不做白名单校验；展示层才映射友好名（如 Claude Code / Codex CLI）。 |
| `notifications.notice_type` | `notice` / `announcement` | 通知（只进铃铛）/ 公告（成员打开页面即弹）。 |
| `notifications.target_type` | `all` / `user` | 全员 / 定向（`target_keys` 为 JSON 数组）。 |
| `notifications.status` | `draft` / `published` | 草稿/已发布。 |
| `quota_requests.status` | `pending` / `handled` / `rejected` | 审批只能 `pending → handled|rejected`，不可逆。 |
| `point_usage.granularity` | `day` / `week` / `month` | 点数用量三层桶。 |
| `point_settings.defaultPeriod` | `month` / `week` | 默认 `month`。 |
| `point_budgets.period` | `day` / `week` / `month` | 预算周期；旧版默认 `month`。 |
| `code_review_runs.status` | 中间态：`queued` / `syncing` / `running` / `parsing`；终态：`success` / `completed_with_warnings` / `completed_with_errors` / `partial` / `failed` / `timeout` / `canceled` / `skipped` | `TERMINAL_OK` = {success, completed_with_warnings, completed_with_errors, partial, skipped}（**推进游标**）；`failed/timeout/canceled` 不推进。`partial` 同时是终态与「游标照常推进」。 |
| `code_review_runs.trigger` | `webhook` / `manual` | 触发来源（webhook 平台推送 / 管理员手动）。 |
| `code_review_runs.range_source` | `manual` / `cursor` / `cold` / `rewritten` / `single` | 本次评审范围如何确定；老记录无此列时按 `range_mode=="single" ? "single" : "cursor"` 兜底。 |
| `code_review_runs.range_mode` | `single` / `range` | 单提交 / 区间。 |
| `audit_log.category` | `auth` / `system` / `admin` / `checkin` / `request` | 由 `deriveAuditCategory(actor, action)` 推导：`auth.*`→auth；actor=system→system；actor=user 且 `checkin.*`→checkin、`request.*`→request；其余 admin。 |
| `tool_events.outcome` | `pending` / `ok` / `error` | 工具调用结果；`pending` 为占位，回填只更新 `outcome='pending'` 的行（幂等）。 |
| `tool_events.error_kind` | `bash_fail` / `not_found` / `ambiguous` / `test_fail` / `tool_error` | `classifyError()` 分类：`Exit code N`→bash_fail；not found/does not exist/String to replace→not_found；matches multiple→ambiguous；AssertionError/tests fail→test_fail；兜底 tool_error。 |
| `tool_events.cmd_class` | `test` / `lint` / `build` / `git` / `other` | `classifyCommand()` 按正则顺序命中：test→lint→build→git，兜底 other。 |
| `production_alerts.kind` | `idle_burn` / `error_loop` / `edit_failure_burst` | 空转烧 token / 同类错误循环 / 编辑失败爆发。 |
| `quota_adjust_history.auto` | 1 / 0 | 自动调额 / 人工调整。 |
| 熔断器状态（内存） | `closed` / `open` / `half_open` | 不落库；重启清零。 |
| 调度 `source` | `override` / `rule` / `base` | 生效组来源（`buildScheduleState().active.source`）。 |
| `/api/stats` section | `overview` / `users` / `clients` / `detail` / `profiles` / `rates` / `errors` | 白名单；带 `section` 时删除白名单外键。 |
| 排行榜 `dimension` | `cache_rate` / `code_quality` / `code_lines` / `tokens` / `efficiency` / `context_health` / `activity` | 7 维；最小样本：cache_rate 50、code_quality 10、efficiency 50、context_health 50。 |
| 排行榜/统计 `window` | `today` / `week` / `month`；并发窗口 `5m` / `30m` / `2h` / `7d` / `30d` / `today` | 并发秒级最多 6h、分钟级最多 30d。 |
| `leaderboard` / `my-usage` 协议 | `anthropic` / `responses` / 空（不限） | 统计过滤。 |
| `point_grants`/`point_requests` | 无状态列；用 `revoked_at` / `expires_at` 表达 | — |
| `member_notify.enabled` | 1 / 0 | 成员通知渠道总开关。 |
| 导出状态（`export_jobs.status`） | `queued` / `running` / `done` / `failed` | 重启后未完成任务标记 `failed`，**不重放**。 |
| `upstream_quota` provider `status` | `ok` / `stale` / `error` | 失败保留旧值标 `stale`；`fromCache=true` 表示命中缓存。 |
| MCP `notice` 方法 | `notifications/initialized` 等 | 一律 HTTP 202 空体。 |

### 1.6 保留期总表（旧版 32 表 + 派生数据）

| 数据 | 保留期 | 实现/说明 |
|---|---|---|
| `users`、`usage_daily`、`usage_model`、`point_usage`、`point_period_ops`、`kv_meta`、`check_ins`、`point_check_ins`、`quota_requests`、`member_profile_preference`、`point_grants`、`notifications`、`notification_reads`、`member_notify`、`code_review_repo_state`、`quota_adjust_history`（行数裁剪） | **永久**（随数据保留策略，不自动删） | 其中 `quota_adjust_history` 保留最近 100 行（插入后裁剪）；`audit_log` 保留最近 3000 行。 |
| `usage_daily_model`、`usage_hourly_model`、`usage_hourly`、`usage_daily_client` | **400 天** | 按 `date < cutoff400`；不能低于 ~380 天（「按年」窗口最早几天依赖它）。 |
| `usage_daily_hourly`、`errors`、`quota_daily_ops` | **7 天** | `usage_daily_hourly` 存当天 96 槽；`errors` 另裁到 200 行。 |
| `usage_session`、`point_requests`、`tool_events`、`production_alerts`、`code_review_runs`（及其 comments） | **90 天** | `usage_session` 与 `tool_events` 必须同期限（项目分布以 session 连接 tool_events，否则出现孤儿会话）；评审另「每仓库保留 50 条」。 |
| `concurrency_minute` | **30 天** | 分钟桶；秒级明细内存 6h。 |
| `image_bridge_cache` | 最近 **5000 条** | 按 `ts` 滚动裁剪。 |
| `code_review_runs` | 90 天 + 每仓 50 条 | 配置 `runRetentionDays`、`keepRunsPerRepo`。 |
| 请求日志 `logs/requests-YYYY-MM-DD.log` | **30 天** | JSONL，非 DB 表；新库建议落 `usage_events`。 |
| 导出文件 / 备份 | 旧版无自动清理；新库建议导出 30 天、备份 90 天（可配） | 待落地（§3.9）。 |
| `kv_meta` 标记键 | 永久，但 data-clear 会整体清空 | 见 §4.2。 |

---

## 2. 旧版 32 张表（全字段，迁移基准）

> 以下「保留期」见 §1.6；「索引/唯一约束」为旧版实际 DDL 与迁移脚本并集（含 ALTER 补列）；字段类型按旧 SQLite 书写，新库映射见 §1.2。

### 2.1 用量统计域（14 张）

#### `users` — 用户累计用量
- 主键：`(profile, user_key)`
- 索引：无额外索引（主键即查询路径；按 `user_key` 跨方案查询走 `usage_daily` 索引）
- 字段：`profile` TEXT NOT NULL；`user_key` TEXT NOT NULL；`name` TEXT NOT NULL；`total_input` INTEGER DEFAULT 0；`total_output` INTEGER DEFAULT 0；`total_requests` INTEGER DEFAULT 0；`cache_creation` INTEGER DEFAULT 0；`cache_read` INTEGER DEFAULT 0；`last_active` TEXT（ISO UTC）
- 口径：全局累计，只增；`user_key` 是虚拟 Key（`jx-*`）**全量明文**（旧版无哈希）。新库建议改为 `key_hash` + `key_enc` 并保留明文迁移映射（§3.10）。

#### `usage_daily` — 方案 × 日 × 用户
- 主键：`(profile, date, user_key)`
- 索引：`idx_usage_daily_user_date(user_key, date)`；`idx_usage_daily_user_profile_date(user_key, profile, date)`
- 字段：`profile` TEXT NOT NULL；`date` TEXT NOT NULL（北京日）；`user_key` TEXT NOT NULL；`input_tokens` INTEGER DEFAULT 0；`output_tokens` INTEGER DEFAULT 0；`requests` INTEGER DEFAULT 0；`cache_creation` INTEGER DEFAULT 0；`cache_read` INTEGER DEFAULT 0；`weighted_tokens` INTEGER DEFAULT 0（ALTER 补列）；`billing_weighted_tokens` INTEGER NULL（ALTER 补列，NULL=旧数据未回填）
- 口径：读侧 `COALESCE(billing_weighted_tokens, weighted_tokens)`；点数预算按「人×周期」聚合本表时走 `(user_key, date)` 索引。

#### `usage_daily_model` — 方案 × 日 × 用户 × 模型
- 主键：`(profile, date, user_key, model)`
- 索引：`idx_usage_daily_model_date(date)`
- 字段：`profile`、`date`、`user_key`、`model` 均 TEXT NOT NULL；`input_tokens`、`output_tokens`、`requests`、`cache_creation`、`cache_read`、`weighted_tokens` 均 INTEGER DEFAULT 0；`billing_weighted_tokens` INTEGER NULL
- 口径：日粒度模型分布图；与 `usage_daily_client` 同期限（400 天）。`cache_creation/cache_read` 由 ALTER 补列，新写入才统计。

#### `usage_daily_hourly` — 方案 × 日 × 用户 × 15 分钟槽
- 主键：`(profile, date, user_key, hour)`
- 索引：无（保留 7 天，量小）
- 字段：`profile`、`date`、`user_key`、`hour`（`HH:00`/`HH:15`/`HH:30`/`HH:45`）TEXT NOT NULL；`requests`、`input_tokens`、`output_tokens`、`cache_creation`、`cache_read`、`weighted_tokens` 均 INTEGER DEFAULT 0
- 口径：当天 96 槽（15 分钟）；保留 7 天。

#### `usage_model` — 方案 × 模型 累计
- 主键：`(profile, model)`
- 字段：`profile` TEXT NOT NULL；`model` TEXT NOT NULL；`tokens` INTEGER DEFAULT 0；`requests` INTEGER DEFAULT 0
- 口径：永久；用于模型总览。

#### `usage_hourly` — 方案 × 日 × 小时（全局）
- 主键：`(profile, date, hour)`
- 索引：无（400 天，按 `date` 前缀查询走主键）
- 字段：`profile`、`date`、`hour` TEXT NOT NULL；`requests`、`input_tokens`、`output_tokens`、`cache_creation`、`cache_read` 均 INTEGER DEFAULT 0（无 `weighted_tokens`）

#### `usage_hourly_model` — 方案 × 日 × 用户 × 槽 × 模型
- 主键：`(profile, date, user_key, hour, model)`
- 索引：`idx_usage_hourly_model_date(date)`
- 字段：`profile`、`date`、`user_key`、`hour`、`model` TEXT NOT NULL；`requests`、`input_tokens`、`output_tokens`、`cache_creation`、`cache_read` 均 INTEGER DEFAULT 0（`cache_creation/cache_read` 由 ALTER 补列）
- 口径：24h 模型趋势；400 天。

#### `usage_session` — 会话 × 方案 × 日
- 主键：`(profile, user_key, session, date)`
- 索引：`idx_usage_session_user_date(user_key, date)`；`idx_usage_session_date(date)`
- 字段：`profile`、`user_key`、`session`、`date` TEXT NOT NULL；`first_seen`、`last_seen` TEXT NOT NULL（ISO UTC）；`input_tokens`、`output_tokens`、`requests`、`cache_creation`、`cache_read` INTEGER DEFAULT 0；`client` TEXT NULL（ALTER 补列，first-wins：冲突时不覆盖）
- 口径：只记有真实会话标识的请求（信号回落 `nosession` 时不落表）；无标识部分由接口 `unattributed` 如实披露。主键带 `date` 以支持跨午夜窗口精确求和。

#### `usage_daily_client` — 方案 × 日 × 用户 × 客户端
- 主键：`(profile, date, user_key, client)`
- 索引：`idx_usage_daily_client_date(date)`
- 字段：`profile`、`date`、`user_key`、`client` TEXT NOT NULL；`input_tokens`、`output_tokens`、`requests`、`weighted_tokens` 均 INTEGER DEFAULT 0
- 口径：`client='unknown'` 是真实一行（未识别本身是答案，表内合计=总量）；不带 cache 列。

#### `errors` — 错误明细
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_errors_profile_time(profile, time)`
- 字段：`id`；`profile` TEXT NOT NULL；`time` TEXT NOT NULL；`user_name` TEXT；`user_key` TEXT；`status_code` INTEGER；`error` TEXT；`path` TEXT；`model` TEXT
- 口径：保留 7 天且最多 200 行。

#### `quota_adjust_history` — 额度调整历史
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：无（保留 100 行）
- 字段：`id`；`user_key` TEXT NOT NULL；`user_name` TEXT；`date` TEXT NOT NULL；`old_quota` INTEGER；`new_quota` INTEGER；`hit_rate` REAL；`avg_daily_usage` INTEGER；`auto` INTEGER DEFAULT 1；`time` TEXT NOT NULL

#### `kv_meta` — 键值元数据
- 主键：`key`
- 字段：`key` TEXT PK；`value` TEXT NOT NULL
- 口径与键见 §4.2；`data-clear` 会整体清空。

#### `image_bridge_cache` — 图片桥转文字缓存
- 主键：`hash`
- 字段：`hash` TEXT PK；`text` TEXT NOT NULL；`ts` INTEGER NOT NULL（epoch ms）
- 口径：300s 内命中；按 `ts` 滚动保留 5000 条。

#### `audit_log` — 管理员/成员审计
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_audit_time(time)`
- 字段：`id`；`time` TEXT NOT NULL（ISO UTC）；`actor` TEXT NOT NULL（`admin`/`system`/`user`）；`action` TEXT NOT NULL（域.动作，如 `auth.login`、`settings.save`、`pointbudget.grant`、`codereview.trigger`）；`target` TEXT；`detail` TEXT；`ip` TEXT；`category` TEXT NOT NULL DEFAULT `'admin'`（ALTER 补列，见 §1.5）
- 口径：保留最近 3000 行（插入后裁剪）；`data-clear` **不删**审计。

### 2.2 并发域（1 张）

#### `concurrency_minute` — 分钟桶并发
- 主键：`minute` INTEGER PK（epoch 分钟起点）
- 字段：`minute` INTEGER PK；`active_ms` INTEGER NOT NULL DEFAULT 0（在途总毫秒）；`peak` INTEGER NOT NULL DEFAULT 0（同时在途峰值）；`requests` INTEGER NOT NULL DEFAULT 0
- 口径：内存 tracker 每 30s flush；保留 30 天。平均并发 = Σactive_ms / 窗口时长；峰值 = max(peak)。

### 2.3 生产产出域（2 张，来自根目录 `production.mjs`）

#### `tool_events` — 工具调用事件
- 主键：`id` INTEGER PK AUTOINCREMENT
- 唯一约束：`UNIQUE(tool_id) ON CONFLICT IGNORE`（**幂等键**：同一工具调用重复上报只落一行）
- 索引：`idx_tool_events_user_time(user_key, time)`；`idx_tool_events_time(time)`
- 字段：`id`；`time` TEXT NOT NULL（ISO UTC）；`user_key` TEXT NOT NULL；`user_name` TEXT；`profile` TEXT；`session` TEXT；`tool_id` TEXT NOT NULL；`tool` TEXT NOT NULL；`file_path` TEXT；`ext` TEXT；`lines_add` INTEGER DEFAULT 0；`lines_del` INTEGER DEFAULT 0；`outcome` TEXT DEFAULT `'pending'`；`error_kind` TEXT；`cmd_class` TEXT；`model` TEXT
- 口径：90 天；产出指标 `net_lines=Σadd-Σdel`、`fail_rate=edit_errors/edit_count`、`rewrite_rate=Σdel/Σadd`、`verify_density=(test+lint cmd)/edit_count`。

#### `production_alerts` — 产出告警
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_prod_alerts_time(time)`
- 字段：`id`；`time` TEXT NOT NULL；`user_key` TEXT NOT NULL；`user_name` TEXT；`kind` TEXT NOT NULL（§1.5）；`detail` TEXT；`seen` INTEGER DEFAULT 0
- 口径：90 天；通知生命周期 `incident`，全局推送 300s 节流。

### 2.4 配额 / 点数 / 签到 / 申请 / 偏好域（9 张）

#### `quota_daily_ops` — 每日临时额度
- 主键：`(pool, user_key, date)`（旧版迁移时由 `(profile,...)` 重建）
- 字段：`pool` TEXT NOT NULL；`user_key` TEXT NOT NULL；`date` TEXT NOT NULL（北京日）；`bonus` INTEGER NOT NULL DEFAULT 0（当日加量）；`reset_baseline` INTEGER NOT NULL DEFAULT 0（重置基线）；`reset_time` TEXT；`updated_at` TEXT
- 口径：7 天；按「池+北京日」upsert；签到加量累加 `bonus`，重置写 `reset_baseline`；次日自然失效（无清零动作，查询新日期即空）。

#### `check_ins` — 额度池签到
- 主键：`(user_key, date)`
- 字段：`user_key` TEXT NOT NULL；`date` TEXT NOT NULL；`amount` INTEGER NOT NULL；`pools` TEXT NOT NULL DEFAULT `'[]'`（JSON：`[{pool, amount}]`）；`created_at` TEXT
- 口径：永久；按北京日唯一；`amount = min + floor(random × (max-min+1))`（默认 `10000~100000`）。

#### `point_check_ins` — 点数签到
- 主键：`(user_key, date)`
- 字段：`user_key` TEXT NOT NULL；`date` TEXT NOT NULL；`points` INTEGER NOT NULL；`billing_weighted_tokens` INTEGER NOT NULL；`created_at` TEXT
- 口径：永久；默认 `10~50` 点；与额度池签到互斥（点数方案成员走此表）。

#### `quota_requests` — 成员加量申请
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_quota_requests_user(user_key, id)`；`idx_quota_requests_status(status, id)`
- 字段：`id`；`user_key` TEXT NOT NULL；`username` TEXT；`reason` TEXT（≤200 字）；`amount` INTEGER；`status` TEXT NOT NULL DEFAULT `'pending'`；`admin_note` TEXT；`created_at` TEXT NOT NULL；`handled_at` TEXT；`pool` TEXT（ALTER 补列，申请的目标池名）
- 口径：每日最多 1 次提交；每周已处理 <3 次；状态只能 `pending → handled/rejected`。

#### `point_grants` — 点数发放
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_point_grants_user(user_key, expires_at)`
- 字段：`id`；`user_key` TEXT NOT NULL；`points` INTEGER NOT NULL；`starts_at` TEXT NOT NULL；`expires_at` TEXT NOT NULL；`note` TEXT；`created_at` TEXT NOT NULL；`created_by` TEXT；`revoked_at` TEXT
- 口径：有效期按北京日闭区间；`revoked_at` 非空即撤销；临时点数只在该日（含）前计入本期预算。

#### `point_period_ops` — 点数重置基线
- 主键：`(user_key, period_start)`
- 字段：`user_key` TEXT NOT NULL；`period_start` TEXT NOT NULL（周期起点北京日）；`reset_baseline_weighted` INTEGER NOT NULL DEFAULT 0；`reset_at` INTEGER NOT NULL（epoch ms）；`updated_at` INTEGER NOT NULL（epoch ms）
- 口径：判定用 `point_usage` 总量减基线；历史行不删（成员仍可见重置前明细）。

#### `point_usage` — 点数用量三层桶
- 主键：`(user_key, granularity, bucket_start)`
- 索引：`idx_point_usage_bucket(granularity, bucket_start, user_key)`
- 字段：`user_key` TEXT NOT NULL；`granularity` TEXT NOT NULL；`bucket_start` TEXT NOT NULL（日/周/月起点）；`billing_weighted_tokens` INTEGER NOT NULL DEFAULT 0；`requests` INTEGER NOT NULL DEFAULT 0；`updated_at` INTEGER NOT NULL（epoch ms）
- 口径：永久；点数 = `billing_weighted_tokens / 10000`（读取端除，避免逐行舍入误差）。

#### `point_requests` — 点数请求凭证
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_point_requests_user_id(user_key, id DESC)`；`idx_point_requests_day(day)`；`idx_point_requests_user_day(user_key, day, id DESC)`
- 字段：`id`；`user_key` TEXT NOT NULL；`day` TEXT NOT NULL（北京日）；`created_at` INTEGER NOT NULL（epoch ms）；`profile` TEXT NOT NULL；`model` TEXT；`protocol` TEXT；`client` TEXT；`input_tokens`、`output_tokens`、`cache_read_tokens`、`cache_creation_tokens`、`weighted_tokens`、`billing_weighted_tokens` 均 INTEGER NOT NULL DEFAULT 0；`point_rate` REAL NOT NULL DEFAULT 1；`turn_kind` TEXT NOT NULL DEFAULT `''`（ALTER 补列）
- 口径：只存计费元数据，不存 prompt/响应正文；只点数用户写；90 天；`id` 自增供游标分页（`beforeId`）。

#### `member_profile_preference` — 成员自选方案偏好
- 主键：`user_key`
- 字段：`user_key` TEXT PK；`preferred_anthropic` TEXT；`preferred_responses` TEXT；`updated_at` INTEGER NOT NULL（epoch ms）
- 口径：按协议分列，同一成员两入口互不覆盖；永久。

### 2.5 通知域（3 张）

#### `notifications` — 站内信/公告
- 主键：`id` INTEGER PK AUTOINCREMENT
- 字段：`id`；`title` TEXT NOT NULL；`content` TEXT NOT NULL；`notice_type` TEXT NOT NULL DEFAULT `'notice'`（ALTER 补列：`notice`/`announcement`）；`target_type` TEXT NOT NULL DEFAULT `'all'`（`all`/`user`）；`target_keys` TEXT NOT NULL DEFAULT `'[]'`（JSON 数组）；`status` TEXT NOT NULL DEFAULT `'draft'`；`created_at` TEXT NOT NULL；`published_at` TEXT；`created_by` TEXT
- 口径：永久；`publish/unpublish/delete` 改状态/删除；定向用户 = `targetKeys.includes(userKey)`。

#### `notification_reads` — 已读回执
- 主键：`(notification_id, user_key)`
- 字段：`notification_id` INTEGER NOT NULL；`user_key` TEXT NOT NULL；`read_at` TEXT NOT NULL
- 口径：永久；`/api/my-notifications/read {ids|all}` 写入。

#### `member_notify` — 成员通知渠道偏好
- 主键：`user_key`
- 字段：`user_key` TEXT PK；`enabled` INTEGER DEFAULT 1；`feishu_webhook` TEXT(≤500)；`dingtalk_webhook` TEXT(≤500)；`wecom_webhook` TEXT(≤500)；`serverchan_send_key` TEXT(≤200)；`bark_device_key` TEXT(≤200)；`bark_server` TEXT(≤300)；`email` TEXT(≤200)；`last_seen_review_at` TEXT；`updated_at` TEXT
- 口径：永久；更新约定：空串=保留原值、`null`=清除、非空=覆盖；字段长度上限见 `FIELD_MAX`。

### 2.6 代码评审域（3 张）

#### `code_review_runs` — 评审运行
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_cr_runs_repo(repo_id, id DESC)`；`idx_cr_runs_created(created_at)`；**新库追加**（`0003_review.sql`）：`idx_cr_runs_queue(status, id)`、`idx_cr_runs_lease(status, lease_until_ms)`、唯一索引 `uq_cr_runs_delivery(delivery_id)`、`idx_cr_runs_repo_status(repo_id, status)`
- 字段（旧版 CREATE TABLE + ALTER 并集）：`id`；`repo_id` TEXT NOT NULL；`repo_name` TEXT NOT NULL；`trigger` TEXT NOT NULL；`actor` TEXT；`branch` TEXT；`from_commit` TEXT；`to_commit` TEXT；`range_mode` TEXT；`status` TEXT NOT NULL；`exit_code` INTEGER；`error` TEXT；`note` TEXT；`files_reviewed` INTEGER DEFAULT 0；`comments_count` INTEGER DEFAULT 0；`dropped_comments` INTEGER DEFAULT 0；`input_tokens`/`output_tokens`/`cache_read_tokens`/`cache_write_tokens` INTEGER DEFAULT 0；`elapsed_ms` INTEGER；`attributed_requests`/`attributed_input`/`attributed_output` INTEGER DEFAULT 0；`ocr_model` TEXT；`ocr_provider` TEXT；`session_id` TEXT；`standard_version` TEXT；`warnings_json` TEXT；`auto_resume_json` TEXT；`raw_path` TEXT；`cursor_advanced` INTEGER DEFAULT 0；`notified` INTEGER DEFAULT 0；`created_at` TEXT NOT NULL；`started_at` TEXT；`finished_at` TEXT；`files_json` TEXT；`tool_calls_json` TEXT；`author_name` TEXT；`author_email` TEXT；`pusher_email` TEXT；`resolved` INTEGER DEFAULT 0；`resolved_at` TEXT；`resolved_by` TEXT；`commits_json` TEXT；`range_source` TEXT；`range_note` TEXT；`commits_count` INTEGER DEFAULT 0；`unreviewed_count` INTEGER DEFAULT 0；`coverage_json` TEXT
- 新库追加（`0003_review.sql`，**持久队列租约**）：`lease_owner` TEXT；`lease_until_ms` BIGINT；`heartbeat_at_ms` BIGINT；`attempt` BIGINT NOT NULL DEFAULT 0；`cancel_requested` BIGINT NOT NULL DEFAULT 0；`delivery_id` TEXT；`error_class` TEXT
- 口径：`TERMINAL` / `TERMINAL_OK` 见 §1.5；只有 `TERMINAL_OK` 且有 `to_commit` 时推进游标；manual 不推进；失败计数 `consecutive_failures+1`；`resolved` 只允许终态标记；隐藏 `failed/timeout/canceled`（列表/详情/MCP/我的用量四处一致）；90 天 + 每仓 50 条。

#### `code_review_comments` — 评审意见
- 主键：`id` INTEGER PK AUTOINCREMENT
- 索引：`idx_cr_comments_run(run_id, idx)`；`idx_cr_comments_path(repo_id, path, id DESC)`
- 字段：`id`；`run_id` INTEGER NOT NULL；`repo_id` TEXT NOT NULL；`idx` INTEGER NOT NULL（运行内序号，从 0）；`path` TEXT NOT NULL；`start_line` INTEGER；`end_line` INTEGER；`content` TEXT；`existing_code` TEXT；`suggestion_code` TEXT；`thinking` TEXT；`truncated` INTEGER DEFAULT 0；`dismissed` INTEGER DEFAULT 0（ALTER）；`dismissed_at` TEXT；`dismissed_by` TEXT；`dismiss_reason` TEXT
- 口径：随 run 保留；`dismiss_reason` 必填（≤500）；`content` 空或 `thinking<80` 的意见入库前丢弃。

#### `code_review_repo_state` — 仓库游标
- 主键：`(repo_id, branch)`（旧版迁移：由 `repo_id` 重建；`branch` 默认 `''`）
- 字段：`repo_id` TEXT NOT NULL；`branch` TEXT NOT NULL DEFAULT `''`；`last_commit` TEXT；`last_run_id` INTEGER；`last_run_at` TEXT；`last_status` TEXT；`consecutive_failures` INTEGER DEFAULT 0；`queued_at` TEXT；`updated_at` TEXT
- 口径：永久；游标推进 CAS（`last_commit` 比对）；并发启动按 `(repo_id,branch)` 唯一租约互斥。

---

## 3. 新后端表（已落地 + 待补建议）

### 3.1 已落地（`0001_core.sql` 三方言各一份）

| 表 | 用途 | 主键/索引 |
|---|---|---|
| `admin_sessions` | 管理员服务端会话（替代旧版纯 cookie 派生 token） | `token` TEXT PK；`username` NOT NULL；`csrf_secret` NOT NULL；`ip`、`user_agent`；`created_at`、`last_seen_at`、`expires_at` NOT NULL；`revoked_at`；索引 `idx_admin_sessions_expires(expires_at)` |
| `idempotency_keys` | 写接口幂等键 | `idem_key` TEXT PK；`scope` NOT NULL；`created_at`、`expires_at` NOT NULL；索引 `idx_idempotency_expires(expires_at)` |
| `export_jobs` | 报表导出任务（HTML/XLSX） | `id` TEXT PK；`kind` NOT NULL；`status` NOT NULL；`params_json` TEXT NOT NULL DEFAULT `'{}'`；`file_path`、`file_name`；`size` BIGINT DEFAULT 0；`error`；`created_by`；`created_at` NOT NULL；`started_at`、`finished_at`；索引 `idx_export_jobs_created(created_at)`、`idx_export_jobs_status(status, created_at)` |

### 3.2 评审租约列（`0003_review.sql`，已落地）

见 §2.6 `code_review_runs` 的「新库追加」。**决策**：不新建 `review_jobs` 表，直接用 `code_review_runs` 当持久队列：`status` 前导索引 + `lease_owner/lease_until_ms` 租约 + `heartbeat_at_ms` 心跳 + `(repo_id,branch)` 唯一互斥 + `delivery_id` 唯一幂等（webhook 投递去重）。worker 用 `FOR UPDATE SKIP LOCKED`（PG/MySQL）或 `BEGIN IMMEDIATE`（SQLite lite）取任务；只回收**过期租约**，禁止全表 `reapStale`。

### 3.3 待补 `0002`（REFACTOR-PLAN §7 目标，建议字段）

> 状态：**未落地**（当前 `migrations/` 只有 0001/0003）。以下为契约建议，落地前以本文为准；与 Lead 实现有出入处标「待确认」。

#### `usage_events` — 请求级事件（审计/对账/明细）
- 主键：`request_id` TEXT PK（UUIDv7，**ingress 生成**）
- 核心字段：`ts_ms` BIGINT NOT NULL（UTC ms）；`business_date` CHAR(10) NOT NULL（北京日）；`protocol` TEXT NOT NULL；`user_key_hash` TEXT NOT NULL；`user_key_mask` TEXT；`user_name` TEXT；`profile` TEXT NOT NULL；`group_name` TEXT；`group_source` TEXT；`model` TEXT；`served_model` TEXT；`client` TEXT；`session_id` TEXT；`turn_kind` TEXT；`input_tokens`/`output_tokens`/`cache_creation`/`cache_read` BIGINT；`weighted_tokens`/`billing_weighted_tokens` BIGINT；`quota_rate` DOUBLE PRECISION；`point_rate` DOUBLE PRECISION；`point_factor` DOUBLE PRECISION；`status_code` INT；`error_kind` TEXT；`duration_ms` INT；`aborted` BOOLEAN；`upstream_bytes`/`down_bytes` BIGINT；`attempt` INT；`budget_flags` TEXT；`applied` SMALLINT DEFAULT 0（rollup 已应用标记，**幂等**）
- 索引建议：`(business_date)`、`(profile, business_date)`、`(user_key_hash, business_date)`、`(session_id, ts_ms)`；按 `ts_ms`/`business_date` 月分区（PG 声明式分区，MySQL RANGE，SQLite 不分）。
- 保留：90 天；worker 事务内「先插事件 → 再改 rollup → 置 `applied=1`」，重复投递不重复计数；每日对账（差异写审计告警）。

#### `config_documents` / `config_versions` — 配置中心
- `config_documents`：`domain` TEXT PK（`proxy`/`profiles`/`users`/`quotaPools`/…）；`doc` JSONB NOT NULL；`version` BIGINT NOT NULL；`checksum` TEXT；`updated_at` TIMESTAMPTZ；`updated_by` TEXT。写接口 `If-Match` 乐观锁，冲突 409。
- `config_versions`：`(domain, version)` 复合 PK；`doc` JSONB；`reason` TEXT；`created_at`；`created_by`。保留建议 100 版本/域。
- 密钥字段（provider key、webhook secret）加密存储（AES-256-GCM），DB 只存密文；旧版 `config.json` 明文迁移一次。

#### `notification_outbox` — 通知投递 outbox
- 字段：`id` BIGSERIAL PK；`notification_id` BIGINT；`user_key` TEXT；`channel` TEXT（feishu/dingtalk/wecom/serverchan/bark/email）；`payload` JSONB；`status` TEXT（`pending`/`sending`/`sent`/`failed`）；`attempts` INT DEFAULT 0；`next_attempt_at` TIMESTAMPTZ；`last_error` TEXT；`created_at`、`sent_at`
- 索引：`(status, next_attempt_at)`；保留 30 天。

#### `concurrency_second` — 秒级并发快照
- 字段：`second` BIGINT PK（epoch 秒）；`active_ms` BIGINT；`peak` INT；`requests` INT。保留 6h（旧版秒级内存 6h、分钟桶 30 天）。

#### `backup_manifest` — 备份清单
- 字段：`id` BIGSERIAL PK；`kind` TEXT（config/db/full）；`path` TEXT；`size` BIGINT；`checksum` TEXT；`reason` TEXT；`created_at`；`expires_at`。`data-clear` 前必须写一条。

#### `schema_migrations`
- 字段：`version` TEXT PK（`0001_core`/`0002_...`）；`name` TEXT；`checksum` TEXT；`applied_at`；`execution_ms`。替代旧版「PRAGMA table_info 幂等 ADD COLUMN」隐式迁移。

#### `admin_credentials`（可选，若不做单口令明文配置）
- 字段：`username` TEXT PK；`password_hash` TEXT（Argon2id）；`algo` TEXT；`updated_at`；`updated_by`。旧版 `dashboardPassword` 迁移后保留一个字段兼容。

### 3.4 不建议新增的表
- `review_jobs`：`0003` 已用 `code_review_runs` 租约列替代（理由：保留 run 的查询/索引/隐藏口径，避免双写与幂等难题）。
- `sticky_bindings`：默认进程内（memory Redis 可选），TTL 300s、上限 1000 条，落库收益低。

---

## 4. 读写口径、迁移与兼容

### 4.1 记账写入顺序（单事务，必须按序）

1. `users`（upsert 累计）；
2. `usage_daily`（profile × 北京日 × 用户）；
3. `usage_model`；
4. `usage_hourly`；
5. `usage_daily_model`；
6. `usage_daily_client`；
7. `usage_daily_hourly`（96 槽，按 15 分钟取整）；
8. `usage_hourly_model`；
9. `usage_session`（`session!=="nosession"` 才写）；
10. 点数模式追加：`point_usage`（day/week/month 三桶 upsert）+ `point_requests`（一条凭证）；
11. 若跨日：先 `pruneOldDataIfNewDay()`，再写。

要求：**同一事务**；重复记账不重复累加（旧版靠请求只在成功路径记一次；新库用 `usage_events.applied` + `request_id` 幂等）。

### 4.2 `kv_meta` 已知键（不可改名）

| key | 值 | 说明 |
|---|---|---|
| `lastQuotaEval` | 北京日 | 自动调额每日评估去重标记 |
| `rateLimitState` | JSON | 方案限流窗口持久化（跨重启） |
| `upstreamQuotaCache` | JSON | 上游额度快照缓存（TTL=`cacheSeconds`） |
| `migrate:usage-input-align` | `"1"` | 旧版缓存折算对齐迁移完成标记 |
| `dataImport:<sha256>` | ISO 时间 | 导入幂等标记；二次 apply 返回 409 |

### 4.3 `data-clear` 清空范围（旧版 `clearRequestData`）

清空：`users, usage_daily, usage_daily_model, usage_daily_client, usage_daily_hourly, usage_model, usage_hourly, usage_session, errors, quota_adjust_history, quota_daily_ops`（11 张）+ `kv_meta` 全表。
**保留**：`audit_log`（审计不删）；`check_ins`/点数/通知/评审/生产/并发 表（旧版实现未清，新库建议与旧版一致，如需扩展需另立接口）。
前置：二次 `password` 校验（失败 401 `{error:"密码错误"}`）→ 先备份 config+db（`backups/<ISO时间>-<reason>-<config.json|data.db>`）→ 事务清空 → 重置 `config.json` 为未配置状态。响应 `{ok:true}`。

### 4.4 每日剪枝清单（北京日 00:05 或首次记账懒触发）

| 表 | 条件 | 截止 |
|---|---|---|
| `usage_daily_model`、`usage_daily_client`、`usage_hourly_model`、`usage_hourly` | `date < cutoff400` | 400 天前 |
| `usage_daily_hourly` | `date < cutoff7` | 7 天前 |
| `errors` | `time < now-7d` | 7 天；另裁 200 行 |
| `quota_daily_ops` | `date < cutoff7` | 7 天前 |
| `usage_session`、`point_requests` | `date/day < cutoff90` | 90 天前 |
| `audit_log` | 行数 >3000 | 保留最新 3000 |
| `quota_adjust_history` | 行数 >100 | 保留最新 100 |
| `image_bridge_cache` | 行数 >5000 | 按 `ts` 保留最新 |
| `code_review_runs` | 90 天 / 每仓 50 条 | 级联删 comments |
| `concurrency_minute` | `minute < now-30d` | 30 天 |

注：旧版 `tool_events`/`production_alerts`/`code_review_*` 由各自模块按查询窗口懒清理（90 天）；新库统一进 worker 定时任务，顺序建议先明细后汇总。

### 4.5 旧库迁移顺序（一次性，幂等）

1. `initDb`：建表 → 幂等补列（`PRAGMA table_info`，旧版 14 处 ALTER）→ 表重建迁移（`quota_daily_ops` 主键 profile→pool；`code_review_repo_state` 主键 repo_id→(repo_id,branch)）→ 数据回填（`weighted_tokens`、`billing_weighted_tokens`、`usage_daily_model.cache_*`）。
2. `migrateFromJsonIfNeeded`：`users` 为空且 `data.json` 存在时导入（用户/日/模型/小时/错误；旧顶层数据归属默认方案 suffix），导入后改名 `data.json.migrated`。
3. `migrateAlignUsageInput`：旧 R 协议缓存折算对齐（`kv_meta.migrate:usage-input-align` 标记）。
4. 全部迁移前备份 `data.db`；`code_review_repo_state` 重建前备份。

### 4.6 SQLite 方言依赖（迁移到 PG/MySQL 时必须替换）

| 依赖 | 旧版出现 | 新库替代 |
|---|---|---|
| `ON CONFLICT ... DO UPDATE SET col=excluded.col` | 36 处 | PG `ON CONFLICT`（相同语法）/ MySQL `ON DUPLICATE KEY UPDATE col=VALUES(col)` |
| `AUTOINCREMENT` | 11 处 | `BIGSERIAL` / `AUTO_INCREMENT` |
| `strftime` / `date(x,'+8 hours')` | 39 处 | 应用层按 `Asia/Shanghai` 计算；SQL 只做范围比较 |
| `last_insert_rowid()` | 多处 | `RETURNING id`（PG）/ `LAST_INSERT_ID()`（MySQL） |
| `LIMIT -1 OFFSET n` | 分页 | 分页/keyset 改写 |
| 二参 `MAX()/MIN()` | 多处 | `GREATEST/LEAST`（PG）/ `GREATEST/LEAST`（MySQL） |
| `@named` 参数 | 全量 | `$1…` / `?` |
| `PRAGMA table_info` | 迁移 | `information_schema.columns` |

---

## 5. 待确认项（与 Lead / 后端实现对齐）

1. **`usage_events` / `config_documents` / `notification_outbox` 等 0002 表**是否按本文字段落地；若表名/列名调整，需同步 `contracts/openapi/openapi.yaml` 与前端类型。
2. **`users.user_key` 明文 → 哈希**：迁移后旧接口 `/usage/:key`、`/setup/:key` 是否仍暴露明文 Key；建议保留 `key_enc` 可逆加密 + `key_hash` 查询。
3. **`audit_log.category`** 新库是否继续由应用层推导；`codereview.*` 等新域动作名是否沿用旧命名（待确认）。
4. **`data-clear` 清空表清单**是否扩展到点数/通知/评审表（旧版只清 11 张 + kv_meta）。
5. **`concurrency_minute` 是否另建秒表**（旧版秒级仅内存 6h）；若建 `concurrency_second`，保留期 6h 需确认。
6. **`member_notify` 长度上限**是否在 DB 层加 CHECK（旧版仅应用层 `FIELD_MAX`）。
7. **评价口径时区**：新库统一业务日北京日、事件 UTC；旧版混用 ISO 字符串与 epoch ms，迁移时需按列逐一映射（见 §1.3）。
