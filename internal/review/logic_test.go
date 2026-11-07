package review

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func int64Ptr(v int64) *int64 { return &v }

func TestStatusSemantics(t *testing.T) {
	for _, st := range []Status{StatusSuccess, StatusWarnings, StatusErrors, StatusPartial, StatusSkipped} {
		if !IsTerminalOK(st) {
			t.Fatalf("%s should advance the cursor", st)
		}
	}
	for _, st := range []Status{StatusFailed, StatusTimeout, StatusCanceled, StatusQueued, StatusRunning} {
		if IsTerminalOK(st) {
			t.Fatalf("%s must not advance the cursor", st)
		}
	}
	for _, st := range []Status{StatusFailed, StatusTimeout, StatusCanceled} {
		if MemberVisible(st) {
			t.Fatalf("%s must be hidden from the member view", st)
		}
	}
	if MemberVisible(StatusPartial) == false || MemberVisible(StatusSuccess) == false {
		t.Fatalf("terminal OK statuses must be member visible")
	}
	if got := MapEngineStatus("complete"); got != StatusSuccess {
		t.Fatalf("complete -> %s", got)
	}
	if got := MapEngineStatus("whatever-new-engine"); got != StatusErrors {
		t.Fatalf("unknown status -> %s, want completed_with_errors", got)
	}
	if StatusLabel(StatusPartial) != "部分完成" || TriggerLabels[TriggerWebhook] != "推送" {
		t.Fatalf("labels changed")
	}
}

func TestParseReportFidelity(t *testing.T) {
	thinking := strings.Repeat("取证", 45) // 90 chars > 80
	rawMap := map[string]any{
		"status": "complete",
		"summary": map[string]any{
			"input_tokens": 1000, "output_tokens": 200, "cache_read_tokens": 50,
			"cache_write_tokens": 10, "total_tokens": 1260, "elapsed": "1m 30s",
			"files_reviewed": 5, "budget_exceeded": true,
		},
		"llm":        map[string]any{"provider": "anthropic", "model": "claude-x"},
		"session_id": "session-abc",
		"message":    "done",
		"comments": []any{
			map[string]any{"path": "a.go", "start_line": 3, "end_line": 5, "content": "issue", "thinking": thinking},
			map[string]any{"path": "b.go", "content": "short", "thinking": "too short"},
		},
		"groups": []any{
			map[string]any{"files": []any{"a.go", "a.go"}},
			map[string]any{"label": "b.go"},
		},
		"tool_calls": map[string]any{
			"total": 4, "by_tool": map[string]any{"shell": 3, "grep": 1, "zero": 0}, "failure": 1,
		},
		"warnings": []any{map[string]any{"type": "token_budget_reached", "message": "budget exhausted"}},
		"manifest": map[string]any{
			"terminal_state": "partial",
			"execution":      map[string]any{"ocr_version": "1.12.3"},
			"coverage": map[string]any{
				"selected":  []any{map[string]any{"path": "a.go"}, map[string]any{"path": "b.go"}, map[string]any{"path": "z.go"}},
				"completed": []any{map[string]any{"path": "a.go"}, map[string]any{"path": "b.go"}},
				"reused":    []any{},
				"failed":    []any{map[string]any{"path": "z.go", "classification": "budget", "reason": "over budget"}},
				"waived":    []any{},
			},
		},
	}
	rawBytes, err := json.Marshal(rawMap)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rep, err := ParseReport(rawBytes)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if rep.Status != StatusSuccess {
		t.Fatalf("status = %s", rep.Status)
	}
	if rep.Summary.InputTokens != 1000 || rep.Summary.OutputTokens != 200 ||
		rep.Summary.CacheReadTokens != 50 || rep.Summary.CacheWriteTokens != 10 ||
		rep.Summary.TotalTokens != 1260 || rep.Summary.FilesReviewed != 5 ||
		rep.Summary.Elapsed != "1m 30s" || !rep.Summary.BudgetExceeded {
		t.Fatalf("summary = %+v", rep.Summary)
	}
	if len(rep.Comments) != 1 || rep.DroppedComments != 1 || rep.FilterSkipped {
		t.Fatalf("comments=%d dropped=%d filterSkipped=%v", len(rep.Comments), rep.DroppedComments, rep.FilterSkipped)
	}
	if rep.Comments[0].Path != "a.go" || rep.Comments[0].StartLine == nil || *rep.Comments[0].StartLine != 3 {
		t.Fatalf("comment = %+v", rep.Comments[0])
	}
	if len(rep.Files) != 2 || rep.Files[0] != "a.go" || rep.Files[1] != "b.go" {
		t.Fatalf("files = %v", rep.Files)
	}
	if rep.ToolCalls == nil || rep.ToolCalls.Total != 4 || rep.ToolCalls.ByTool["shell"] != 3 ||
		rep.ToolCalls.ByTool["grep"] != 1 || len(rep.ToolCalls.ByTool) != 2 || rep.ToolCalls.Failure != 1 {
		t.Fatalf("tool calls = %+v", rep.ToolCalls)
	}
	cov := rep.Coverage
	if cov == nil {
		t.Fatalf("coverage is nil")
	}
	if cov.Selected != 3 || cov.Completed != 2 || cov.Failed != 1 || cov.Reused != 0 || cov.Waived != 0 {
		t.Fatalf("coverage counts = %+v", cov)
	}
	if cov.ByClass["budget"] != 1 || !cov.BudgetExceeded || cov.TerminalState != "partial" ||
		cov.OCRVersion != "1.12.3" || cov.EngineMessage != "done" || cov.BudgetNotice != "budget exhausted" {
		t.Fatalf("coverage meta = %+v", cov)
	}
	if len(cov.Sample) != 1 || cov.Sample[0].Path != "z.go" || cov.Sample[0].Classification != "budget" {
		t.Fatalf("coverage sample = %+v", cov.Sample)
	}
	if len(cov.CompletedPaths) != 2 {
		t.Fatalf("completed paths = %v", cov.CompletedPaths)
	}
	if len(rep.Warnings) != 1 || !IsBudgetWarning(rep.Warnings[0]) || WarnText(rep.Warnings[0]) != "budget exhausted" {
		t.Fatalf("warnings = %s", rep.Warnings[0])
	}
	if rep.SessionID != "session-abc" || rep.Message != "done" || rep.LLM.Model != "claude-x" || rep.LLM.Provider != "anthropic" {
		t.Fatalf("meta = %+v %q %q", rep.LLM, rep.SessionID, rep.Message)
	}
}

