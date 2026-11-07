package export

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"

	"cc-team-go/internal/export/xlsx"
)

// HTML renders the self-contained Chinese report (inline CSS, no external
// assets), matching the legacy buildReportHTML layout: nine tiles, daily,
// member, billing-attribution, model, daily×member matrix and a footer with the
// accounting contract.
func (r *Report) HTML() string {
	kindLabel := "月度"
	if r.Period == "week" {
		kindLabel = "周度"
	}
	periodLabel := r.From + " ~ " + r.To
	maxDaily := int64(1)
	for _, d := range r.Daily {
		if d.Total > maxDaily {
			maxDaily = d.Total
		}
	}
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">`)
	b.WriteString(`<meta name="viewport" content="width=device-width,initial-scale=1">`)
	b.WriteString(`<title>` + Esc(r.ProfileName) + ` ` + kindLabel + `用量报告 ` + Esc(periodLabel) + `</title><style>`)
	b.WriteString(`:root{--accent:#2f6e50;--line:#e5e7eb;--dim:#6b7280}*{box-sizing:border-box}` +
		`body{font:14px/1.65 -apple-system,BlinkMacSystemFont,"PingFang SC","Microsoft YaHei",sans-serif;color:#1f2937;background:#fbfbf8;margin:0;padding:28px 20px 40px}` +
		`.wrap{max-width:1080px;margin:0 auto}h1{font-size:21px;margin:0 0 4px;letter-spacing:.2px}` +
		`.sub{color:var(--dim);font-size:12.5px;margin-bottom:20px}.sub b{color:#1f2937}` +
		`.badge{display:inline-block;background:#eef4f0;color:var(--accent);border:1px solid #d6e4dc;border-radius:4px;padding:1px 8px;font-size:11px;margin-left:8px;vertical-align:2px}` +
		`.tiles{display:grid;grid-template-columns:repeat(auto-fill,minmax(150px,1fr));gap:10px;margin:18px 0 8px}` +
		`.tile{background:#fff;border:1px solid var(--line);border-radius:8px;padding:12px 14px}.tile .k{font-size:11px;color:var(--dim)}` +
		`.tile .v{font-size:19px;font-weight:650;margin-top:3px;font-variant-numeric:tabular-nums;letter-spacing:-.2px}` +
		`h2{font-size:15.5px;margin:30px 0 10px;padding-left:10px;border-left:3px solid var(--accent)}` +
		`.note{font-size:11.5px;color:var(--dim);margin:-4px 0 10px}.tbl-scroll{overflow-x:auto;border:1px solid var(--line);border-radius:8px;background:#fff}` +
		`table{border-collapse:collapse;width:100%;font-size:12.5px}th,td{border-bottom:1px solid #eef0ee;padding:7px 10px;text-align:left;white-space:nowrap}` +
		`thead th{background:#f3f4f1;font-weight:600;font-size:11.5px;color:#374151}` +
		`tbody tr:last-child td,tfoot th,tfoot td{border-bottom:none}tfoot tr{border-top:2px solid var(--line);background:#fafaf7;font-weight:600}` +
		`td.n,th.n{text-align:right;font-variant-numeric:tabular-nums}td.hl{color:var(--accent);font-weight:650}` +
		`td.mono{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:11px;color:var(--dim)}` +
		`td.empty{text-align:center;color:var(--dim);padding:22px 0}.empty-block{background:#fff;border:1px dashed var(--line);border-radius:8px;color:var(--dim);text-align:center;padding:26px 0;font-size:12.5px}` +
		`td.bar-cell{min-width:120px}.bar{background:#eef2ee;border-radius:3px;height:8px;overflow:hidden}` +
		`.bar i{display:block;height:100%;background:linear-gradient(90deg,#4d8a6d,#2f6e50);border-radius:3px}` +
		`table.matrix .rowh{background:#f3f4f1;text-align:left;font-weight:600}table.matrix td.cell-has{background:#f2f7f3}` +
		`.foot{margin-top:26px;color:var(--dim);font-size:11.5px;line-height:1.8;border-top:1px solid var(--line);padding-top:12px}</style></head><body><div class="wrap">`)

	b.WriteString(`<h1>` + Esc(r.ProfileName) + ` · ` + kindLabel + `用量报告<span class="badge">` + Esc(nonEmpty(r.Protocol, "—")) + `</span></h1>`)
	b.WriteString(`<div class="sub">周期 <b>` + Esc(periodLabel) + `</b>`)
	if r.Upstream != "" {
		b.WriteString(` · 上游 <b>` + Esc(r.Upstream) + `</b>`)
	}
	b.WriteString(` · 生成于 ` + Esc(r.GeneratedAt) + `</div>`)

	tile := func(k string, v int64) {
		b.WriteString(`<div class="tile"><div class="k">` + k + `</div><div class="v">` + fmtCn(v) + `</div></div>`)
	}
	b.WriteString(`<div class="tiles">`)
	tile("请求次数", r.Summary.Requests)
	tile("输入 Token", r.Summary.Input)
	tile("输出 Token", r.Summary.Output)
	tile("缓存写入", r.Summary.CacheWrite)
	tile("缓存读取", r.Summary.CacheRead)
	tile("总 Token(含缓存)", r.Summary.Total)
	tile("计权 Token(配额口径)", r.Summary.Weighted)
	tile("活跃用户", r.Summary.ActiveUsers)
	tile("有数据天数", r.Summary.DaysWithData)
	b.WriteString(`</div>`)

	// 每日用量
	b.WriteString(`<h2>每日用量</h2><div class="tbl-scroll"><table><thead><tr><th>日期</th><th class="n">请求</th><th class="n">输入</th><th class="n">输出</th><th class="n">缓存写入</th><th class="n">缓存读取</th><th class="n">总Token</th><th class="n">计权Token</th><th>占比</th></tr></thead><tbody>`)
	if len(r.Daily) == 0 {
		b.WriteString(`<tr><td class="empty" colspan="9">该周期无数据</td></tr>`)
	}
	for _, d := range r.Daily {
		width := 0.0
		if d.Total > 0 {
			width = float64(d.Total) / float64(maxDaily) * 100
			if width < 1.5 {
				width = 1.5
			}
		}
		fmt.Fprintf(&b, `<tr><td>%s</td><td class="n">%s</td><td class="n">%s</td><td class="n">%s</td><td class="n">%s</td><td class="n">%s</td><td class="n hl">%s</td><td class="n">%s</td><td class="bar-cell"><div class="bar"><i style="width:%.1f%%"></i></div></td></tr>`,
			Esc(d.Date), fmtCn(d.Requests), fmtCn(d.Input), fmtCn(d.Output), fmtCn(d.CacheWrite), fmtCn(d.CacheRead), fmtCn(d.Total), fmtCn(d.Weighted), width)
	}
	b.WriteString(`</tbody><tfoot><tr><th>合计</th><td class="n">` + fmtCn(r.Summary.Requests) + `</td><td class="n">` + fmtCn(r.Summary.Input) + `</td><td class="n">` + fmtCn(r.Summary.Output) + `</td><td class="n">` + fmtCn(r.Summary.CacheWrite) + `</td><td class="n">` + fmtCn(r.Summary.CacheRead) + `</td><td class="n">` + fmtCn(r.Summary.Total) + `</td><td class="n">` + fmtCn(r.Summary.Weighted) + `</td><td></td></tr></tfoot></table></div>`)

	// 用户使用情况
	b.WriteString(`<h2>用户使用情况</h2><div class="tbl-scroll"><table><thead><tr><th>用户</th><th>Key</th><th class="n">请求</th><th class="n">输入</th><th class="n">输出</th><th class="n">缓存写入</th><th class="n">缓存读取</th><th class="n">总Token</th><th class="n">计权Token</th><th class="n">活跃天数</th><th>最近活跃</th></tr></thead><tbody>`)
	if len(r.Users) == 0 {
		b.WriteString(`<tr><td class="empty" colspan="11">该周期无数据</td></tr>`)
	}
	for _, u := range r.Users {
		b.WriteString(`<tr><td>` + Esc(nonEmpty(u.Name, "-")) + `</td><td class="mono">` + Esc(MaskKey(u.Key)) + `</td><td class="n">` + fmtCn(u.Requests) + `</td><td class="n">` + fmtCn(u.Input) + `</td><td class="n">` + fmtCn(u.Output) + `</td><td class="n">` + fmtCn(u.CacheWrite) + `</td><td class="n">` + fmtCn(u.CacheRead) + `</td><td class="n hl">` + fmtCn(u.Total) + `</td><td class="n">` + fmtCn(u.Weighted) + `</td><td class="n">` + fmtCn(u.ActiveDays) + `</td><td>` + Esc(nonEmpty(u.LastDay, "-")) + `</td></tr>`)
	}
	b.WriteString(`</tbody><tfoot><tr><th>合计</th><th></th><td class="n">` + fmtCn(r.Summary.Requests) + `</td><td class="n">` + fmtCn(r.Summary.Input) + `</td><td class="n">` + fmtCn(r.Summary.Output) + `</td><td class="n">` + fmtCn(r.Summary.CacheWrite) + `</td><td class="n">` + fmtCn(r.Summary.CacheRead) + `</td><td class="n">` + fmtCn(r.Summary.Total) + `</td><td class="n">` + fmtCn(r.Summary.Weighted) + `</td><td colspan="2"></td></tr></tfoot></table></div>`)

	// 模型计费归因
	b.WriteString(`<h2>模型计费归因(哪个模型消耗高)</h2>`)
	b.WriteString(r.attributionSummaryHTML())
	b.WriteString(`<div class="tbl-scroll"><table><thead><tr><th>模型</th><th class="n">计权Token</th><th class="n">计费占比</th><th>占比</th><th class="n">累计占比</th><th class="n">实际倍率</th><th class="n">请求</th></tr></thead><tbody>`)
	if len(r.ModelAnalysis.Rows) == 0 {
		b.WriteString(`<tr><td class="empty" colspan="7">该周期无数据(模型明细仅保留 400 天)</td></tr>`)
	}
	maxShare := 0.0001
	for _, row := range r.ModelAnalysis.Rows {
		if row.BillShare > maxShare {
			maxShare = row.BillShare
		}
	}
	for _, row := range r.ModelAnalysis.Rows {
		width := row.BillShare / maxShare * 100
		if row.BillShare > 0 && width < 1.5 {
			width = 1.5
		}
		eff := "-"
		if row.EffRate != nil {
			eff = rate2(*row.EffRate)
		}
		cum := "-"
		if row.CumShare != nil {
			cum = pct1(*row.CumShare)
		}
		fmt.Fprintf(&b, `<tr><td>%s</td><td class="n">%s</td><td class="n hl">%s</td><td class="bar-cell"><div class="bar"><i style="width:%.1f%%"></i></div></td><td class="n">%s</td><td class="n">%s</td><td class="n">%s</td></tr>`,
			Esc(row.Model), fmtCn(row.Weighted), pct1(row.BillShare), width, cum, eff, fmtCn(row.Requests))
	}
	b.WriteString(`</tbody></table></div>`)

	// 模型请求情况
	b.WriteString(`<h2>模型请求情况</h2><div class="note">⚠️ 模型明细仅保留最近 400 天,更早的周期此表可能为空。</div><div class="tbl-scroll"><table><thead><tr><th>模型</th><th class="n">请求</th><th class="n">输入</th><th class="n">输出</th><th class="n">缓存写入</th><th class="n">缓存读取</th><th class="n">总Token</th><th class="n">计权Token</th></tr></thead><tbody>`)
	if len(r.Models) == 0 {
		b.WriteString(`<tr><td class="empty" colspan="8">该周期无数据(模型明细仅保留 400 天)</td></tr>`)
	}
	for _, m := range r.Models {
		fmt.Fprintf(&b, `<tr><td>%s</td><td class="n">%s</td><td class="n">%s</td><td class="n">%s</td><td class="n">%s</td><td class="n">%s</td><td class="n hl">%s</td><td class="n">%s</td></tr>`,
			Esc(m.Model), fmtCn(m.Requests), fmtCn(m.Input), fmtCn(m.Output), fmtCn(m.CacheWrite), fmtCn(m.CacheRead), fmtCn(m.Total), fmtCn(m.Weighted))
	}
	b.WriteString(`</tbody></table></div>`)

	// 每日 × 用户矩阵
	b.WriteString(`<h2>每日 × 用户明细(总 Token)</h2>`)
	if len(r.Days) == 0 {
		b.WriteString(`<div class="empty-block">该周期无数据</div>`)
	} else {
		b.WriteString(`<div class="tbl-scroll"><table class="matrix"><thead><tr><th>用户 \ 日期</th>`)
		for _, d := range r.Days {
			b.WriteString(`<th class="n">` + Esc(d[5:]) + `</th>`)
		}
		b.WriteString(`<th class="n">合计</th></tr></thead><tbody>`)
		for _, u := range r.Users {
			b.WriteString(`<tr><th class="rowh">` + Esc(nonEmpty(u.Name, MaskKey(u.Key))) + `</th>`)
			var rowTotal int64
			for _, d := range r.Days {
				cell, ok := r.Matrix[u.Key][d]
				if !ok {
					b.WriteString(`<td></td>`)
					continue
				}
				rowTotal += cell.Total
				fmt.Fprintf(&b, `<td class="n cell-has" title="请求 %s">%s</td>`, fmtCn(cell.Requests), fmtCn(cell.Total))
			}
			b.WriteString(`<td class="n hl">` + fmtCn(rowTotal) + `</td></tr>`)
		}
		b.WriteString(`</tbody><tfoot><tr><th class="rowh">当日合计</th>`)
		byDate := map[string]int64{}
		for _, d := range r.Daily {
			byDate[d.Date] = d.Total
		}
		for _, d := range r.Days {
			b.WriteString(`<td class="n">` + fmtCn(byDate[d]) + `</td>`)
		}
		b.WriteString(`<td class="n hl">` + fmtCn(r.Summary.Total) + `</td></tr></tfoot></table></div>`)
	}

	b.WriteString(`<div class="foot">口径说明:总 Token = 输入 + 输出 + 缓存写入 + 缓存读取;计权 Token 为配额口径(含模型/时段计价倍率折算)。<br>时间口径为北京时间(UTC+8);周报为周一 ~ 周日。数据来源:usage_daily 聚合表。</div></div></body></html>`)
	return b.String()
}

