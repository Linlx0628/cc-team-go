# 评审质量与合并门禁

设置 → 系统与运维 → **评审质量**。这一页把代码评审从“有没有跑”升级为“评得怎么样、能不能合”。

## 1. 质量总览

按所选周期（近 7 / 30 / 90 天）与仓库聚合：

| 指标 | 含义 |
| --- | --- |
| 评审运行 | 周期内的评审次数（最多扫描 5000 次） |
| 完成 | 状态为 `success`、`completed`、`completed_with_errors` 的运行 |
| 意见总数 | 评审产生的评论条数 |
| 未解决运行 | 已产生意见、尚未标记解决且仍有未忽略意见的运行 |
| 平均解决时长 | 有 `resolved_at` 的运行从开始到解决的平均小时数 |

每日趋势：绿柱=运行次数，灰柱=意见数；意见类型 Top 按关键词归类（安全 / 并发 / 空指针边界 / 错误处理 / 性能 / 可读性 / 其他），只做趋势参考，不参与门禁判定。

## 2. 合并门禁

用于 CI 在合并前查询仓库的“未解决评审积压”：

```bash
curl -s -H "Authorization: Bearer $GATE_TOKEN" \
  "https://你的域名/api/review/gate?repo=<仓库ID>"
```

返回示例：

```json
{
  "pass": false,
  "repo": "d19c7ca9",
  "repoName": "charging-pile",
  "gateEnabled": true,
  "thresholds": { "maxUnresolvedRuns": 0, "maxUnresolvedComments": 5 },
  "unresolvedRuns": 1,
  "unresolvedComments": 6,
  "blocking": [ { "id": 7, "branch": "feature/x", "comments": 6 } ]
}
```

- **统计口径**：全部门店未解决运行都算，**不受页面时间窗影响**（避免 30 天前遗留的意见被“时间过滤”放行）。
- **启用开关**：关闭时接口仍返回统计，但 `pass` 恒为 `true`，仅作展示；开启后才按阈值判定。
- **阈值**：允许未解决运行数、允许未解决意见数，超过任一项即 `pass=false`。
- **Token**：`codeReview.gateToken`；设置页留空表示不修改。未配置 Token 时只接受管理员会话，CI 无法匿名调用。

CI 示例（GitHub Actions）：

```yaml
- name: review gate
  run: |
    body=$(curl -sf -H "Authorization: Bearer ${{ secrets.REVIEW_GATE_TOKEN }}" \
      "${{ secrets.CC_TEAM_URL }}/api/review/gate?repo=${{ vars.REVIEW_REPO_ID }}")
    echo "$body"
    test "$(echo "$body" | jq -r .pass)" = "true"
```

## 3. 数据与边界

- 数据来自 `code_review_runs` / `code_review_comments`，只读查询，不影响请求链路。
- 未解决判定：运行已结束、`resolved=0`、`comments_count>0`，且至少有一条 `dismissed=0` 的意见。
- 历史 Node 版状态 `success` / `completed_with_errors` 已兼容；`failed` / `skipped` 不计入完成数。
- 门禁查询按仓库，不支持 `repo=*` 聚合；多仓库请分别查询。

## ⚠️ 注意

- 门禁只回答“有没有未解决意见”，不判断意见严重级别；如需更严格策略，可在 CI 端结合 `blocking[].comments` 再做一层判断。
- 调整阈值后建议先用 CI 的 dry-run 跑一次，确认不会误拦正常合并。
- Token 属于 CI 凭据：只读、可随时轮换；不要写进仓库文件。