func TestParseReportThinkingValve(t *testing.T) {
	// All comments lack thinking (old engine): the valve must keep them.
	rawBytes, _ := json.Marshal(map[string]any{
		"status": "weird-status",
		"comments": []any{
			map[string]any{"path": "a.go", "content": "one", "thinking": ""},
			map[string]any{"path": "b.go", "content": "two", "thinking": "short"},
		},
	})
	rep, err := ParseReport(rawBytes)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if rep.Status != StatusErrors {
		t.Fatalf("unknown status -> %s", rep.Status)
	}
	if !rep.FilterSkipped || len(rep.Comments) != 2 || rep.DroppedComments != 0 {
		t.Fatalf("valve = skipped:%v comments:%d dropped:%d", rep.FilterSkipped, len(rep.Comments), rep.DroppedComments)
	}

	// A single comment without thinking is dropped, no valve.
	rawBytes, _ = json.Marshal(map[string]any{
		"status":   "complete",
		"comments": []any{map[string]any{"path": "a.go", "content": "one", "thinking": ""}},
	})
	rep, err = ParseReport(rawBytes)
	if err != nil {
		t.Fatalf("ParseReport: %v", err)
	}
	if len(rep.Comments) != 0 || rep.DroppedComments != 1 || rep.FilterSkipped {
		t.Fatalf("single drop = %+v", rep)
	}
}

