package mcp

import "encoding/json"

// defaultTools returns the tool catalog. Descriptions are user-facing: they are
// what the model reads before deciding to call a tool, so they explain when to
// call and how to interpret the numbers, not how the tool is implemented.
func defaultTools() []toolDef {
	schema := func(s string) json.RawMessage { return json.RawMessage(s) }
	empty := schema(`{"type":"object","properties":{},"required":[]}`)
	return []toolDef{
		{
			Name:        "my_quota",
			Description: "查询我的配额与状态：各额度池的余额（已用/上限/剩余/当前峰谷倍率/临时加量）、今日用量合计、签到状态、本周加量申请余额。开始大任务前或收到 429 之后调用，确认还剩多少额度。",
			InputSchema: empty,
		},
		{
			Name:        "price_list",
			Description: "查询当前时段的模型倍率价目表：rate 越低越便宜（配额扣减 = 真实 token × rate）。挑选模型前调用，选便宜又够用的。",
			InputSchema: empty,
		},
		{
			Name:        "check_in",
			Description: "每日签到：随机领取一笔 token 奖励（计入当日配额）。每天一次，已签到会如实提示。",
			InputSchema: empty,
		},
		{
			Name:        "request_quota",
			Description: "向管理员提交加量申请（写操作）。每北京日限提交 1 次、每周被处理数有上限；不限量的池无需申请。",
			InputSchema: schema(`{"type":"object","properties":{"reason":{"type":"string","description":"申请理由（必填，200 字以内）"},"pool":{"type":"string","description":"额度池名（可选，缺省取第一个可申请的池）"}},"required":["reason"]}`),
		},
		{
			Name:        "my_usage",
			Description: "查询我的 token 用量明细：今日（或指定日期范围）合计、按模型统计（真实 token 与计入配额的计权值并排）、24 小时请求分布、按客户端统计。用户问「我今天用了多少/花在哪」时调用。",
			InputSchema: schema(`{"type":"object","properties":{"start":{"type":"string","description":"起始日期 YYYY-MM-DD（北京时间，可选）"},"end":{"type":"string","description":"结束日期 YYYY-MM-DD（可选，缺省=起始日）"},"protocol":{"type":"string","enum":["anthropic","responses"],"description":"可选协议过滤"}},"required":[]}`),
		},
		{
			Name:        "leaderboard",
			Description: "团队排行榜：按维度（requests 请求数 / tokens 用量 / cacheRate 缓存率 / output 输出 token）× 时间窗（today/today、week 近 7 天、30d 近 30 天）。看自己在团队里的位置时调用。",
			InputSchema: schema(`{"type":"object","properties":{"dimension":{"type":"string","enum":["requests","tokens","cacheRate","output"]},"window":{"type":"string","enum":["today","week","30d"]}},"required":[]}`),
		},
		{
			Name:        "code_review_list",
			Description: "查看代码评审：哪些仓库允许在线触发、各自上次评审状态、最近的评审运行（评审范围/覆盖提交数/状态/意见数/token）。范围里的 commits 是本次增量覆盖的提交个数——合并带进来的提交会一起算进去。想知道「我的改动评过没有」时调用。状态为 partial（部分完成）时本次没有评完——不要说「没有问题」，未评审的文件从没被检查过。",
			InputSchema: schema(`{"type":"object","properties":{"limit":{"type":"number","description":"返回最近多少次运行（默认 10，最多 50）"}},"required":[]}`),
			review:      true,
		},
		{
			Name:        "code_review_trigger",
			Description: "触发一次代码评审（写操作，消耗 token）。评审的是仓库里已提交的最新代码，不是工作区未提交的改动。每 Key 60 秒只能触发一次；仓库需管理员开启「允许在线触发」。",
			InputSchema: schema(`{"type":"object","properties":{"repo":{"type":"string","description":"仓库名称或 ID（可选，缺省=全部已开启在线触发的仓库）"}},"required":[]}`),
			review:      true,
		},
		{
			Name:        "code_review_findings",
			Description: "查询代码评审发现的具体问题（文件、行号、问题描述、建议改法）。用户问「最近有没有代码评审的问题」「我负责的仓库有哪些要改的」时调用这个（而不是 code_review_list —— 那个只有计数）。只返回自己是成员的仓库。",
			InputSchema: schema(`{"type":"object","properties":{"repo":{"type":"string","description":"仓库名称或 ID（可选，缺省=自己负责的全部仓库）"},"limit":{"type":"number","description":"最多返回多少条意见（默认 20，最多 100）"}},"required":[]}`),
			review:      true,
		},
	}
}
