package admin

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"cc-team-go/internal/db"
)

// routesEnv wraps the shared admin test environment with a mux that also has
// the production/export route files mounted (Register itself is unchanged).
type routesEnv struct {
	env    *testEnv
	client *http.Client
	base   string
	sqlDB  *sql.DB
}

func newRoutesEnv(t *testing.T) *routesEnv {
	t.Helper()
	env := newTestEnv(t)
	t.Setenv("CC_EXPORT_DIR", t.TempDir())
	mux := http.NewServeMux()
	// Register now wires production/export routes itself.
	env.srv.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	dbCfg := env.cfg.Current().Database
	sqlDB, _, err := db.Open(dbCfg)
	if err != nil {
		t.Fatalf("open seeding db: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	seedRoutesData(t, sqlDB)
	return &routesEnv{env: env, client: client, base: ts.URL, sqlDB: sqlDB}
}

func seedRoutesData(t *testing.T, sqlDB *sql.DB) {
	t.Helper()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := sqlDB.Exec(query, args...); err != nil {
			t.Fatalf("seed %q: %v", query, err)
		}
	}
	exec(`INSERT INTO usage_daily (profile, date, user_key, input_tokens, output_tokens, requests, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "glm", "2026-11-05", "jx-test", 100, 60, 2, 0, 10, 150, 150)
	exec(`INSERT INTO usage_daily_model (profile, date, user_key, model, input_tokens, output_tokens, requests, weighted_tokens, billing_weighted_tokens, cache_creation, cache_read)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "glm", "2026-11-05", "jx-test", "claude-opus-4", 100, 60, 2, 150, 150, 0, 10)
	exec(`INSERT INTO users (profile, user_key, name, total_input, total_output, total_requests, cache_creation, cache_read, last_active)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, "glm", "jx-test", "Tester", 100, 60, 2, 0, 10, "2026-11-05T03:00:00Z")
	exec(`INSERT INTO tool_events (time, user_key, user_name, profile, session, tool_id, tool, file_path, ext, lines_add, lines_del, outcome, error_kind, cmd_class, model)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"2026-11-05T02:00:00Z", "jx-test", "Tester", "glm", "s1", "call-1", "edit", "/work/demo/src/a.go", "go", 10, 2, "ok", "", "", "claude-opus-4")
	exec(`INSERT INTO tool_events (time, user_key, user_name, profile, session, tool_id, tool, file_path, ext, lines_add, lines_del, outcome, error_kind, cmd_class, model)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		"2026-11-05T02:05:00Z", "jx-test", "Tester", "glm", "s1", "call-2", "bash", "", "", 0, 0, "ok", "", "test", "claude-opus-4")
}

func (e *routesEnv) request(method, path string, body []byte, contentType, csrf string) (*http.Response, []byte) {
	e.env.t.Helper()
	req, err := http.NewRequest(method, e.base+path, bytes.NewReader(body))
	if err != nil {
		e.env.t.Fatalf("new request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.env.t.Fatalf("do request: %v", err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		e.env.t.Fatalf("read body: %v", err)
	}
	return resp, raw
}

func (e *routesEnv) login(t *testing.T) string {
	t.Helper()
	resp, raw := e.request(http.MethodPost, "/api/login", []byte(`{"password":"s3cret"}`), "application/json", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d body=%s", resp.StatusCode, raw)
	}
	for _, cookie := range e.client.Jar.Cookies(mustParseURL(t, e.base)) {
		if cookie.Name == "tm_csrf" {
			return cookie.Value
		}
	}
	t.Fatal("csrf cookie not set")
	return ""
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	return u
}

func decodeJSONBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode body %.200s: %v", raw, err)
	}
	return out
}

func TestProductionRoutes(t *testing.T) {
	env := newRoutesEnv(t)
	csrf := env.login(t)

	resp, raw := env.request(http.MethodGet, "/api/production/summary?range=7d", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	body := decodeJSONBody(t, raw)
	if body["ok"] != true {
		t.Fatalf("summary = %s", raw)
	}
	rows, _ := body["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("summary rows = %s", raw)
	}
	row, _ := rows[0].(map[string]any)
	if row["tool_calls"].(float64) != 2 || row["edit_count"].(float64) != 1 || row["net_lines"].(float64) != 8 {
		t.Fatalf("summary row = %v", row)
	}
	if body["health"] == nil || body["alertCounts"] == nil {
		t.Fatalf("summary missing health/alertCounts: %s", raw)
	}

	resp, raw = env.request(http.MethodGet, "/api/production/user/jx-test", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	body = decodeJSONBody(t, raw)
	if body["totals"] == nil || body["languages"] == nil {
		t.Fatalf("user report = %s", raw)
	}

	resp, raw = env.request(http.MethodGet, "/api/production/projects", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	if !strings.Contains(string(raw), "demo") {
		t.Fatalf("projects missing demo cluster: %s", raw)
	}

	resp, _ = env.request(http.MethodGet, "/api/production/alerts/unread", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	resp, raw = env.request(http.MethodGet, "/api/production/alerts", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	body = decodeJSONBody(t, raw)
	if _, ok := body["rows"]; !ok {
		t.Fatalf("alerts = %s", raw)
	}
	resp, _ = env.request(http.MethodPost, "/api/production/alerts/seen", []byte(`{"id":0}`), "application/json", csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, raw = env.request(http.MethodGet, "/api/production/costs", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	body = decodeJSONBody(t, raw)
	if body["rateNote"] == nil || body["peak"] == nil {
		t.Fatalf("costs = %s", raw)
	}
	costRows, _ := body["rows"].([]any)
	if len(costRows) != 1 {
		t.Fatalf("cost rows = %s", raw)
	}
	costRow, _ := costRows[0].(map[string]any)
	if costRow["model_cost"].(float64) <= 0 {
		t.Fatalf("model cost not computed: %v", costRow)
	}

	resp, raw = env.request(http.MethodGet, "/api/production/report", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("report content-type = %q", ct)
	}
	if !strings.Contains(string(raw), "产出质量报告") || !strings.Contains(string(raw), "Tester") {
		t.Fatalf("report html missing content: %.400s", raw)
	}

	resp, raw = env.request(http.MethodGet, "/api/production/settings", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	body = decodeJSONBody(t, raw)
	if body["productionTracking"] == nil || body["costRates"] == nil || body["alerts"] == nil {
		t.Fatalf("settings = %s", raw)
	}

	resp, raw = env.request(http.MethodPost, "/api/production/settings", []byte(`{"productionTracking":{"enabled":false}}`), "application/json", csrf)
	mustStatus(t, resp, http.StatusOK)
	if decodeJSONBody(t, raw)["ok"] != true {
		t.Fatalf("settings save = %s", raw)
	}
	if env.env.cfg.Current().ProductionTracking.Enabled {
		t.Fatal("productionTracking.enabled not persisted")
	}
	// Re-enable so subsequent scans keep working.
	resp, _ = env.request(http.MethodPost, "/api/production/settings", []byte(`{"productionTracking":{"enabled":true}}`), "application/json", csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, _ = env.request(http.MethodPost, "/api/production/prune", []byte(`{"days":30}`), "application/json", csrf)
	mustStatus(t, resp, http.StatusOK)

	// CSRF is enforced on writes.
	resp, _ = env.request(http.MethodPost, "/api/production/prune", []byte(`{"days":30}`), "application/json", "wrong-token")
	mustStatus(t, resp, http.StatusForbidden)
}

func TestExportRoutes(t *testing.T) {
	env := newRoutesEnv(t)
	csrf := env.login(t)

	resp, raw := env.request(http.MethodGet, "/api/plan-export/periods?profile=glm", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	body := decodeJSONBody(t, raw)
	if body["suffix"] != "glm" {
		t.Fatalf("periods = %s", raw)
	}
	months, _ := body["months"].([]any)
	if len(months) == 0 {
		t.Fatalf("periods months empty: %s", raw)
	}

	resp, _ = env.request(http.MethodGet, "/api/plan-export/periods?profile=nope", nil, "", "")
	mustStatus(t, resp, http.StatusNotFound)

	resp, raw = env.request(http.MethodPost, "/api/plan-export", []byte(`{"profile":"glm","period":"month","value":"2026-11"}`), "application/json", csrf)
	mustStatus(t, resp, http.StatusOK)
	body = decodeJSONBody(t, raw)
	job, _ := body["job"].(map[string]any)
	if job == nil || job["status"] != "done" {
		t.Fatalf("start job = %s", raw)
	}
	jobID, _ := job["id"].(string)
	if jobID == "" {
		t.Fatalf("job id missing: %s", raw)
	}

	resp, raw = env.request(http.MethodGet, "/api/plan-export/jobs", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	body = decodeJSONBody(t, raw)
	if body["total"].(float64) < 1 {
		t.Fatalf("jobs = %s", raw)
	}

	resp, raw = env.request(http.MethodGet, "/api/plan-export/job?id="+jobID, nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	if decodeJSONBody(t, raw)["job"] == nil {
		t.Fatalf("job detail = %s", raw)
	}

	for kind, wantType := range map[string]string{
		"html": "text/html",
		"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"csv":  "text/csv",
	} {
		resp, raw = env.request(http.MethodGet, "/api/plan-export/file?job="+jobID+"&kind="+kind, nil, "", "")
		mustStatus(t, resp, http.StatusOK)
		if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, wantType) {
			t.Fatalf("kind %s content-type = %q", kind, ct)
		}
		if len(raw) == 0 {
			t.Fatalf("kind %s returned empty body", kind)
		}
	}

	// Path traversal and unknown files are rejected.
	resp, _ = env.request(http.MethodGet, "/api/plan-export/file?name=../secret.html", nil, "", "")
	mustStatus(t, resp, http.StatusNotFound)
	resp, _ = env.request(http.MethodGet, "/api/plan-export/file?job="+jobID+"&kind=pdf", nil, "", "")
	mustStatus(t, resp, http.StatusNotFound)

	// CSRF is enforced on the kickoff endpoint.
	resp, _ = env.request(http.MethodPost, "/api/plan-export", []byte(`{"profile":"glm","period":"month"}`), "application/json", "wrong-token")
	mustStatus(t, resp, http.StatusForbidden)
}

func TestRoutesRequireAuth(t *testing.T) {
	env := newRoutesEnv(t)
	// No login: both read and write endpoints must reject.
	resp, _ := env.request(http.MethodGet, "/api/production/summary", nil, "", "")
	mustStatus(t, resp, http.StatusUnauthorized)
	resp, _ = env.request(http.MethodGet, "/api/plan-export/jobs", nil, "", "")
	mustStatus(t, resp, http.StatusUnauthorized)
}
