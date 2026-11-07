# 文档索引（cc-team-go）

> 契约类文档已完成，作为后端 / 前端 / 测试的共同基准；与旧版真实行为不一致处一律以旧版为准并标注「待确认」。

## 已完成（v1.0，2026-11-07）

| 文档 | 内容 |
|---|---|
| [`../contracts/openapi/openapi.yaml`](../contracts/openapi/openapi.yaml) | **全量 OpenAPI 3.1 v1**：150 条路径 / 154 个 operation，覆盖管理 API（登录/设置/方案/调度/额度池/点数/用户/上游额度/数据导入导出/统计/生产/代码评审/通知/健康）、成员 API、页面与接入脚本、MCP、两协议代理（含 SSE/WebSocket 说明）、错误体与安全方案。校验方式：`python3 -c "import yaml; yaml.safe_load(...)"` + `openapi_spec_validator.validate()` 均通过。 |
| [`data-dictionary.md`](data-dictionary.md) | 旧版 32 张表全字段 + 新库已落地表（`admin_sessions`/`idempotency_keys`/`export_jobs`/评审租约列）+ 待补 0002 建议表；主键/索引/唯一约束/保留期；枚举值与命名/类型/时区口径；`data-clear` 清空范围、剪枝清单、迁移注意。 |
| [`protocol-contract.md`](protocol-contract.md) | 双协议保真契约：请求头改写、SSE 64KB prelude 与 idle/整体超时、错误体两种形状、429 附加头、重试/熔断/failover、粘性会话、`/v1/models` 合成、自愈链、gzip 降级、图片桥、Codex compact WS、上传预算、记账归一；每条附旧版 `file:line` 证据与测试锚点。 |

## 规划中（P0/P5~P6）

- `engineering.md`：工程规范、配置 schema、日志/错误码约定
- `baseline.md`：旧版压测基线
- `etl-mapping.md`：字段级迁移映射与对账
- `deployment.md` / `operations.md` / `migration.md`：部署、运维、迁移手册