// attributionSummaryHTML renders the one-paragraph attribution summary.
func (r *Report) attributionSummaryHTML() string {
	ma := r.ModelAnalysis
	if ma.TopModel == nil || len(ma.Rows) == 0 {
		return `<div class="note">该周期没有模型明细可归因(可能超出 400 天保留期)。</div>`
	}
	var parts []string
	top := `计费占比最高的是 <b>` + Esc(ma.TopModel.Model) + `</b>，占本周期配额消耗的 <b>` + pct1(ma.TopModel.BillShare) + `</b>`
	if ma.TopModel.EffRate != nil {
		top += `（实际倍率 ` + rate2(*ma.TopModel.EffRate) + `）`
	}
	parts = append(parts, top+`。`)
	if len(ma.Rows) >= 2 {
		parts = append(parts, `前两名合计 `+pct1(ma.Top2Share)+`。`)
	}
	if ma.Attribution < 0.999 {
		parts = append(parts, `<span style="color:#b45309">⚠️ 模型明细仅覆盖 `+pct1(ma.Attribution)+` 的计权消耗(超出 400 天保留期部分已无法归因)。</span>`)
	}
	parts = append(parts, `占比按计权 Token(配额口径)计算，落表时已折算当时的时段与模型倍率；「实际倍率」= 计权 ÷ 原始 Token，跨高峰边界或期间调整过倍率时会落在两档之间。`)
	return `<div class="note attr-note">` + strings.Join(parts, " ") + `</div>`
}