func TestParseReportCoverageNeverFabricated(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		nilc bool
	}{
		{"no manifest", `{"status":"complete"}`, true},
		{"empty manifest", `{"status":"complete","manifest":{}}`, true},
		{"no coverage", `{"status":"complete","manifest":{"terminal_state":"complete"}}`, true},
		{"coverage not arrays", `{"status":"complete","manifest":{"coverage":{"selected":"x","completed":1}}}`, true},
		{"one array is enough", `{"status":"complete","manifest":{"coverage":{"completed":[]}}}`, false},
	}
	for _, tc := range cases {
		rep, err := ParseReport([]byte(tc.raw))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if (rep.Coverage == nil) != tc.nilc {
			t.Fatalf("%s: coverage nil = %v, want %v (%+v)", tc.name, rep.Coverage == nil, tc.nilc, rep.Coverage)
		}
	}
}

func TestShouldAdvanceCursor(t *testing.T) {
	for _, st := range []Status{StatusSuccess, StatusWarnings, StatusErrors, StatusPartial, StatusSkipped} {
		if !shouldAdvanceCursor(false, st) {
			t.Fatalf("%s should advance", st)
		}
		if shouldAdvanceCursor(true, st) {
			t.Fatalf("manual run advanced cursor on %s", st)
		}
	}
	for _, st := range []Status{StatusFailed, StatusTimeout, StatusCanceled} {
		if shouldAdvanceCursor(false, st) {
			t.Fatalf("%s must not advance", st)
		}
	}
}

func TestReviewNote(t *testing.T) {
	if got := reviewNote(&Report{Status: StatusSkipped}, "abc1234", "abc1234", "range", false); got != "自上次评审以来没有新提交(范围为空),本次无需评审" {
		t.Fatalf("empty range note = %q", got)
	}
	if got := reviewNote(&Report{Status: StatusSkipped}, "aaa1111", "bbb2222", "range", false); got != "没有可评审的改动(引擎未选中任何条目)" {
		t.Fatalf("skipped note = %q", got)
	}
	if got := reviewNote(&Report{Status: StatusFailed, Message: "boom"}, "", "", "range", false); got != "boom" {
		t.Fatalf("failed note = %q", got)
	}

	rep := &Report{
		Status:   StatusPartial,
		Summary:  Summary{FilesReviewed: 5},
		Comments: []OCRComment{{Path: "a"}, {Path: "b"}},
		Coverage: &Coverage{Failed: 1, Completed: 4, ByClass: map[string]int{"budget": 1}},
		AutoResume: &AutoResume{
			Rounds: 1, Reused: 2, Stopped: "cap",
		},
	}
	got := reviewNote(rep, "aaa1111", "bbb2222", "range", false)
	wantParts := []string{
		"增量评审只完成了一部分:选取 5 个文件,评了 4 个,1 个未评审(超出单次 token 预算)",
		"已评的 4 个提出 2 条意见",
		";自动续评 1 轮(复用 2 项已评结果,已达续评轮数上限)",
	}
	for _, p := range wantParts {
		if !strings.Contains(got, p) {
			t.Fatalf("note %q missing %q", got, p)
		}
	}

	// manual scope, no findings, no coverage.
	if got := reviewNote(&Report{Status: StatusSuccess}, "", "", "range", true); got != "补评评审完成:选取 0 个文件,未发现问题" {
		t.Fatalf("manual clean note = %q", got)
	}
	// dropped comments + valve note.
	rep2 := &Report{Status: StatusSuccess, Comments: []OCRComment{{Path: "a"}}, DroppedComments: 3, FilterSkipped: true}
	got = reviewNote(rep2, "", "", "single", false)
	if !strings.Contains(got, "单提交评审完成") ||
		!strings.Contains(got, "(另有 3 条因缺少取证推理被丢弃)") ||
		!strings.Contains(got, "(本轮意见均缺少推理字段,已跳过该过滤)") {
		t.Fatalf("drop/valve note = %q", got)
	}
}

