# dev environment

P0-02 产出：旧版 Node 栈（只读副本）+ PG18/MySQL8/Redis/MinIO 的 Compose 与数据准备脚本。

约定：
- 旧栈独立端口与数据目录，测试 Key/口令全部替换为假值。
- 只挂载 `config.json`、`data.db`、`wiki`、workspaces；不要把卷挂到整个 `/app`。