// XLSX renders the five-sheet workbook (汇总 / 每日用量 / 每日×用户 / 用户汇总 /
// 模型使用).
func (r *Report) XLSX() ([]byte, error) {
	meta := [][]any{
		{"方案用量报告", nil},
		{"方案", r.ProfileName},
		{"协议", nonEmpty(r.Protocol, "—")},
		{"上游", nonEmpty(r.Upstream, "—")},
		{"周期类型", map[string]string{"month": "月度", "week": "周度"}[r.Period]},
		{"周期", r.From + " ~ " + r.To},
		{"生成时间", r.GeneratedAt},
		{nil, nil},
		{"指标", "数值"},
		{"请求数", r.Summary.Requests},
		{"输入 Token", r.Summary.Input},
		{"输出 Token", r.Summary.Output},
		{"缓存写入 Token", r.Summary.CacheWrite},
		{"缓存读取 Token", r.Summary.CacheRead},
		{"总 Token(含缓存)", r.Summary.Total},
		{"计权 Token(配额口径)", r.Summary.Weighted},
		{"活跃用户数", r.Summary.ActiveUsers},
		{"有数据天数", r.Summary.DaysWithData},
		{nil, nil},
		{"口径说明", "总 Token = 输入 + 输出 + 缓存写入 + 缓存读取;计权 Token 为配额口径(含模型/时段计价倍率);时间口径北京时间(UTC+8);周报为周一~周日"},
		{"⚠️ 注意", "模型明细仅保留最近 400 天(usage_daily_model 清理策略),更早周期「模型使用」sheet 可能为空"},
	}
	if ma := r.ModelAnalysis; ma.TopModel != nil {
		part := `占比最高 ` + ma.TopModel.Model + `(` + pct1(ma.TopModel.BillShare)
		if ma.TopModel.EffRate != nil {
			part += `,实际倍率 ` + rate2(*ma.TopModel.EffRate)
		}
		part += `);前两名合计 ` + pct1(ma.Top2Share)
		meta = append(meta, []any{"计费归因", part})
		if ma.Attribution < 0.999 {
			meta = append(meta, []any{"⚠️ 归因覆盖", `模型明细仅覆盖 ` + pct1(ma.Attribution) + ` 的计权消耗(超出 400 天保留期部分无法归因)`})
		}
	}

	dailyRows := [][]any{{"日期", "请求", "输入", "输出", "缓存写入", "缓存读取", "总Token", "计权Token"}}
	for _, d := range r.Daily {
		dailyRows = append(dailyRows, []any{d.Date, d.Requests, d.Input, d.Output, d.CacheWrite, d.CacheRead, d.Total, d.Weighted})
	}
	dailyRows = append(dailyRows, []any{xlsx.Cell{Value: "合计", Bold: true}, r.Summary.Requests, r.Summary.Input, r.Summary.Output, r.Summary.CacheWrite, r.Summary.CacheRead, r.Summary.Total, r.Summary.Weighted})

	matrixRows := [][]any{}
	head := []any{"用户"}
	for _, d := range r.Days {
		head = append(head, d)
	}
	head = append(head, "合计")
	matrixRows = append(matrixRows, head)
	for _, u := range r.Users {
		row := []any{xlsx.Cell{Value: nonEmpty(u.Name, MaskKey(u.Key)), Bold: true}}
		var total int64
		for _, d := range r.Days {
			if cell, ok := r.Matrix[u.Key][d]; ok {
				row = append(row, cell.Total)
				total += cell.Total
			} else {
				row = append(row, "")
			}
		}
		row = append(row, xlsx.Cell{Value: total, Bold: true})
		matrixRows = append(matrixRows, row)
	}
	foot := []any{xlsx.Cell{Value: "当日合计", Bold: true}}
	byDate := map[string]int64{}
	for _, d := range r.Daily {
		byDate[d.Date] = d.Total
	}
	for _, d := range r.Days {
		foot = append(foot, xlsx.Cell{Value: byDate[d], Bold: true})
	}
	foot = append(foot, xlsx.Cell{Value: r.Summary.Total, Bold: true})
	matrixRows = append(matrixRows, foot)

	userRows := [][]any{{"用户", "Key", "请求", "输入", "输出", "缓存写入", "缓存读取", "总Token", "计权Token", "活跃天数", "最近活跃"}}
	for _, u := range r.Users {
		userRows = append(userRows, []any{nonEmpty(u.Name, "-"), MaskKey(u.Key), u.Requests, u.Input, u.Output, u.CacheWrite, u.CacheRead, u.Total, u.Weighted, u.ActiveDays, nonEmpty(u.LastDay, "-")})
	}
	userRows = append(userRows, []any{xlsx.Cell{Value: "合计", Bold: true}, "", r.Summary.Requests, r.Summary.Input, r.Summary.Output, r.Summary.CacheWrite, r.Summary.CacheRead, r.Summary.Total, r.Summary.Weighted, "", ""})

	modelRows := [][]any{{"模型", "请求", "输入", "输出", "缓存写入", "缓存读取", "总Token", "计权Token", "计费占比(%)", "累计占比(%)", "实际倍率"}}
	if len(r.ModelAnalysis.Rows) > 0 {
		byModel := map[string]ModelRow{}
		for _, m := range r.Models {
			byModel[m.Model] = m
		}
		for _, a := range r.ModelAnalysis.Rows {
			m := byModel[a.Model]
			bill, cum, eff := "", "", "-"
			bill = strconv.FormatFloat(roundTo(a.BillShare*100, 1), 'f', 1, 64)
			if a.CumShare != nil {
				cum = strconv.FormatFloat(roundTo(*a.CumShare*100, 1), 'f', 1, 64)
			}
			if a.EffRate != nil {
				eff = rate2(*a.EffRate)
			}
			modelRows = append(modelRows, []any{a.Model, m.Requests, m.Input, m.Output, m.CacheWrite, m.CacheRead, m.Total, m.Weighted, bill, cum, eff})
		}
	} else {
		for _, m := range r.Models {
			modelRows = append(modelRows, []any{m.Model, m.Requests, m.Input, m.Output, m.CacheWrite, m.CacheRead, m.Total, m.Weighted, "", "", "-"})
		}
	}
	if len(r.Models) == 0 {
		modelRows = append(modelRows, []any{"该周期无数据(模型明细仅保留 400 天)"})
	}

	sheets := []xlsx.Sheet{
		{Name: "汇总", Rows: meta},
		{Name: "每日用量", Rows: dailyRows},
		{Name: "每日×用户", Rows: matrixRows},
		{Name: "用户汇总", Rows: userRows},
		{Name: "模型使用", Rows: modelRows},
	}
	var buf bytes.Buffer
	if err := xlsx.Write(&buf, sheets); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CSV renders a flat CSV summary (extra format requested by the backend port).
func (r *Report) CSV() ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	writeCSV := func(row ...string) { _ = w.Write(row) }
	kindLabel := "月度"
	if r.Period == "week" {
		kindLabel = "周度"
	}
	writeCSV("方案", r.ProfileName)
	writeCSV("协议", nonEmpty(r.Protocol, "—"))
	writeCSV("周期类型", kindLabel)
	writeCSV("周期", r.From+" ~ "+r.To)
	writeCSV("生成时间", r.GeneratedAt)
	writeCSV()
	writeCSV("指标", "数值")
	writeCSV("请求数", fmtCn(r.Summary.Requests))
	writeCSV("输入 Token", fmtCn(r.Summary.Input))
	writeCSV("输出 Token", fmtCn(r.Summary.Output))
	writeCSV("缓存写入 Token", fmtCn(r.Summary.CacheWrite))
	writeCSV("缓存读取 Token", fmtCn(r.Summary.CacheRead))
	writeCSV("总 Token(含缓存)", fmtCn(r.Summary.Total))
	writeCSV("计权 Token(配额口径)", fmtCn(r.Summary.Weighted))
	writeCSV()
	writeCSV("日期", "请求", "输入", "输出", "缓存写入", "缓存读取", "总Token", "计权Token")
	for _, d := range r.Daily {
		writeCSV(d.Date, i64(d.Requests), i64(d.Input), i64(d.Output), i64(d.CacheWrite), i64(d.CacheRead), i64(d.Total), i64(d.Weighted))
	}
	writeCSV()
	writeCSV("用户", "Key", "请求", "输入", "输出", "缓存写入", "缓存读取", "总Token", "计权Token", "活跃天数", "最近活跃")
	for _, u := range r.Users {
		writeCSV(nonEmpty(u.Name, "-"), MaskKey(u.Key), i64(u.Requests), i64(u.Input), i64(u.Output), i64(u.CacheWrite), i64(u.CacheRead), i64(u.Total), i64(u.Weighted), i64(u.ActiveDays), nonEmpty(u.LastDay, "-"))
	}
	writeCSV()
	writeCSV("模型", "请求", "输入", "输出", "缓存写入", "缓存读取", "总Token", "计权Token", "计费占比(%)", "累计占比(%)", "实际倍率")
	for _, a := range r.ModelAnalysis.Rows {
		bill := strconv.FormatFloat(roundTo(a.BillShare*100, 1), 'f', 1, 64)
		cum := ""
		if a.CumShare != nil {
			cum = strconv.FormatFloat(roundTo(*a.CumShare*100, 1), 'f', 1, 64)
		}
		eff := "-"
		if a.EffRate != nil {
			eff = rate2(*a.EffRate)
		}
		writeCSV(a.Model, i64(a.Requests), i64(a.Raw), "", "", "", i64(a.Raw), i64(a.Weighted), bill, cum, eff)
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func i64(v int64) string { return strconv.FormatInt(v, 10) }
