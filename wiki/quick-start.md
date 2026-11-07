# 快速开始

最快 3 分钟跑起来：编译二进制（或拉镜像）→ 写一份配置 → 启动 → 打开设置页建方案与成员。

## 方式一：Docker Compose（推荐）

```bash
git clone <repo> cc-team-go && cd cc-team-go/deploy/dev
CC_ADMIN_PASSWORD='换成你的口令' docker compose up -d --build
# 浏览器打开 http://localhost:6789/settings
```

lite 形态使用 SQLite + 本地文件存储，数据在容器卷 `appdata` 里。

> `database.autoMigrate` 默认开启，首次启动会自动创建 SQLite 库表；若要关闭自动迁移请显式配置 `autoMigrate: false` 并自行执行 `migrations/` 下的 SQL。
>
> 生产/多实例请用 `deploy/compose/`（PostgreSQL 18 + Redis 7），见[部署与运维](deploy.md)。

## 方式二：原生单二进制

```bash
make build                                  # 产出 bin/cc-team 等二进制
cp config.example.yaml config.yaml          # 按需修改
# 最简：只用环境变量给一个管理员口令
CC_ADMIN_PASSWORD='换成你的口令' ./bin/cc-team -config config.yaml
```

默认端口 **6789**，管理后台 <http://localhost:6789/settings>，wiki 手册 <http://localhost:6789/wiki/>。

首次启动：

- 数据库文件/表：**必须开启 `database.autoMigrate`（代码默认 false）才会自动建表/迁移**——`config.example.yaml` 已设为 `true`，用它复制出来即可；若自己从零写配置，务必显式打开，否则接口会报 `no such table`；
- `CC_ADMIN_PASSWORD`（或配置里的明文 `dashboardPassword`）会在首启自动转成 scrypt 哈希写入 `admin.passwordHash` 并清空明文；
- 若 `admin.passwordHash` 为空，管理 API **免登录**（仅限本机开发）。

## 方式三：systemd 托管

```bash
sudo ./dist/cc-team-v0.1.0-linux-amd64/install.sh --config /path/to/config.yaml
sudo systemctl status cc-team
```

安装包会创建 `cc-team` 用户、`/var/lib/cc-team` 与 `/etc/cc-team`，并注册 unit。详见[部署与运维](deploy.md)。

## 管理员：部署后的第一步

1. **设置访问密码**：用 `CC_ADMIN_PASSWORD` 环境变量（首启自动哈希），或写 `admin.passwordHash`。详见[设置页](settings.md)。
2. **建第一个方案**：打开 `/settings`，选协议（Anthropic 或 OpenAI Responses），「＋ 新建」，填上游地址、模型别名、配额。详见[设置页](settings.md)。
3. **把方案排进方案组**：在侧栏「默认方案组 / OpenAI 方案组」编辑器里把方案按 failover 优先级排序，第一位是组头。
4. **建用户、发 Key**：设置页底部「用户管理」，创建成员的虚拟 Key，并给成员在方案上分配真实 Key 与个人配额。详见[用户与配额管理](users.md)。
5. **把接入方式发给成员**：让成员看[接入配置](setup-guide.md)，或直接把 `/setup/<虚拟Key>` / `/usage/<虚拟Key>` 链接发给对应成员。

可选进阶：

- 配置**高峰时段与峰谷倍率**（[核心概念](concepts.md#配额倍率-峰谷倍率)）
- 配置**方案组调度**，让不同时段自动用不同方案（[方案组调度](schedule.md)）
- 配置**通知渠道**（飞书/钉钉/企微/Server酱/Bark/邮件），接收产出告警（[设置页·通知设置](settings.md)）

## 验证部署

```bash
curl -fsS http://127.0.0.1:6789/health      # 所有角色都有
curl -fsS http://127.0.0.1:6789/readyz      # all-in-one 才有
curl -fsS http://127.0.0.1:6789/metrics | head
```

## 成员：三步接入

1. **拿到虚拟 Key**：管理员发给你，形如 `jx-xxxx`。
2. **配置客户端**：三选一，见[接入配置](setup-guide.md)：
   - 一键脚本（在「我的用量」页复制，或管理员发的 `/setup/<Key>` 页面）
   - 手动改 `settings.json`（Claude Code）或 `config.toml`（Codex）
   - cc-switch 一键导入
3. **开始使用**：正常使用 Claude Code / Codex，用量会自动统计。打开 `/usage/<你的虚拟Key>` 看自己的用量、配额、签到领额度。

> 时间口径：页面、签到、配额重置、报表均按**北京时间（UTC+8）**。

## 遇到 429？

先看 [FAQ：429 的几种含义](faq.md)——可能是你的个人配额用完（次日零点重置）、方案限流，或上游套餐限额（有恢复时刻）。
