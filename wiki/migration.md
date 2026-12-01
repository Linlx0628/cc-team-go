# 旧版数据迁移

管理后台「设置 → 系统与运维 → 数据迁移」用于把旧版 **Node.js 网关**（token-monitor）的数据导入当前 Go 版本，全程在页面完成，不需要命令行。

> 旧版登录会话不会迁移；虚拟 Key、方案、成员等配置来自旧 `config.json`，需要一并导入或手动补齐。

## 需要准备的文件

| 文件 | 是否必需 | 说明 |
|---|---|---|
| `data.db` | **必需** | 旧版服务器 `token-monitor/data.db`，SQLite 数据库 |
| `config.json` | 可选（推荐） | 旧版 `token-monitor/config.json`，包含方案、成员、虚拟 Key、额度池、通知等 |

⚠️ 不要上传 `data.db-wal` / `data.db-shm`，那是数据库日志文件，单独上传无效。

正式迁移前，建议先停掉旧 Node 进程，对旧库做一次一致快照：

```bash
sqlite3 /path/to/token-monitor/data.db ".backup '/tmp/legacy-$(date +%F).db'"
```

## 操作步骤

1. **确认迁移目标**：页面顶部显示当前数据库（PostgreSQL / MySQL / SQLite）和脱敏连接串。迁移只会写入当前数据库。
2. **上传旧库**：把 `data.db` 拖入上传区，点击「预检文件」。
3. **查看预检结果**：预检是只读的，不写目标库。表格会列出 32 张业务表在旧库中的行数；旧库没有的表自动跳过。
4. **执行迁移**：
   - 勾选「我已备份当前数据库」；
   - 如需沿用旧配置，勾选「同时导入旧 config.json」并选择文件；
   - 输入 `MIGRATE` 确认，点击「开始迁移」。
5. **核对结果**：完成后显示读取/写入/跳过行数、逐表结果；行数少于源表的会列出，便于排查。

## 迁移规则

- **只插入、不覆盖**：目标库已有同主键记录会跳过，所以重复执行不会产生重复数据，也不会改掉新库已有数据。
- 想得到“完全等于旧库”的结果，应在空库上执行一次导入；正式切换时建议重建空库后导入，避免预演数据残留。
- 会自动迁移的表包括：成员、用量日/时/模型、错误、审计、额度池与调整、签到、加量申请、点数、通知、评审、并发分钟表等。
- 旧的 `config.json` 导入时：
  - 会接管：方案、成员与虚拟 Key、额度池、默认方案组、通知、评审、上游额度、点数设置等业务配置；
  - 会**保留当前部署配置**：监听地址、数据库连接、Redis/状态/对象存储、管理员口令、日志、以及预算告警/周月报/智能路由等新功能配置；
  - 覆盖前会自动把当前配置文件备份为 `<config>.pre-migration-<时间>`。

## 常见问题

**预检报“不是 SQLite 数据库”**
上传的不是 `data.db`，或者上传了 `-wal/-shm`。请重新确认文件。

**迁移后成员 Key 不能用**
旧 Key 在旧 `config.json` 的 `users` 里。请同时导入 `config.json`，或在「设置 → 用户管理」补齐。

**迁移后页面数字不对**
先在当前库里确认导入了多少行；如果是重复导入，已有主键会被跳过。需要重来请先恢复备份或清空目标业务表。

**SQLite 作为目标库**
迁移会写入正在使用的数据文件，建议在低峰期执行，期间避免大量请求；PostgreSQL/MySQL 目标没有这个问题。

**迁移会卡住吗**
10 万行级通常数秒完成；百万行级可能数十秒到几分钟，请保持页面打开。上传上限为 512MB。

## 命令行等价方式

CI/脚本场景仍可使用 `cc-etl`：

```bash
./bin/cc-etl -source /tmp/legacy.db \
  -target-driver postgres \
  -target-dsn "postgres://user:pass@127.0.0.1:5432/cc_team" \
  -dry-run
./bin/cc-etl -source /tmp/legacy.db -target-driver postgres -target-dsn "..."
./bin/cc-etl -source /tmp/legacy.db -target-driver postgres -target-dsn "..." -verify
```

页面迁移和 `cc-etl` 调用同一套 `internal/etl` 代码，结果一致。
