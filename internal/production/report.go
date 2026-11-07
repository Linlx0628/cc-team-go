package production

import (
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"
)

// ReportData is everything the production period report renders.
type ReportData struct {
	From        string
	To          string
	Summary     SummaryResult
	Projects    []ProjectRow
	Costs       CostsResult
	Health      []HealthRow
	Alerts      []Alert
	GeneratedAt time.Time
}

// BuildReportHTML renders the self-contained Chinese production report with
// inline CSS (no external assets, safe to attach to email or save as a file).
func BuildReportHTML(data ReportData) string {
	var b strings.Builder
	generated := data.GeneratedAt
	if generated.IsZero() {
		generated = time.Now()
	}
	b.WriteString(`<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8">`)
	b.WriteString(`<meta name="viewport" content="width=device-width, initial-scale=1">`)
	b.WriteString(`<title>产出质量报告 ` + esc(data.From) + ` ~ ` + esc(data.To) + `</title><style>`)
	b.WriteString(reportCSS)
	b.WriteString(`</style></head><body><div class="wrap">`)
	b.WriteString(`<header><h1>产出质量报告</h1><div class="meta">周期 ` + esc(data.From) + ` ~ ` + esc(data.To) +
		`（北京时间）· 生成于 ` + esc(generated.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")) + `</div></header>`)

	// Tiles.
	var toolCalls, edits, netLines, files, verify, errors, outputTokens int64
	for _, row := range data.Summary.Rows {
		toolCalls += row.ToolCalls
		edits += row.EditCount
		netLines += row.NetLines
		files += row.Files
		verify += row.VerifyRuns
		errors += row.EditErrors
		outputTokens += row.OutputTokens
	}
	var totalCost float64
	for _, row := range data.Costs.Rows {
		totalCost += row.TotalCost
	}
	b.WriteString(`<section class="tiles">`)
	tile := func(label, value, sub string) {
		b.WriteString(`<div class="tile"><div class="label">` + esc(label) + `</div><div class="value">` + esc(value) + `</div><div class="sub">` + esc(sub) + `</div></div>`)
	}
	tile("成员数", itoa(int64(len(data.Summary.Rows))), "有工具事件的成员")
	tile("工具调用", itoa(toolCalls), "全部工具")
	tile("代码编辑", itoa(edits), "代码文件口径")
	tile("净增行数", itoa(netLines), "新增-删除")
	tile("涉及文件", itoa(files), "去重代码文件")
	tile("验证次数", itoa(verify), "test/lint 命令")
	tile("编辑失败", itoa(errors), "错误结果")
	tile("等效成本", "$"+strconv.FormatFloat(totalCost, 'f', 2, 64), "参考牌价折算")
	tile("输出 Token", itoa(outputTokens), "usage_daily.output")
	b.WriteString(`</section>`)

	// Member table.
	b.WriteString(`<section><h2>成员产出对比</h2>`)
	b.WriteString(`<div class="scroll"><table><thead><tr><th>成员</th><th>工具调用</th><th>代码编辑</th><th>净增行</th><th>文件</th><th>失败率</th><th>重写率</th><th>验证密度</th><th>Token/行</th></tr></thead><tbody>`)
	if len(data.Summary.Rows) == 0 {
		b.WriteString(`<tr><td colspan="9" class="empty">该周期无数据</td></tr>`)
	}
	for _, row := range data.Summary.Rows {
		b.WriteString(`<tr><td>` + esc(memberLabel(row.UserName, row.UserKey)) + `</td><td class="num">` + itoa(row.ToolCalls) +
			`</td><td class="num">` + itoa(row.EditCount) + `</td><td class="num">` + itoa(row.NetLines) +
			`</td><td class="num">` + itoa(row.Files) + `</td><td class="num">` + pct(row.FailRate) +
			`</td><td class="num">` + pct(row.RewriteRate) + `</td><td class="num">` + f2(row.VerifyDensity) +
			`</td><td class="num">` + f2(row.TokenPerLine) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></div>`)
	if len(data.Summary.ZeroOutput) > 0 {
		parts := make([]string, 0, len(data.Summary.ZeroOutput))
		for _, member := range data.Summary.ZeroOutput {
			parts = append(parts, esc(memberLabel(member.UserName, member.UserKey))+"（"+itoa(member.OutputTokens)+" tokens）")
		}
		b.WriteString(`<p class="note">有模型用量但无工具事件：` + strings.Join(parts, "、") + `</p>`)
	}
	b.WriteString(`</section>`)

	// Projects.
	b.WriteString(`<section><h2>项目分布</h2>`)
	b.WriteString(`<div class="scroll"><table><thead><tr><th>项目</th><th>成员</th><th>会话</th><th>文件</th><th>净增行</th><th>编辑</th></tr></thead><tbody>`)
	if len(data.Projects) == 0 {
		b.WriteString(`<tr><td colspan="6" class="empty">该周期无数据</td></tr>`)
	}
	for _, row := range data.Projects {
		b.WriteString(`<tr><td>` + esc(row.Project) + `</td><td class="num">` + itoa(row.Users) +
			`</td><td class="num">` + itoa(row.Sessions) + `</td><td class="num">` + itoa(row.Files) +
			`</td><td class="num">` + itoa(row.NetLines) + `</td><td class="num">` + itoa(row.EditCount) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></div></section>`)

	// Costs.
	b.WriteString(`<section><h2>等值成本</h2>`)
	b.WriteString(`<div class="scroll"><table><thead><tr><th>成员</th><th>模型成本</th><th>缓存成本</th><th>合计</th></tr></thead><tbody>`)
	if len(data.Costs.Rows) == 0 {
		b.WriteString(`<tr><td colspan="4" class="empty">该周期无数据</td></tr>`)
	}
	for _, row := range data.Costs.Rows {
		b.WriteString(`<tr><td>` + esc(memberLabel(row.UserName, row.UserKey)) + `</td><td class="num">$` +
			strconv.FormatFloat(row.ModelCost, 'f', 2, 64) + `</td><td class="num">$` +
			strconv.FormatFloat(row.CacheCost, 'f', 2, 64) + `</td><td class="num">$` +
			strconv.FormatFloat(row.TotalCost, 'f', 2, 64) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></div>`)
	b.WriteString(`<p class="note">USD/1M tokens，参考牌价折算，非实际账单。
		未配置牌价的模型成本记 0：` + esc(strings.Join(data.Costs.Unpriced, "、")) + `</p></section>`)

	// Alerts.
	b.WriteString(`<section><h2>告警</h2>`)
	if len(data.Alerts) == 0 {
		b.WriteString(`<p class="note">该周期无告警</p>`)
	} else {
		sortAlerts(data.Alerts)
		b.WriteString(`<div class="scroll"><table><thead><tr><th>时间</th><th>成员</th><th>类型</th><th>详情</th></tr></thead><tbody>`)
		for _, alert := range data.Alerts {
			b.WriteString(`<tr><td>` + esc(bjTime(alert.Time)) + `</td><td>` + esc(memberLabel(alert.UserName, alert.UserKey)) +
				`</td><td>` + esc(alert.KindLabel) + `</td><td>` + esc(alert.DetailText) + `</td></tr>`)
		}
		b.WriteString(`</tbody></table></div>`)
	}
	b.WriteString(`</section>`)

	// Context health.
	b.WriteString(`<section><h2>上下文健康度</h2>`)
	b.WriteString(`<div class="scroll"><table><thead><tr><th>成员</th><th>缓存读取</th><th>新增输入</th><th>命中率</th><th>评价</th></tr></thead><tbody>`)
	if len(data.Health) == 0 {
		b.WriteString(`<tr><td colspan="5" class="empty">该周期无数据</td></tr>`)
	}
	for _, row := range data.Health {
		b.WriteString(`<tr><td>` + esc(memberLabel(row.UserName, row.UserKey)) + `</td><td class="num">` + itoa(row.CacheRead) +
			`</td><td class="num">` + itoa(row.InputTokens) + `</td><td class="num">` +
			strconv.FormatFloat(row.Ratio*100, 'f', 1, 64) + `%</td><td>` + esc(row.Advice) + `</td></tr>`)
	}
	b.WriteString(`</tbody></table></div></section>`)

	// Appendix.
	b.WriteString(`<section class="appendix"><h2>口径说明</h2><ul>`)
	for _, line := range []string{
		"净增行数 = 代码文件新增行 - 删除行；文档（md/markdown/txt/rst/adoc）不计入代码产出。",
		"失败率 = 代码编辑错误数 / 代码编辑数；重写率 = 删除行 / 新增行；验证密度 = test/lint 命令数 / 代码编辑数。",
		"Token/行 = usage_daily.output_tokens / 净增行数（净增行数需大于 0）。",
		"工具调用统计全部工具；代码编辑只计文件工具且扩展名非文档。",
		"等值成本按 USD/1M tokens 参考牌价折算，非实际账单；峰谷方案按 usage_hourly_model 分档。",
		"上下文命中率 = 缓存读取 / (缓存读取 + 新增输入)，关联 users 表时同时匹配 profile 与 user_key。",
		"时间口径：北京时间 UTC+8；告警时间以北京日界统计。",
	} {
		b.WriteString(`<li>` + esc(line) + `</li>`)
	}
	b.WriteString(`</ul></section>`)
	b.WriteString(`</div></body></html>`)
	return b.String()
}

// memberLabel prefers the display name and falls back to the member key.
func memberLabel(name, key string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return key
}

// bjTime formats an RFC3339 timestamp in Beijing time.
func bjTime(value string) string {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return value
	}
	return t.In(time.FixedZone("CST", 8*3600)).Format("2006-01-02 15:04")
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func pct(v *float64) string {
	if v == nil {
		return "—"
	}
	return strconv.FormatFloat(*v*100, 'f', 1, 64) + "%"
}

func f2(v *float64) string {
	if v == nil {
		return "—"
	}
	return strconv.FormatFloat(*v, 'f', 2, 64)
}

func esc(s string) string { return html.EscapeString(s) }

const reportCSS = `
:root{--accent:#2f6e50;--bg:#f6f7f5;--card:#fff;--line:#e2e5e0;--muted:#6b7280}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:#1f2937;font:14px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Hiragino Sans GB","Microsoft YaHei",sans-serif}
.wrap{max-width:1080px;margin:0 auto;padding:32px 20px 56px}
header h1{margin:0;font-size:26px;color:var(--accent)}
header .meta{margin-top:6px;color:var(--muted);font-size:13px}
section{margin-top:28px;background:var(--card);border:1px solid var(--line);border-radius:12px;padding:18px 20px}
h2{margin:0 0 14px;font-size:17px;color:var(--accent)}
.tiles{display:grid;grid-template-columns:repeat(3,1fr);gap:12px;background:transparent;border:0;padding:0}
.tile{background:var(--card);border:1px solid var(--line);border-radius:12px;padding:14px 16px}
.tile .label{color:var(--muted);font-size:12px}
.tile .value{font-size:24px;font-weight:700;margin-top:4px}
.tile .sub{color:var(--muted);font-size:12px;margin-top:2px}
.scroll{overflow-x:auto}
table{width:100%;border-collapse:collapse;font-size:13px;min-width:640px}
th,td{padding:8px 10px;border-bottom:1px solid var(--line);text-align:left;white-space:nowrap}
th{background:#f0f3f0;font-weight:600;color:#374151}
td.num{text-align:right;font-variant-numeric:tabular-nums}
tr:last-child td{border-bottom:0}
.empty{text-align:center;color:var(--muted);padding:18px}
.note{color:var(--muted);font-size:12px;margin:10px 0 0}
.appendix ul{margin:0;padding-left:20px;color:#374151;font-size:13px}
.appendix li{margin:4px 0}
@media (max-width:760px){.tiles{grid-template-columns:repeat(2,1fr)}}
`

var _ = fmt.Sprint
