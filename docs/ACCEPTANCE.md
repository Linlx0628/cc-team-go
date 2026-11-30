# 最终验收记录

> 生成时间：2026-11-30T23:56:54+0800 ｜ 主机：Darwin 25.6.0 arm64 ｜ 失败步骤数：**0**
>
> 由 `scripts/acceptance.sh` 自动生成；修改代码后重跑即可刷新区间。

| 检查项 | 状态 | 说明 |
| --- | --- | --- |
| gofmt | PASS | 所有 Go 文件已格式化 |
| go vet | PASS | ok |
| go test ./... | PASS | ?   	cc-team-go/migrations	[no test files] |
| 前端 typecheck | PASS | ok |
| 前端单元测试 | PASS | ok |
| 前端构建 | PASS | ✓ built in 1.33s |
| golden 回放 | PASS | ok  	cc-team-go/internal/golden	0.461s |
| e2e（SQLite） | PASS | ok |
| e2e（PostgreSQL 18） | PASS | ok |
| 出网带宽对比（JSON+SSE） | PASS | gzip=true decode_bytes=12970380 wire_bytes=53160 rps=2272.1 failures=0 gzip=false decode_bytes=12970380 wire_bytes=12970380 rps=2816.4 failures=0  |

## 人工/环境验证（脚本不覆盖）

- 真实公网上游计费联调（需要真实 Key 与额度）；
- 真实 Kubernetes 集群安装（Helm chart 只做了 lint + render + 本地二进制启动验证）；
- 多实例长稳/soak 与对象存储（S3/MinIO）真实桶验证见 docs/VALIDATION.md。

## 复现

```bash
./scripts/acceptance.sh            # 全部
SKIP_PG=1 ./scripts/acceptance.sh  # 跳过 PG
```