func TestAutoResumeNote(t *testing.T) {
	if got := autoResumeNote(nil); got != "" {
		t.Fatalf("nil = %q", got)
	}
	if got := autoResumeNote(&AutoResume{Stopped: "cap"}); got != ";未自动续评(已达续评轮数上限)" {
		t.Fatalf("not resumed = %q", got)
	}
	if got := autoResumeNote(&AutoResume{Rounds: 2, Reused: 3, Stopped: "noprogress"}); got != ";自动续评 2 轮(复用 3 项已评结果,续评没有带来新增进展,已停止)" {
		t.Fatalf("resumed = %q", got)
	}
	if got := autoResumeNote(&AutoResume{Rounds: 1}); got != ";自动续评 1 轮(复用 0 项已评结果)" {
		t.Fatalf("plain resumed = %q", got)
	}
}

func TestParseElapsedAndFmtElapsed(t *testing.T) {
	cases := map[string]int64{"12s": 12000, "1m30s": 90000, "90": 90000, "0.5s": 500}
	for in, want := range cases {
		got := parseElapsed(in)
		if got == nil || *got != want {
			t.Fatalf("parseElapsed(%q) = %v, want %d", in, got, want)
		}
	}
	for _, in := range []string{"", "abc", "1x", "1m 30s"} {
		if got := parseElapsed(in); got != nil {
			t.Fatalf("parseElapsed(%q) = %v, want nil", in, got)
		}
	}
	if fmtElapsed(5*time.Second) != "5s" || fmtElapsed(90*time.Second) != "1m30s" {
		t.Fatalf("fmtElapsed = %q / %q", fmtElapsed(5*time.Second), fmtElapsed(90*time.Second))
	}
}

func TestIsScheduleDue(t *testing.T) {
	now := time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC) // Beijing 2026-11-07 20:00
	if got := isScheduleDue(Schedule{Mode: "off"}, "", now); got != "" {
		t.Fatalf("off = %q", got)
	}
	last7h := now.Add(-7 * time.Hour).Format(time.RFC3339Nano)
	last5h := now.Add(-5 * time.Hour).Format(time.RFC3339Nano)
	if got := isScheduleDue(Schedule{Mode: "interval", IntervalHours: 6}, last7h, now); got != "interval" {
		t.Fatalf("interval due = %q", got)
	}
	if got := isScheduleDue(Schedule{Mode: "interval", IntervalHours: 6}, last5h, now); got != "" {
		t.Fatalf("interval not due = %q", got)
	}
	// daily: last run yesterday Beijing time is due.
	yesterday := now.Add(-24 * time.Hour).Format(time.RFC3339Nano)
	if got := isScheduleDue(Schedule{Mode: "daily", At: "03:00"}, yesterday, now); got != "daily" {
		t.Fatalf("daily due = %q", got)
	}
	// Already ran today (Beijing 04:00) → not due.
	today0400 := time.Date(2026, 11, 6, 20, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	if got := isScheduleDue(Schedule{Mode: "daily", At: "03:00"}, today0400, now); got != "" {
		t.Fatalf("daily already ran = %q", got)
	}
	// Weekday filter: Saturday (wd=6) not in [1,2] → not due.
	if got := isScheduleDue(Schedule{Mode: "daily", At: "03:00", Weekdays: []int{1, 2}}, yesterday, now); got != "" {
		t.Fatalf("weekday filter = %q", got)
	}
}

func TestCapHelpers(t *testing.T) {
	if got := capCommitsJSON(nil); got != "" {
		t.Fatalf("empty commits = %q", got)
	}
	list := make([]CommitBrief, 0, 210)
	for i := 0; i < 210; i++ {
		list = append(list, CommitBrief{SHA: strings.Repeat("a", 40), Subject: "s"})
	}
	var out []CommitBrief
	if err := json.Unmarshal([]byte(capCommitsJSON(list)), &out); err != nil {
		t.Fatalf("unmarshal commits: %v", err)
	}
	if len(out) != 200 {
		t.Fatalf("capped commits = %d, want 200", len(out))
	}

	var files []string
	for i := 0; i < 600; i++ {
		files = append(files, "a/file.go")
	}
	if err := json.Unmarshal([]byte(capJSONList(files, 500, 32768)), &files); err != nil {
		t.Fatalf("unmarshal files: %v", err)
	}
	// 500 * ~15 chars fits under 32768; the count cap applies.
	if len(files) != 500 {
		t.Fatalf("capped files = %d, want 500", len(files))
	}

	if got := capJSONList([]string{"x"}, 10, 2); got != "" {
		t.Fatalf("byte cap = %q, want empty", got)
	}

	tc := &ToolCalls{Total: 9, Failure: 1, ByTool: map[string]int{"shell": 9}}
	js := toolCallsJSON(tc)
	if !strings.Contains(js, `"total":9`) {
		t.Fatalf("toolCallsJSON = %s", js)
	}
	// Oversized byTool is degraded to the summary form.
	big := &ToolCalls{Total: 100, Failure: 2, ByTool: map[string]int{}}
	for i := 0; i < 300; i++ {
		big.ByTool[strings.Repeat("k", 20)+string(rune('a'+i%26))+string(rune('a'+i/26))] = i + 1
	}
	js = toolCallsJSON(big)
	if !strings.Contains(js, `"truncated":1`) || strings.Contains(js, `"byTool"`) {
		t.Fatalf("oversized toolCallsJSON = %s", js)
	}
}

