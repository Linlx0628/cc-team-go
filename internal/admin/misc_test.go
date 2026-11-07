package admin

// misc_test.go —— admin 第五波只读端点的契约测试。
//
// 这些路由由 misc_routes.go 的 RegisterMisc 挂载；admin.Register 的接线补丁
// 见交付目录下的 NOTES.md。测试单独起一个只挂 misc 路由的 httptest server，
// 复用 admin_test.go 里的 newTestEnv（sqlite + migrations + 固定时钟），
// 这样在接线补丁合入前测试也能跑绿。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type miscEnv struct {
	t      *testing.T
	ts     *httptest.Server
	base   *url.URL
	client *http.Client
}

// newMiscEnv logs into the admin session first (cookies are shared by the
// auth manager), then starts a second server that only exposes misc routes.
func newMiscEnv(t *testing.T) (*testEnv, *miscEnv) {
	t.Helper()
	env := newTestEnv(t)
	env.login()

	mux := http.NewServeMux()
	env.srv.RegisterMisc(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	base, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse misc base: %v", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("misc cookie jar: %v", err)
	}
	for _, c := range env.client.Jar.Cookies(env.base) {
		jar.SetCookies(base, []*http.Cookie{{Name: c.Name, Value: c.Value, Path: "/"}})
	}
	return env, &miscEnv{
		t: t, ts: ts, base: base,
		client: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func (m *miscEnv) request(method, path string, body []byte, csrf string) (*http.Response, []byte) {
	m.t.Helper()
	req, err := http.NewRequest(method, m.base.String()+path, bytes.NewReader(body))
	if err != nil {
		m.t.Fatalf("new misc request %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		m.t.Fatalf("do misc request %s %s: %v", method, path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		m.t.Fatalf("read misc response %s %s: %v", method, path, err)
	}
	return resp, raw
}

func (m *miscEnv) get(path string) (*http.Response, []byte) {
	m.t.Helper()
	return m.request(http.MethodGet, path, nil, "")
}

func (m *miscEnv) postJSON(path string, payload any, csrf string) (*http.Response, []byte) {
	m.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		m.t.Fatalf("marshal misc payload: %v", err)
	}
	return m.request(http.MethodPost, path, raw, csrf)
}

func (m *miscEnv) list(t *testing.T, path string) []any {
	t.Helper()
	resp, raw := m.get(path)
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	items, ok := body["items"].([]any)
	if !ok {
		items, ok = body["rows"].([]any)
	}
	if !ok {
		t.Fatalf("%s items is not an array: %v", path, body)
	}
	return items
}

func miscExec(t *testing.T, env *testEnv, query string, args ...any) {
	t.Helper()
	if _, err := env.srv.db.ExecContext(t.Context(), env.srv.d.Rebind(query), args...); err != nil {
		t.Fatalf("seed exec: %v\nquery: %s", err, query)
	}
}

func miscSeedSession(t *testing.T, env *testEnv, profile, key, session, date, client, first, last string, in, out, req, cc, cr int64) {
	t.Helper()
	miscExec(t, env, `INSERT INTO usage_session (profile,user_key,session,date,first_seen,last_seen,input_tokens,output_tokens,requests,cache_creation,cache_read,client)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, profile, key, session, date, first, last, in, out, req, cc, cr, client)
}

func miscSeedDaily(t *testing.T, env *testEnv, profile, date, key string, in, out, req, cc, cr int64) {
	t.Helper()
	miscExec(t, env, `INSERT INTO usage_daily (profile,date,user_key,input_tokens,output_tokens,requests,cache_creation,cache_read,weighted_tokens,billing_weighted_tokens)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, profile, date, key, in, out, req, cc, cr, in+out, in+out)
}

func miscSeedHourly(t *testing.T, env *testEnv, profile, date, key, hour string, in, out, req, cc, cr int64) {
	t.Helper()
	miscExec(t, env, `INSERT INTO usage_daily_hourly (profile,date,user_key,hour,requests,input_tokens,output_tokens,cache_creation,cache_read,weighted_tokens)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, profile, date, key, hour, req, in, out, cc, cr, in+out)
}

func miscSeedModel(t *testing.T, env *testEnv, profile, date, key, model string, in, out, req int64) {
	t.Helper()
	miscExec(t, env, `INSERT INTO usage_daily_model (profile,date,user_key,model,input_tokens,output_tokens,requests,weighted_tokens,billing_weighted_tokens,cache_creation,cache_read)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, profile, date, key, model, in, out, req, in+out, in+out, 0, 0)
}

func miscSeedMinute(t *testing.T, env *testEnv, minute, activeMs, peak, requests int64) {
	t.Helper()
	miscExec(t, env, `INSERT INTO concurrency_minute (minute,active_ms,peak,requests) VALUES (?,?,?,?)`, minute, activeMs, peak, requests)
}

// TestMiscSessionsShapeAndMasking covers /api/sessions 的形状、掩码、用户筛选、
// 空数组语义与 summary 聚合。
func TestMiscSessionsShapeAndMasking(t *testing.T) {
	env, m := newMiscEnv(t)

	miscSeedSession(t, env, "glm", "jx-test", "sess-a", "2026-11-05", "claude-cli", "2026-11-05T01:00:00.000Z", "2026-11-05T02:00:00.000Z", 1000, 200, 5, 0, 300)
	miscSeedSession(t, env, "glm", "jx-test", "sess-b", "2026-11-06", "codex_cli_rs", "2026-11-06T01:00:00.000Z", "2026-11-06T01:30:00.000Z", 400, 100, 2, 50, 0)
	miscSeedSession(t, env, "glm", "jx-other", "sess-c", "2026-11-06", "claude-cli", "2026-11-06T00:10:00.000Z", "2026-11-06T00:20:00.000Z", 50, 10, 1, 0, 0)

	resp, raw := m.get("/api/sessions?range=7d")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	items, ok := body["items"].([]any)
	if !ok || len(items) != 3 {
		t.Fatalf("sessions items = %v", body["items"])
	}
	first := items[0].(map[string]any)
	key, _ := first["user_key"].(string)
	if !strings.Contains(key, "****") {
		t.Fatalf("user_key not masked: %v", key)
	}
	if _, ok := first["newInputPerRequest"]; !ok {
		t.Fatalf("missing newInputPerRequest: %v", first)
	}
	if _, ok := first["cacheRate"]; !ok {
		t.Fatalf("missing cacheRate: %v", first)
	}
	summary := body["summary"].(map[string]any)
	if summary["sessions"].(float64) != 3 {
		t.Fatalf("summary.sessions = %v", summary["sessions"])
	}
	if _, ok := body["thresholds"].(map[string]any); !ok {
		t.Fatalf("thresholds missing: %v", body)
	}

	// 掩码串作为 user 过滤条件时应还原到完整 key。
	masked := maskUserKey("jx-test")
	resp, raw = m.get("/api/sessions?range=7d&user=" + url.QueryEscape(masked))
	mustStatus(t, resp, http.StatusOK)
	body = decodeMap(t, raw)
	if items := body["items"].([]any); len(items) != 2 {
		t.Fatalf("masked user filter items = %d, want 2", len(items))
	}

	// 未命中的用户返回 [] 而不是 null。
	resp, raw = m.get("/api/sessions?range=7d&user=jx-nobody")
	mustStatus(t, resp, http.StatusOK)
	body = decodeMap(t, raw)
	if items, ok := body["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("empty items = %#v", body["items"])
	}
}

// TestMiscSessionsLimitClamp covers limit 钳制。
func TestMiscSessionsLimitClamp(t *testing.T) {
	env, m := newMiscEnv(t)
	for i := 0; i < 3; i++ {
		miscSeedSession(t, env, "glm", "jx-test", "sess-"+string(rune('a'+i)), "2026-11-06",
			"claude-cli", "2026-11-06T01:00:00.000Z", "2026-11-06T02:00:00.000Z", 10, 5, 1, 0, 0)
	}
	resp, raw := m.get("/api/sessions?range=7d&limit=9999")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	if body["limit"].(float64) != 500 {
		t.Fatalf("limit = %v, want clamped 500", body["limit"])
	}
}

// TestMiscUserHours covers hours/models/profiles 三个横切面与 granularity。
func TestMiscUserHours(t *testing.T) {
	env, m := newMiscEnv(t)
	miscSeedHourly(t, env, "glm", "2026-11-06", "jx-test", "09:00", 900, 100, 4, 0, 600)
	miscSeedHourly(t, env, "glm", "2026-11-06", "jx-test", "09:30", 300, 50, 2, 0, 100)
	miscSeedModel(t, env, "glm", "2026-11-06", "jx-test", "glm-4.5", 1200, 150, 6)
	miscSeedDaily(t, env, "glm", "2026-11-06", "jx-test", 1200, 150, 6, 0, 700)

	masked := url.QueryEscape(maskUserKey("jx-test"))
	resp, raw := m.get("/api/user-hours?user=" + masked + "&start=2026-11-06&end=2026-11-06")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	hours, ok := body["hours"].(map[string]any)
	if !ok || hours["09:00"] == nil {
		t.Fatalf("hours = %v", body["hours"])
	}
	if cells := body["models"].([]any); len(cells) != 1 {
		t.Fatalf("models = %v", body["models"])
	}
	if plans := body["profiles"].([]any); len(plans) != 1 {
		t.Fatalf("profiles = %v", body["profiles"])
	}
	if body["retentionStart"] != "2026-10-30" {
		t.Fatalf("retentionStart = %v", body["retentionStart"])
	}
	if body["granularity"] != "halfhour" {
		t.Fatalf("granularity = %v", body["granularity"])
	}

	resp, raw = m.get("/api/user-hours?user=" + masked + "&start=2026-11-06&end=2026-11-06&granularity=model")
	mustStatus(t, resp, http.StatusOK)
	body = decodeMap(t, raw)
	rows := body["rows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["model"] != "glm-4.5" {
		t.Fatalf("granularity=model rows = %v", body["rows"])
	}

	resp, _ = m.get("/api/user-hours?granularity=foo")
	mustStatus(t, resp, http.StatusBadRequest)
}

// TestMiscConcurrency covers window 解析、点形状与 summary。
func TestMiscConcurrency(t *testing.T) {
	env, m := newMiscEnv(t)
	now := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	miscSeedMinute(t, env, now.Add(-2*time.Minute).UnixMilli(), 60000, 3, 5)
	miscSeedMinute(t, env, now.Add(-1*time.Minute).UnixMilli(), 30000, 2, 5)

	resp, raw := m.get("/api/concurrency?window=30m")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	points := body["points"].([]any)
	if len(points) != 2 {
		t.Fatalf("points = %d, want 2", len(points))
	}
	p := points[0].(map[string]any)
	for _, field := range []string{"t", "activeMs", "denomMs", "avg", "peak", "requests"} {
		if _, ok := p[field]; !ok {
			t.Fatalf("point missing %s: %v", field, p)
		}
	}
	summary := body["summary"].(map[string]any)
	if summary["requests"].(float64) != 10 {
		t.Fatalf("summary.requests = %v", summary["requests"])
	}
	if summary["peak"].(float64) != 3 {
		t.Fatalf("summary.peak = %v", summary["peak"])
	}
	if body["current"].(float64) == 0 {
		t.Fatalf("current = 0")
	}

	// 窗口关键字非法时回落到默认 5m。
	resp, raw = m.get("/api/concurrency?window=bogus")
	mustStatus(t, resp, http.StatusOK)
	if decodeMap(t, raw)["window"] != "5m" {
		t.Fatalf("default window = %v", decodeMap(t, raw)["window"])
	}
}

// TestMiscLeaderboard covers 4 个可算维度的排序、掩码、样本门槛与 me。
func TestMiscLeaderboard(t *testing.T) {
	env, m := newMiscEnv(t)
	miscSeedDaily(t, env, "glm", "2026-11-03", "jx-test", 1000, 100, 60, 0, 400)
	miscSeedDaily(t, env, "glm", "2026-11-04", "jx-old", 20000, 2000, 10, 0, 0)

	resp, raw := m.get("/api/leaderboard?window=week&dimension=tokens")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	rows := body["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("leaderboard rows = %d, want 2", len(rows))
	}
	top := rows[0].(map[string]any)
	if top["name"] != "old" || top["value"].(float64) != 22000 {
		t.Fatalf("tokens top row = %v", top)
	}
	if key, _ := top["user_key"].(string); !strings.Contains(key, "****") {
		t.Fatalf("leaderboard key not masked: %v", key)
	}

	resp, raw = m.get("/api/leaderboard?window=week&dimension=cacheRate")
	mustStatus(t, resp, http.StatusOK)
	body = decodeMap(t, raw)
	rows = body["rows"].([]any)
	top = rows[0].(map[string]any)
	if top["name"] != "测试账号" {
		t.Fatalf("cacheRate top row = %v", top)
	}
	if tier, _ := top["tier"].(string); tier != "ok" {
		t.Fatalf("cacheRate tier = %v", tier)
	}
	// jx-old 只有 10 次请求，低于 50 的样本门槛 → low 档。
	if tier := rows[1].(map[string]any)["tier"]; tier != "low" {
		t.Fatalf("low-sample tier = %v", tier)
	}

	resp, raw = m.get("/api/leaderboard?window=week&dimension=tokens&key=jx-test&me=1")
	mustStatus(t, resp, http.StatusOK)
	body = decodeMap(t, raw)
	foundMe := false
	for _, item := range body["rows"].([]any) {
		if item.(map[string]any)["isMe"] == true {
			foundMe = true
		}
	}
	if !foundMe {
		t.Fatalf("me row not marked: %v", body["rows"])
	}
}

// TestMiscLeaderboardProductionDimension：质量/行数/效率三维已由 production
// Summary 提供（无数据时 rows 为空且维度标记 available）。
func TestMiscLeaderboardProductionDimension(t *testing.T) {
	_, m := newMiscEnv(t)
	resp, raw := m.get("/api/leaderboard?window=week&dimension=code_quality")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	if dim := body["dimension"]; dim != "code_quality" {
		t.Fatalf("dimension = %v", dim)
	}
	rows, _ := body["rows"].([]any)
	if len(rows) != 0 {
		t.Fatalf("rows = %v", rows)
	}
	dims, _ := body["dimensions"].([]any)
	found := false
	for _, item := range dims {
		m := item.(map[string]any)
		if m["key"] == "code_quality" && m["available"] == true {
			found = true
		}
	}
	if !found {
		t.Fatalf("code_quality dimension not marked available: %v", dims)
	}
}

// TestMiscNotificationsCRUD 覆盖站内信创建/编辑限制/发布/撤回/删除/已读计数。
func TestMiscNotificationsCRUD(t *testing.T) {
	env, m := newMiscEnv(t)
	csrf := env.cookie("tm_csrf")

	resp, raw := m.postJSON("/api/notifications/create", map[string]any{
		"title": "维护公告", "content": "今晚 22:00 维护", "category": "announcement", "targetType": "all", "published": true,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	created := body["notification"].(map[string]any)
	if created["status"] != "published" {
		t.Fatalf("created status = %v", created["status"])
	}
	id := int64(created["id"].(float64))

	resp, raw = m.get("/api/notifications")
	mustStatus(t, resp, http.StatusOK)
	body = decodeMap(t, raw)
	if rows := body["rows"].([]any); len(rows) != 1 {
		t.Fatalf("notifications rows = %d", len(rows))
	}
	if users := body["users"].([]any); len(users) < 2 {
		t.Fatalf("notifications users = %v", body["users"])
	}

	// 已发布的通知不能直接编辑。
	resp, _ = m.postJSON("/api/notifications/update", map[string]any{"id": id, "title": "改标题", "content": "x"}, csrf)
	mustStatus(t, resp, http.StatusConflict)

	// 草稿 → 发布 → 撤回。
	resp, raw = m.postJSON("/api/notifications/create", map[string]any{"title": "草稿", "body": "正文", "published": false}, csrf)
	mustStatus(t, resp, http.StatusOK)
	draft := decodeMap(t, raw)["notification"].(map[string]any)
	draftID := int64(draft["id"].(float64))
	if draft["status"] != "draft" {
		t.Fatalf("draft status = %v", draft["status"])
	}

	resp, _ = m.postJSON("/api/notifications/update", map[string]any{"id": draftID, "title": "草稿 v2", "content": "正文 2"}, csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, raw = m.postJSON("/api/notifications/publish", map[string]any{"id": draftID}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if decodeMap(t, raw)["notification"].(map[string]any)["status"] != "published" {
		t.Fatalf("publish did not set published")
	}
	resp, _ = m.postJSON("/api/notifications/publish", map[string]any{"id": draftID}, csrf)
	mustStatus(t, resp, http.StatusConflict)

	resp, _ = m.postJSON("/api/notifications/unpublish", map[string]any{"id": draftID}, csrf)
	mustStatus(t, resp, http.StatusOK)
	resp, _ = m.postJSON("/api/notifications/unpublish", map[string]any{"id": draftID}, csrf)
	mustStatus(t, resp, http.StatusConflict)

	// 已读计数来自 notification_reads。
	miscExec(t, env, `INSERT INTO notification_reads (notification_id,user_key,read_at) VALUES (?,?,?)`, draftID, "jx-test", "2026-11-06T02:00:00.000Z")
	resp, raw = m.get("/api/notifications")
	mustStatus(t, resp, http.StatusOK)
	for _, item := range decodeMap(t, raw)["rows"].([]any) {
		row := item.(map[string]any)
		if int64(row["id"].(float64)) == draftID {
			if row["readCount"].(float64) != 1 {
				t.Fatalf("readCount = %v", row["readCount"])
			}
		}
	}

	resp, _ = m.postJSON("/api/notifications/delete", map[string]any{"id": draftID}, csrf)
	mustStatus(t, resp, http.StatusOK)
	resp, _ = m.postJSON("/api/notifications/delete", map[string]any{"id": 9999}, csrf)
	mustStatus(t, resp, http.StatusNotFound)

	resp, raw = m.get("/api/notifications")
	mustStatus(t, resp, http.StatusOK)
	if rows := decodeMap(t, raw)["rows"].([]any); len(rows) != 1 {
		t.Fatalf("rows after delete = %d", len(rows))
	}
}

// TestMiscNotificationsValidation covers 标题/正文/定向用户的入参校验。
func TestMiscNotificationsValidation(t *testing.T) {
	env, m := newMiscEnv(t)
	csrf := env.cookie("tm_csrf")

	resp, _ := m.postJSON("/api/notifications/create", map[string]any{"title": "", "content": "x"}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
	resp, _ = m.postJSON("/api/notifications/create", map[string]any{"title": "x", "content": ""}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
	resp, _ = m.postJSON("/api/notifications/create", map[string]any{"title": "x", "content": "y", "targetType": "user"}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
}

// TestMiscRequiresAdmin 确认所有 misc 读端点都受 admin 会话保护。
func TestMiscRequiresAdmin(t *testing.T) {
	env, _ := newMiscEnv(t)
	mux := http.NewServeMux()
	env.srv.RegisterMisc(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range []string{"/api/sessions", "/api/user-hours", "/api/concurrency", "/api/leaderboard", "/api/notifications"} {
		resp, err := client.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET %s status = %d, want 401", path, resp.StatusCode)
		}
	}
}
