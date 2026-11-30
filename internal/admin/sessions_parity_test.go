package admin

// sessions_parity_test.go —— /api/sessions 旧版口径（lib/sessions.mjs）的契约。
//
// 覆盖：跨 profile 折叠、12 位桩 key 认领、自动化判定、分档、项目归属、
// 工具失败率/净产出、真人/自动化拆分、totals/attributed/unattributed、
// 用户下钻与时间范围。

import (
	"net/http"
	"net/url"
	"testing"

	"cc-team-go/internal/config"
)

const (
	parityFullKey = "jx-alpha-1234567890"
	parityStubKey = "jx-alpha-123"
	parityBotKey  = "jx-review-bot"
)

func seedParityFixture(t *testing.T, env *testEnv) {
	t.Helper()
	// 完整 key 必须出现在配置里，历史 12 位桩才能被认领回完整 key
	// （旧版 knownUserKeys 同样只认配置里的用户）。
	if err := env.cfg.Update(t.Context(), func(c *config.Config) error {
		c.Users[parityFullKey] = &config.User{Username: "Alpha"}
		return nil
	}); err != nil {
		t.Fatalf("register parity user: %v", err)
	}
	// s1：同一会话跨两个 profile，其中一个 profile 用历史 12 位桩 key。
	miscSeedSession(t, env, "glm", parityFullKey, "s1", "2026-11-05", "claude-cli",
		"2026-11-05T01:00:00.000Z", "2026-11-05T02:00:00.000Z", 3000, 500, 4, 100, 6000)
	miscSeedSession(t, env, "kimi", parityStubKey, "s1", "2026-11-06", "codex_cli_rs",
		"2026-11-06T01:00:00.000Z", "2026-11-06T03:00:00.000Z", 1000, 100, 2, 0, 1000)
	// s2：客户端是 code review 机器人 → 自动化；只有 1 轮 → 碎片。
	miscSeedSession(t, env, "glm", parityFullKey, "s2", "2026-11-06", "Open-Code-Review",
		"2026-11-06T01:00:00.000Z", "2026-11-06T01:00:00.000Z", 100, 10, 1, 0, 0)
	// s3：key 前缀 jx-review- → 自动化。
	miscSeedSession(t, env, "glm", parityBotKey, "s3", "2026-11-05", "",
		"2026-11-05T00:50:00.000Z", "2026-11-05T00:55:00.000Z", 50, 5, 2, 0, 0)
	// s4：窗口外，只在 30d 出现。
	miscSeedSession(t, env, "glm", parityFullKey, "s4", "2026-10-20", "claude-cli",
		"2026-10-20T01:00:00.000Z", "2026-10-20T02:00:00.000Z", 999, 111, 3, 0, 0)

	seedTool := func(id, at, user, session, tool, path, ext string, add, del int64, outcome string) {
		t.Helper()
		miscExec(t, env, `INSERT INTO tool_events (time,user_key,user_name,profile,session,tool_id,tool,file_path,ext,lines_add,lines_del,outcome)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			at, user, "U", "glm", session, id, tool, path, ext, add, del, outcome)
	}
	// s1 两个项目：12 : 10，谁都不到 60% → cross_projects=1。
	seedTool("p-e1", "2026-11-05T02:00:00Z", parityFullKey, "s1", "edit", "/Users/dev/demo/src/a.go", "go", 10, 2, "ok")
	seedTool("p-e2", "2026-11-05T02:05:00Z", parityFullKey, "s1", "write", "/Users/dev/demo2/src/b.py", "py", 7, 3, "ok")
	seedTool("p-e3", "2026-11-05T02:06:00Z", parityFullKey, "s1", "bash", "", "", 0, 0, "error")
	seedTool("p-e4", "2026-11-06T01:00:00Z", parityFullKey, "s2", "bash", "", "", 0, 0, "error")
	// s3 只改 Markdown：算工具调用，不算文件编辑。
	seedTool("p-e5", "2026-11-05T03:00:00Z", parityBotKey, "s3", "write", "/Users/dev/demo/docs/readme.md", "md", 5, 0, "ok")
	seedTool("p-e6", "2026-10-20T02:00:00Z", parityFullKey, "s4", "edit", "/Users/dev/demo/src/old.go", "go", 1, 0, "ok")

	miscSeedDaily(t, env, "glm", "2026-11-05", parityFullKey, 5000, 700, 8, 0, 0)
	miscSeedDaily(t, env, "kimi", "2026-11-06", parityStubKey, 1000, 100, 2, 0, 0)
	miscSeedDaily(t, env, "glm", "2026-11-06", parityBotKey, 50, 5, 2, 0, 0)
	miscSeedDaily(t, env, "glm", "2026-10-20", parityFullKey, 999, 111, 3, 0, 0)
}

func num(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key]
	if !ok {
		t.Fatalf("missing key %q in %v", key, m)
	}
	f, ok := v.(float64)
	if !ok {
		t.Fatalf("%q = %#v, want number", key, v)
	}
	return f
}

func TestSessionsParitySummaryAndRows(t *testing.T) {
	env, m := newMiscEnv(t)
	seedParityFixture(t, env)

	resp, raw := m.get("/api/sessions?range=7d")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)

	// 顶层结构。
	for _, key := range []string{"from", "to", "range", "summary", "users", "sessions", "items", "rows", "truncated", "limit", "totals", "attributed", "unattributed", "thresholds", "note", "generatedAt"} {
		if _, ok := body[key]; !ok {
			t.Fatalf("missing top-level %q", key)
		}
	}
	if body["from"] != "2026-10-31" || body["to"] != "2026-11-06" {
		t.Fatalf("range = %v..%v", body["from"], body["to"])
	}

	summary := body["summary"].(map[string]any)
	if got := num(t, summary, "sessions"); got != 3 {
		t.Fatalf("summary.sessions = %v", got)
	}
	if got := num(t, summary, "requests"); got != 9 {
		t.Fatalf("summary.requests = %v", got)
	}
	if got := num(t, summary, "tokens"); got != 4765 {
		t.Fatalf("summary.tokens = %v", got)
	}
	if got := num(t, summary, "cache_rate"); got != 0.6278 {
		t.Fatalf("summary.cache_rate = %v", got)
	}
	if got := num(t, summary, "new_input_per_turn"); got != 461.1111 {
		t.Fatalf("summary.new_input_per_turn = %v", got)
	}
	if got := num(t, summary, "fail_rate"); got != 0.4 {
		t.Fatalf("summary.fail_rate = %v", got)
	}
	if got := num(t, summary, "tool_calls"); got != 5 {
		t.Fatalf("summary.tool_calls = %v", got)
	}
	if got := num(t, summary, "files"); got != 2 {
		t.Fatalf("summary.files = %v", got)
	}
	if got := num(t, summary, "net_lines"); got != 12 {
		t.Fatalf("summary.net_lines = %v", got)
	}
	if got := num(t, summary, "fragments"); got != 2 {
		t.Fatalf("summary.fragments = %v", got)
	}
	if got := num(t, summary, "automation_sessions"); got != 2 {
		t.Fatalf("automation_sessions = %v", got)
	}
	if got := num(t, summary, "automation_requests"); got != 3 {
		t.Fatalf("automation_requests = %v", got)
	}
	if got := num(t, summary, "human_sessions"); got != 1 {
		t.Fatalf("human_sessions = %v", got)
	}
	if got := num(t, summary, "human_requests"); got != 6 {
		t.Fatalf("human_requests = %v", got)
	}
	if summary["grade"] != "bad" || summary["gradeLabel"] != "需注意" {
		t.Fatalf("summary grade = %v/%v", summary["grade"], summary["gradeLabel"])
	}

	// totals / attributed / unattributed 用 usage_daily 做分母。
	totals := body["totals"].(map[string]any)
	if num(t, totals, "tokens") != 6855 || num(t, totals, "requests") != 12 {
		t.Fatalf("totals = %v", totals)
	}
	attributed := body["attributed"].(map[string]any)
	if num(t, attributed, "tokens") != 4765 || num(t, attributed, "requests") != 9 {
		t.Fatalf("attributed = %v", attributed)
	}
	unattributed := body["unattributed"].(map[string]any)
	if num(t, unattributed, "tokens") != 2090 || num(t, unattributed, "requests") != 3 {
		t.Fatalf("unattributed = %v", unattributed)
	}

	// 会话流水：按 last_seen 倒序，s1 在前。
	sessions := body["sessions"].([]any)
	if len(sessions) != 3 {
		t.Fatalf("sessions = %d", len(sessions))
	}
	s1 := sessions[0].(map[string]any)
	if s1["session"] != "s1" {
		t.Fatalf("first session = %v", s1["session"])
	}
	if s1["user_key"] != "jx-alpha****" {
		t.Fatalf("s1 user_key = %v", s1["user_key"])
	}
	if s1["client"] != "claude-cli" || s1["automation"] != false {
		t.Fatalf("s1 client/automation = %v/%v", s1["client"], s1["automation"])
	}
	if s1["project"] != "demo" || num(t, s1, "cross_projects") != 1 {
		t.Fatalf("s1 project = %v cross = %v", s1["project"], s1["cross_projects"])
	}
	if s1["token_data"] != true || s1["title"] != nil {
		t.Fatalf("s1 token_data/title = %v/%v", s1["token_data"], s1["title"])
	}
	if num(t, s1, "requests") != 6 || num(t, s1, "tokens") != 4600 {
		t.Fatalf("s1 requests/tokens = %v/%v", s1["requests"], s1["tokens"])
	}
	if num(t, s1, "tool_calls") != 3 || num(t, s1, "errors") != 1 || num(t, s1, "net_lines") != 12 {
		t.Fatalf("s1 tools = %v", s1)
	}
	if num(t, s1, "files") != 2 || num(t, s1, "fail_rate") != 0.3333 {
		t.Fatalf("s1 files/fail_rate = %v/%v", s1["files"], s1["fail_rate"])
	}
	if s1["fragment"] != false || s1["grade"] != "bad" {
		t.Fatalf("s1 fragment/grade = %v/%v", s1["fragment"], s1["grade"])
	}
	if num(t, s1, "duration_ms") != 93600000 || num(t, s1, "avg_gap_ms") != 18720000 {
		t.Fatalf("s1 duration = %v avg = %v", s1["duration_ms"], s1["avg_gap_ms"])
	}

	s2 := sessions[1].(map[string]any)
	if s2["session"] != "s2" || s2["automation"] != true || s2["client"] != "Open-Code-Review" {
		t.Fatalf("s2 = %v", s2)
	}
	if s2["fragment"] != true || s2["project"] != nil {
		t.Fatalf("s2 fragment/project = %v/%v", s2["fragment"], s2["project"])
	}

	s3 := sessions[2].(map[string]any)
	if s3["session"] != "s3" || s3["automation"] != true || s3["client"] != nil {
		t.Fatalf("s3 = %v", s3)
	}

	// 用户聚合：alpha 2 个会话（自动化 1），bot 全自动。
	users := body["users"].([]any)
	if len(users) != 2 {
		t.Fatalf("users = %d", len(users))
	}
	alpha := users[0].(map[string]any)
	if alpha["key"] != parityFullKey || alpha["user_key"] != "jx-alpha****" {
		t.Fatalf("alpha key = %v/%v", alpha["key"], alpha["user_key"])
	}
	if num(t, alpha, "sessions") != 2 || num(t, alpha, "requests") != 7 || num(t, alpha, "tokens") != 4710 {
		t.Fatalf("alpha totals = %v", alpha)
	}
	if alpha["automation"] != false || num(t, alpha, "automation_sessions") != 1 {
		t.Fatalf("alpha automation = %v", alpha)
	}
	if num(t, alpha, "fail_rate") != 0.5 || num(t, alpha, "fragments") != 1 {
		t.Fatalf("alpha fail/fragments = %v/%v", alpha["fail_rate"], alpha["fragments"])
	}
	if num(t, alpha, "fragment_share") != 0.5 {
		t.Fatalf("alpha fragment_share = %v", alpha["fragment_share"])
	}
	bot := users[1].(map[string]any)
	if bot["key"] != parityBotKey || bot["automation"] != true || num(t, bot, "fragment_share") != 1 {
		t.Fatalf("bot = %v", bot)
	}
}

func TestSessionsParityDrilldownAndRanges(t *testing.T) {
	env, m := newMiscEnv(t)
	seedParityFixture(t, env)

	// 完整 key 下钻要同时命中历史 12 位桩行。
	resp, raw := m.get("/api/sessions?range=7d&user=" + url.QueryEscape(parityFullKey))
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	if sessions := body["sessions"].([]any); len(sessions) != 2 {
		t.Fatalf("drilldown sessions = %d", len(sessions))
	}
	if users := body["users"].([]any); len(users) != 1 {
		t.Fatalf("drilldown users = %d", len(users))
	}
	// totals 也要带上桩 key 的 usage_daily。
	if totals := body["totals"].(map[string]any); num(t, totals, "tokens") != 6800 || num(t, totals, "requests") != 10 {
		t.Fatalf("drilldown totals = %v", totals)
	}

	// 掩码同样可下钻。
	resp, raw = m.get("/api/sessions?range=7d&user=" + url.QueryEscape("jx-alpha****"))
	mustStatus(t, resp, http.StatusOK)
	if sessions := decodeMap(t, raw)["sessions"].([]any); len(sessions) != 2 {
		t.Fatalf("masked drilldown sessions = %d", len(sessions))
	}

	// 30d 覆盖 s4。
	resp, raw = m.get("/api/sessions?range=30d")
	mustStatus(t, resp, http.StatusOK)
	body = decodeMap(t, raw)
	if sessions := body["sessions"].([]any); len(sessions) != 4 {
		t.Fatalf("30d sessions = %d", len(sessions))
	}
	if summary := body["summary"].(map[string]any); num(t, summary, "sessions") != 4 {
		t.Fatalf("30d summary sessions = %v", summary["sessions"])
	}
}

func TestSessionsParityTruncatedKeepsTotals(t *testing.T) {
	env, m := newMiscEnv(t)
	seedParityFixture(t, env)

	resp, raw := m.get("/api/sessions?range=7d&limit=2")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	if body["truncated"] != true || num(t, body, "limit") != 2 {
		t.Fatalf("truncated/limit = %v/%v", body["truncated"], body["limit"])
	}
	if sessions := body["sessions"].([]any); len(sessions) != 2 {
		t.Fatalf("limited sessions = %d", len(sessions))
	}
	// 汇总与归属仍按全量计算。
	if summary := body["summary"].(map[string]any); num(t, summary, "sessions") != 3 {
		t.Fatalf("limited summary.sessions = %v", summary["sessions"])
	}
	if attributed := body["attributed"].(map[string]any); num(t, attributed, "requests") != 9 {
		t.Fatalf("limited attributed = %v", attributed)
	}
}

func TestSessionsParityDegradesWithoutToolEvents(t *testing.T) {
	env, m := newMiscEnv(t)
	miscSeedSession(t, env, "glm", parityFullKey, "solo", "2026-11-06", "claude-cli",
		"2026-11-06T01:00:00.000Z", "2026-11-06T02:00:00.000Z", 100, 10, 1, 0, 0)

	resp, raw := m.get("/api/sessions?range=7d")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	session := body["sessions"].([]any)[0].(map[string]any)
	for _, key := range []string{"tool_calls", "errors", "files", "net_lines", "fail_rate", "project"} {
		if session[key] != nil {
			t.Fatalf("%s = %#v, want null without tool events", key, session[key])
		}
	}
	if session["fragment"] != true || session["automation"] != false {
		t.Fatalf("solo flags = %v/%v", session["fragment"], session["automation"])
	}
	if summary := body["summary"].(map[string]any); summary["fail_rate"] != nil {
		t.Fatalf("summary.fail_rate = %v, want null", summary["fail_rate"])
	}
}

// 旧版 isAutomationKey 优先认设置页当前配置的评审 Key（server.mjs:4909），
// 换了 Key 立刻生效；这里确认 Go 侧不再只认前缀与客户端。
func TestSessionsParityAutomationUsesConfiguredReviewKey(t *testing.T) {
	env, m := newMiscEnv(t)
	seedParityFixture(t, env)

	const scannerKey = "jx-scanner-0000000000"
	if err := env.cfg.Update(t.Context(), func(c *config.Config) error {
		c.Users[scannerKey] = &config.User{Username: "Scanner"}
		c.CodeReview.ProviderKey = scannerKey
		return nil
	}); err != nil {
		t.Fatalf("configure review key: %v", err)
	}
	// 普通客户端、普通 key，只因是配置里的评审 Key 而算自动化。
	miscSeedSession(t, env, "glm", scannerKey, "review-1", "2026-11-06", "claude-cli",
		"2026-11-06T05:00:00.000Z", "2026-11-06T06:00:00.000Z", 200, 20, 3, 0, 0)

	resp, raw := m.get("/api/sessions?range=7d")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)

	summary := body["summary"].(map[string]any)
	if got := num(t, summary, "sessions"); got != 4 {
		t.Fatalf("summary.sessions = %v", got)
	}
	if got := num(t, summary, "automation_sessions"); got != 3 {
		t.Fatalf("summary.automation_sessions = %v, want 3 (s2/s3/配置评审 Key)", got)
	}
	if got := num(t, summary, "human_sessions"); got != 1 {
		t.Fatalf("summary.human_sessions = %v", got)
	}

	sessions := body["sessions"].([]any)
	found := false
	for _, item := range sessions {
		row := item.(map[string]any)
		if row["session"] != "review-1" {
			continue
		}
		found = true
		if row["automation"] != true {
			t.Fatalf("review-1 automation = %v, want true", row["automation"])
		}
	}
	if !found {
		t.Fatalf("review-1 不在 sessions 里：%v", sessions)
	}
}