func TestComposeBackground(t *testing.T) {
	repo := Repo{Overrides: Overrides{Background: "repo bg"}}
	cfg := Config{Background: "global bg"}
	if got := composeBackground(repo, cfg); got != "global bg\n\nrepo bg" {
		t.Fatalf("compose = %q", got)
	}
	if got := composeBackground(Repo{}, Config{}); got != "" {
		t.Fatalf("empty compose = %q", got)
	}
}

func TestBuildReportHTML(t *testing.T) {
	run := &Run{
		ID: 7, RepoName: "repo<1>", Branch: "main", Trigger: TriggerAPI, Status: StatusPartial,
		RangeMode: "range", RangeSource: "cursor", FromCommit: "aaaa1111", ToCommit: "bbbb2222",
		FilesReviewed: 3, CommentsCount: 1, Unreviewed: 1, CursorAdvanced: false,
		Note: "增量评审只完成了一部分", StandardVer: "abc123", OCRModel: "claude-x",
		OCRProvider: "anthropic", InputTokens: 10, OutputTokens: 2, ElapsedMs: int64Ptr(12000),
		CreatedAt:    "2026-11-07T05:00:00.000Z",
		FilesJSON:    `["a.go","b.go","c.go"]`,
		WarningsJSON: `[{"type":"token_budget_reached","message":"budget exhausted"}]`,
		CommitsJSON:  `[{"sha":"bbbb2222cccc3333","subject":"fix: thing","author":"dev","at":"2026-11-07T04:00:00.000Z"}]`,
		CoverageJSON: `{"selected":3,"completed":2,"failed":1,"byClass":{"budget":1},"budgetExceeded":true,"budgetNotice":"budget exceeded the cap"}`,
	}
	comments := []Comment{{
		Path: "a.go", Content: "bad <script>alert(1)</script>", ExistingCode: "old line",
		SuggestionCode: "new line", Thinking: "because reasons", StartLine: int64Ptr(3), EndLine: int64Ptr(5),
		Dismissed: true, DismissReason: "误报", DismissedBy: "admin", DismissedAt: "2026-11-07T06:00:00.000Z",
	}}
	cov := &Coverage{
		Selected: 3, Completed: 2, Failed: 1,
		ByClass:      map[string]int{"budget": 1},
		Sample:       []CoverageSample{{Path: "c.go", Classification: "budget"}},
		BudgetNotice: "budget exceeded the cap",
	}
	html := BuildReportHTML(run, comments, &Repo{Name: "repo<1>"}, cov)
	for _, want := range []string{
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"评审意见（按文件）",
		"本次只评审了 2/3 个文件,另有 1 个未评审",
		"只覆盖已评部分",
		"未评审（前 1 个）",
		"@@ L3-5 @@",
		"推理过程",
		"已标记不处理",
		"covered commits",
		"游标未推进，下次会重评同一区间",
		"generated by token-monitor",
		"-- generated",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("report html missing %q", want)
		}
	}
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Fatalf("report html contains unescaped script")
	}
	if strings.Contains(html, "手动补评，不推进游标") {
		t.Fatalf("manual cursor hint on non-manual run")
	}
}
