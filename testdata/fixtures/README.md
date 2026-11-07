# golden fixtures

P0-03 产出：数据面与控制面的请求/上游响应/旧版实际响应/记账期望。

计划结构：

```text
fixtures/
  data-plane/<scenario>/
    request.json        # method/path/headers/body（已脱敏）
    upstream.sse        # mock 上游原始 SSE 字节（或 upstream.json）
    expected.json       # status/headers/body 或事件序列
    usage.expected.json # usage_* / point_* 表期望变化
  admin/<scenario>/
  member/<scenario>/
  mcp/<scenario>/
```

时间、随机数、sticky/退避相关字段需归一化；回放器见 `scripts/replay/`。
