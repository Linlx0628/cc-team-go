package review

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// BuildReportHTML renders the self-contained HTML report (port of
// buildReviewReportHTML): zero external assets, table layout, every field
// escaped because all content originates in the reviewed repository.
func BuildReportHTML(run *Run, comments []Comment, repo *Repo, coverage *Coverage) string {
	var r Run
	if run != nil {
		r = *run
	}
	repoName := r.RepoName
	if repo != nil && repo.Name != "" {
		repoName = repo.Name
	}
	cov := coverage
	if cov == nil && strings.TrimSpace(r.CoverageJSON) != "" {
		var c Coverage
		if err := json.Unmarshal([]byte(r.CoverageJSON), &c); err == nil {
			cov = &c
		}
	}
	unreviewed, covDone, covSel := 0, 0, 0
	covWhy := ""
	if cov != nil {
		if cov.Failed > 0 {
			unreviewed = cov.Failed
		}
		if cov.Completed > 0 {
			covDone = cov.Completed
		}
		if cov.Selected > 0 {
			covSel = cov.Selected
		}
		covWhy = htmlCoverWhy(cov)
	}
	var notReviewed []string
	if cov != nil {
		for _, s := range cov.Sample {
			if s.Path != "" {
				notReviewed = append(notReviewed, s.Path)
			}
		}
	}
	// Group comments by path, preserving first-seen order.
	var paths []string
	grouped := map[string][]Comment{}
	for _, c := range comments {
		p := c.Path
		if p == "" {
			p = "?"
		}
		if _, ok := grouped[p]; !ok {
			paths = append(paths, p)
		}
		grouped[p] = append(grouped[p], c)
	}
	rangeSrc := r.RangeSource
	if rangeSrc == "" {
		if r.RangeMode == "single" {
			rangeSrc = "single"
		} else {
			rangeSrc = "cursor"
		}
	}
	rangeTag := map[string]string{
		"cold": "冷启动回溯", "rewritten": "游标失效回溯", "manual": "手动补评", "cursor": "增量",
	}[rangeSrc]
	if rangeTag == "" {
		if r.RangeMode == "single" {
			rangeTag = "单提交"
		} else {
			rangeTag = "增量"
		}
	}
	rangeText := rangeTag + " "
	if r.RangeMode == "single" || r.FromCommit == "" {
		rangeText += escH(sliceChars(r.ToCommit, 10))
	} else {
		rangeText += escH(sliceChars(r.FromCommit, 10)) + " → " + escH(sliceChars(r.ToCommit, 10))
	}
	var commits []CommitBrief
	if strings.TrimSpace(r.CommitsJSON) != "" {
		_ = json.Unmarshal([]byte(r.CommitsJSON), &commits)
	}
	commitsTotal := r.CommitsCount
	if commitsTotal == 0 {
		commitsTotal = len(commits)
	}
	var warnings []json.RawMessage
	if strings.TrimSpace(r.WarningsJSON) != "" {
		_ = json.Unmarshal([]byte(r.WarningsJSON), &warnings)
	}
	budgetMsg := ""
	if cov != nil {
		budgetMsg = cov.BudgetNotice
	}
	var warnHTML strings.Builder
	for _, w := range warnings {
		if unreviewed > 0 && budgetMsg != "" && jsonWarnMessage(w) == budgetMsg {
			continue
		}
		warnHTML.WriteString(`<div style="margin:8px 0 0;font:12px/1.6 ui-monospace,Menlo,Consolas,monospace;color:#8a6a2f;background:#fdf7ea;border-left:3px solid #e0b95c;padding:7px 11px;white-space:pre-wrap">warn: ` + escH(warnOne(w)) + `</div>`)
	}
	covHTML := ""
	if unreviewed > 0 {
		denom := covSel
		if denom == 0 {
			denom = r.FilesReviewed
		}
		covHTML = fmt.Sprintf(`<tr><td style="padding:12px 20px 0"><div style="font:12px/1.7 ui-monospace,Menlo,Consolas,monospace;color:#9a4a1c;background:#fdf0e6;border-left:3px solid #c8682f;padding:8px 11px;white-space:pre-wrap">本次只评审了 %d/%d 个文件,另有 %d 个未评审（%s）。<br>下面的意见<strong>只覆盖已评部分</strong>,未评审的文件没有被检查过。`,
			covDone, denom, unreviewed, escH(covWhy))
		if budgetMsg != "" {
			covHTML += "<br>" + escH(budgetMsg)
		}
		if len(notReviewed) > 0 {
			covHTML += fmt.Sprintf("<br>未评审（前 %d 个）: %s", len(notReviewed), escH(strings.Join(notReviewed, ", ")))
		}
		covHTML += `</div></td></tr>`
	}
	var reviewed []string
	if strings.TrimSpace(r.FilesJSON) != "" {
		_ = json.Unmarshal([]byte(r.FilesJSON), &reviewed)
	}
	hasCompleted := cov != nil && len(cov.CompletedPaths) > 0
	footList := reviewed
	footTitle := fmt.Sprintf("reviewed files (%d)", len(footList))
	if unreviewed > 0 {
		if hasCompleted {
			footList = cov.CompletedPaths
			footTitle = fmt.Sprintf("已评审文件 (%d)", len(footList))
		} else {
			footTitle = fmt.Sprintf("本次选取的文件 (%d)（引擎未给出已评清单）", len(footList))
		}
	}
	var tools map[string]any
	if strings.TrimSpace(r.ToolCallsJSON) != "" {
		_ = json.Unmarshal([]byte(r.ToolCallsJSON), &tools)
	}
	toolsText := ""
	if tools != nil {
		total := anyInt(tools["total"])
		toolsText = fmt.Sprintf("共 %d 次", total)
		if by, ok := tools["byTool"].(map[string]any); ok && len(by) > 0 {
			keys := make([]string, 0, len(by))
			for k, v := range by {
				keys = append(keys, fmt.Sprintf("%s %d", crToolZH(k), anyInt(v)))
			}
			toolsText += "（" + strings.Join(keys, " · ") + "）"
		}
		if f := anyInt(tools["failure"]); f > 0 {
			toolsText += fmt.Sprintf(" · 失败 %d", f)
		}
	}
	statusLabel := StatusLabels[r.Status]
	if statusLabel == "" {
		statusLabel = string(r.Status)
	}
	triggerLabel := TriggerLabels[r.Trigger]
	if triggerLabel == "" {
		triggerLabel = r.Trigger
		if triggerLabel == "" {
			triggerLabel = "—"
		}
	}
	cursorHint := ""
	if !r.CursorAdvanced {
		if rangeSrc == "manual" {
			cursorHint = "（手动补评，不推进游标）"
		} else {
			cursorHint = "（游标未推进，下次会重评同一区间）"
		}
	}
	filesLine := ""
	if unreviewed > 0 {
		filesLine = fmt.Sprintf("选取 %d 个 / 完成 %d 个 · %d 个未评审（%s） · %d comments", r.FilesReviewed, covDone, unreviewed, covWhy, r.CommentsCount)
	} else {
		filesLine = fmt.Sprintf("%d reviewed / %d comments", r.FilesReviewed, r.CommentsCount)
	}
	if r.DroppedCount > 0 {
		filesLine += fmt.Sprintf("（另有 %d 条因缺少推理依据被丢弃）", r.DroppedCount)
	}

	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>代码评审报告 · ` + escH(repoName) + ` #` + escH(strconv.FormatInt(r.ID, 10)) + `</title></head>
<body style="margin:0;padding:24px 12px;background:#e9e9e5">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"><tr><td align="center">
<table role="presentation" width="720" cellpadding="0" cellspacing="0" border="0" style="width:720px;max-width:720px;background:#ffffff;border:1px solid #dcdcd6;border-radius:6px;overflow:hidden">
  <tr><td style="background:#1b1f1d;padding:16px 20px">
    <div style="font:600 13px/1.5 ui-monospace,Menlo,Consolas,monospace;color:#e8f0ea">[代码评审] <span style="color:#8fd0a8">` + escH(repoName) + `</span> #` + escH(strconv.FormatInt(r.ID, 10)) + ` · ` + strconv.Itoa(len(comments)) + ` findings</div>
    <div style="font:11.5px/1.7 ui-monospace,Menlo,Consolas,monospace;color:#8b9a91;margin-top:2px">$ ` + escH(dash(r.Branch)) + ` ` + rangeText + ` · ` + escH(bjTime(r.CreatedAt)) + ` 北京时间</div>
  </td></tr>
  <tr><td style="padding:14px 20px 0">
    <div style="font:12px/1.95 ui-monospace,Menlo,Consolas,monospace;color:#4b5563">
      ` + kvHTML("status : ", triggerLabel+" / "+statusLabel+cursorHint) + `<br>
`)
	if rangeSrc != "cursor" {
		b.WriteString(`      ` + kvHTML("range  : ", rangeTag) + `<br>
`)
	}
	if commitsTotal > 0 {
		ct := fmt.Sprintf("%d 个", commitsTotal)
		if len(commits) < commitsTotal {
			ct += fmt.Sprintf("（清单列最近 %d 条）", len(commits))
		}
		b.WriteString(`      ` + kvHTML("commits: ", ct) + `<br>
`)
	}
	b.WriteString(`      ` + kvHTML("files  : ", filesLine) + `<br>
`)
	if toolsText != "" {
		b.WriteString(`      ` + kvHTML("tools  : ", toolsText) + `<br>
`)
	}
	if r.AuthorName != "" || r.AuthorEmail != "" {
		author := dash(r.AuthorName)
		if r.AuthorEmail != "" {
			author += " <" + r.AuthorEmail + ">"
		}
		b.WriteString(`      ` + kvHTML("author : ", author) + `<br>
`)
	}
	model := dash(r.OCRModel)
	if r.OCRProvider != "" {
		model += " (" + r.OCRProvider + ")"
	}
	b.WriteString(`      ` + kvHTML("model  : ", model) + `<br>
`)
	standard := "—（此记录早于统一标准）"
	if r.StandardVer != "" {
		standard = "v" + r.StandardVer + "（统一评审标准，改动走代码发版）"
	}
	b.WriteString(`      ` + kvHTML("standard: ", standard) + `<br>
`)
	b.WriteString(`      ` + kvHTML("tokens : ", fmt.Sprintf("%d in / %d out（OCR 自报） · %d req / %d in / %d out（网关实证）",
		r.InputTokens, r.OutputTokens, r.AttributedRequests, r.AttributedInput, r.AttributedOutput)) + `<br>
`)
	elapsed := "—"
	if r.ElapsedMs != nil {
		elapsed = fmt.Sprintf("%ds", (*r.ElapsedMs+500)/1000)
	}
	b.WriteString(`      ` + kvHTML("elapsed: ", elapsed) + `
    </div>
  </td></tr>
`)
	if r.Error != "" {
		b.WriteString(`  <tr><td style="padding:10px 20px 0"><div style="font:12px/1.6 ui-monospace,Menlo,Consolas,monospace;color:#9b3b30;background:#fdf3f2;border-left:3px solid #e0a49c;padding:7px 11px;white-space:pre-wrap">error: ` + escH(r.Error) + `</div></td></tr>
`)
	}
	if r.Note != "" {
		b.WriteString(`  <tr><td style="padding:10px 20px 0"><div style="font:12px/1.6 ui-monospace,Menlo,Consolas,monospace;color:#4b5563;background:#f8f8f5;border-left:3px solid #d8d8d2;padding:7px 11px;white-space:pre-wrap">note: ` + escH(r.Note) + `</div></td></tr>
`)
	}
	if warnHTML.Len() > 0 {
		b.WriteString(`  <tr><td style="padding:2px 20px 0">` + warnHTML.String() + `</td></tr>
`)
	}
	if covHTML != "" {
		b.WriteString(`  ` + covHTML + "\n")
	}
	b.WriteString(`  <tr><td style="padding:16px 20px 0">
    <div style="font:600 13px/1.5 -apple-system,'PingFang SC','Microsoft YaHei',sans-serif;color:#16281f">评审意见（按文件）</div>
  </td></tr>
  <tr><td style="padding:0 20px">`)
	if len(paths) == 0 {
		if unreviewed > 0 {
			b.WriteString(fmt.Sprintf(`<div style="margin:12px 0;padding:16px;border:1px dashed #e0b07c;border-radius:5px;font:12.5px/1.7 ui-monospace,Menlo,Consolas,monospace;color:#9a4a1c;text-align:center">已评审的 %d 个文件没有提出意见。<br><span style="color:#b07a4a">另有 %d 个文件未评审（%s），它们没有被检查过 —— 这不等于「没有问题」。</span></div>`,
				covDone, unreviewed, escH(covWhy)))
		} else {
			b.WriteString(`<div style="margin:12px 0;padding:16px;border:1px dashed #dcdcd6;border-radius:5px;font:12.5px/1.7 ui-monospace,Menlo,Consolas,monospace;color:#6b7280;text-align:center">本次评审没有提出意见。</div>`)
		}
	}
	for _, p := range paths {
		list := grouped[p]
		b.WriteString(`
  <div style="margin:16px 0 0">
    <div style="font:600 12.5px/1.6 ui-monospace,Menlo,Consolas,monospace;color:#111827;background:#f4f4f1;border:1px solid #e6e6e2;border-bottom:0;border-radius:5px 5px 0 0;padding:6px 12px">▌ ` + escH(p) + ` <span style="color:#9ca3af;font-weight:400">(` + strconv.Itoa(len(list)) + `)</span></div>
    <div style="border:1px solid #e6e6e2;border-radius:0 0 5px 5px;background:#ffffff">`)
		for _, c := range list {
			b.WriteString(`
      <div style="padding:11px 12px;border-bottom:1px solid #f1f1ee">
        <div style="font:11px/1.6 ui-monospace,Menlo,Consolas,monospace;color:#8a8a85">`)
			b.WriteString(lineTag(c))
			b.WriteString(`</div>
        <div style="font:13.5px/1.6 -apple-system,'PingFang SC','Microsoft YaHei',sans-serif;color:#1f2937;margin-top:3px;white-space:pre-wrap">` + escH(c.Content) + `</div>`)
			if c.ExistingCode != "" || c.SuggestionCode != "" {
				b.WriteString(`
        <div style="margin-top:7px;border:1px solid #e6e6e2;border-radius:5px;overflow:hidden;font:11.5px/1.65 ui-monospace,Menlo,Consolas,monospace">`)
				for _, l := range strings.Split(c.ExistingCode, "\n") {
					if c.ExistingCode == "" {
						break
					}
					b.WriteString(`<div style="padding:0 10px;background:#fdf3f2;color:#9b3b30;white-space:pre-wrap">- ` + escH(l) + `</div>`)
				}
				for _, l := range strings.Split(c.SuggestionCode, "\n") {
					if c.SuggestionCode == "" {
						break
					}
					b.WriteString(`<div style="padding:0 10px;background:#f1f8f3;color:#1f6b45;white-space:pre-wrap">+ ` + escH(l) + `</div>`)
				}
				b.WriteString(`</div>`)
			}
			if c.Thinking != "" {
				b.WriteString(`
        <details style="margin-top:8px"><summary style="cursor:pointer;font:11.5px/1.6 ui-monospace,Menlo,Consolas,monospace;color:#6b7280">推理过程</summary><div style="margin-top:4px;padding:8px 10px;background:#f8f8f5;border:1px dashed #e0e0da;border-radius:4px;font:12px/1.65 -apple-system,'PingFang SC','Microsoft YaHei',sans-serif;color:#4b5563;white-space:pre-wrap">` + escH(c.Thinking) + `</div></details>`)
			}
			if c.Dismissed {
				b.WriteString(`
        <div style="margin-top:8px;padding:7px 11px;background:#f6f7f4;border-left:3px solid #b9bfb6;border-radius:0 4px 4px 0;font:12px/1.6 -apple-system,'PingFang SC','Microsoft YaHei',sans-serif;color:#5c6b62">已标记不处理：` + escH(c.DismissReason))
				if c.DismissedBy != "" {
					b.WriteString(`　—　` + escH(c.DismissedBy))
				}
				if c.DismissedAt != "" {
					b.WriteString(" " + escH(bjTime(c.DismissedAt)))
				}
				b.WriteString(`</div>`)
			}
			b.WriteString(`
      </div>`)
		}
		b.WriteString(`
    </div>
  </div>`)
	}
	b.WriteString(`</td></tr>
  <tr><td style="padding:16px 20px 0">
    <div style="font:11.5px/1.85 ui-monospace,Menlo,Consolas,monospace;color:#6b7280;border-top:1px dashed #dcdcd6;padding-top:10px">` + escH(footTitle) + `:<br>`)
	if len(footList) > 0 {
		for i, f := range footList {
			if i > 0 {
				b.WriteString("<br>")
			}
			b.WriteString("&nbsp;&nbsp;" + escH(f))
		}
	} else {
		b.WriteString("&nbsp;&nbsp;范围里没有可评审的改动")
		if r.Status == StatusSkipped {
			b.WriteString("（通常是自上次评审以来没有新提交）")
		}
	}
	b.WriteString(`</div>
  </td></tr>`)
	if len(commits) > 0 {
		b.WriteString(`
  <tr><td style="padding:14px 20px 0">
    <div style="font:11.5px/1.85 ui-monospace,Menlo,Consolas,monospace;color:#6b7280;border-top:1px dashed #dcdcd6;padding-top:10px">covered commits (` + strconv.Itoa(commitsTotal) + `):<br>`)
		for i, c := range commits {
			if i > 0 {
				b.WriteString("<br>")
			}
			b.WriteString("&nbsp;&nbsp;" + escH(sliceChars(c.SHA, 10)) + " " + escH(c.Subject) +
				` <span style="color:#b0b0aa">` + escH(dash(c.Author)) + " " + escH(bjTime(c.At)) + `</span>`)
		}
		b.WriteString(`</div>
  </td></tr>`)
	}
	b.WriteString(`
  <tr><td style="padding:14px 20px 20px;font:11px/1.7 ui-monospace,Menlo,Consolas,monospace;color:#9ca3af">-- generated by token-monitor · 意见为模型产出，需人工判断后采纳</td></tr>
</table>
</td></tr></table></body></html>`)
	return b.String()
}

func lineTag(c Comment) string {
	if c.StartLine != nil && *c.StartLine != 0 {
		tag := "@@ L" + escH(strconv.FormatInt(*c.StartLine, 10))
		if c.EndLine != nil && *c.EndLine != *c.StartLine {
			tag += "-" + escH(strconv.FormatInt(*c.EndLine, 10))
		}
		return tag + " @@"
	}
	return "@@ 文件级 @@"
}

func htmlCoverWhy(cov *Coverage) string {
	if cov == nil || len(cov.ByClass) == 0 {
		return "原因未标注"
	}
	type entry struct {
		k string
		n int
	}
	var list []entry
	for k, n := range cov.ByClass {
		if n > 0 {
			list = append(list, entry{k, n})
		}
	}
	if len(list) == 0 {
		return "原因未标注"
	}
	parts := make([]string, 0, len(list))
	for _, e := range list {
		label := e.k
		if e.k == "budget" {
			label = "超出单次 token 预算"
		}
		parts = append(parts, fmt.Sprintf("%d 个%s", e.n, label))
	}
	return strings.Join(parts, " / ")
}

func warnOne(raw json.RawMessage) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	m, _ := v.(map[string]any)
	msg := strings.TrimSpace(anyString(m["message"]))
	if msg == "" {
		msg = "（引擎未给出说明）"
	}
	f := strings.TrimSpace(anyString(m["file"]))
	if len([]rune(f)) > 200 {
		f = string([]rune(f)[:200]) + "…"
	}
	if f != "" {
		msg += " [" + f + "]"
	}
	return msg
}

func jsonWarnMessage(raw json.RawMessage) string {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	return strings.TrimSpace(anyString(m["message"]))
}

func crToolZH(k string) string {
	if v, ok := map[string]string{
		"code_search": "代码检索", "file_read": "读文件", "file_write": "写文件",
		"shell": "执行命令", "grep": "检索", "glob": "匹配文件",
	}[k]; ok {
		return v
	}
	return k
}

func kvHTML(k, v string) string {
	return `<span style="color:#9ca3af">` + escH(k) + `</span>` + escH(v)
}

func dash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// escH escapes all five HTML-significant characters.
func escH(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, `"`, "&quot;")
	return strings.ReplaceAll(s, "'", "&#39;")
}

// bjTime renders an ISO timestamp as Beijing "YYYY-MM-DD HH:MM:SS".
func bjTime(iso string) string {
	iso = strings.TrimSpace(iso)
	if iso == "" {
		return "—"
	}
	t, err := time.Parse(time.RFC3339Nano, iso)
	if err != nil {
		return iso
	}
	return t.UTC().Add(8 * time.Hour).Format("2006-01-02 15:04:05")
}

func anyInt(v any) int {
	if n, ok := asNumber(v); ok {
		return int(n)
	}
	return 0
}

func anyString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return asString(v)
}
