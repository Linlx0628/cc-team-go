package admin

// wave4_test.go exercises the wave4 endpoints end-to-end against a real SQLite
// database: the same newTestEnv harness as the other admin tests, but with the
// wave4 routes mounted on a fresh mux (the committed admin.go does not call
// registerDataRoutes yet — NOTES.md documents the single-line patch).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"cc-team-go/internal/config"
	"cc-team-go/internal/store"
)

// newWave4Env builds the standard test environment and re-hosts it on a mux
// that includes the wave4 routes.
func newWave4Env(t *testing.T) *testEnv {
	t.Helper()
	env := newTestEnv(t)
	mux := http.NewServeMux()
	// Register now wires the data routes itself.
	env.srv.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	base, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse base url: %v", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	env.base = base
	env.client = &http.Client{
		Jar: jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return env
}

// ---------------------------------------------------------------------------
// upstream quota
// ---------------------------------------------------------------------------

func TestWave4UpstreamQuotaConfigAndSave(t *testing.T) {
	env := newWave4Env(t)
	csrf := env.login()

	resp, raw := env.get("/api/upstream-quota/config")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	cfgDTO, ok := body["config"].(map[string]any)
	if !ok {
		t.Fatalf("config DTO missing: %s", raw)
	}
	if _, ok := cfgDTO["providers"].(map[string]any); !ok {
		t.Fatalf("providers shape = %T", cfgDTO["providers"])
	}
	catalog, ok := body["catalog"].([]any)
	if !ok || len(catalog) < 5 {
		t.Fatalf("catalog too small: %s", raw)
	}

	// 保存真实 Key。provider 保持 disabled，避免 Snapshot 触发真实网络请求。
	resp, raw = env.postJSON("/api/upstream-quota/save", map[string]any{
		"enabled":      false,
		"alertPercent": 80,
		"providers": map[string]any{
			"stepfun": map[string]any{
				"enabled":   false,
				"keySource": "config",
				"apiKey":    "sk-live-secret-key",
				"label":     "StepFun",
			},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	cfg := env.cfg.Current()
	if cfg.UpstreamQuota.Enabled {
		// 保持关闭：Snapshot 会对所有默认启用的平台发真实网络请求。
		t.Fatalf("enabled should stay false in this test")
	}
	if cfg.UpstreamQuota.AlertPercent != 80 {
		t.Fatalf("alertPercent = %d", cfg.UpstreamQuota.AlertPercent)
	}
	if got := cfg.UpstreamQuota.Providers["stepfun"]; got == nil || got.APIKey != "sk-live-secret-key" {
		t.Fatalf("provider not persisted: %+v", got)
	}

	// GET 必须掩码。
	_, raw = env.get("/api/upstream-quota/config")
	body = decodeMap(t, raw)
	providers := body["config"].(map[string]any)["providers"].(map[string]any)
	step := providers["stepfun"].(map[string]any)
	masked, _ := step["apiKey"].(string)
	if masked == "" || masked == "sk-live-secret-key" || !strings.Contains(masked, "****") {
		t.Fatalf("apiKey not masked: %q", masked)
	}

	// 原样回传掩码值：服务端应恢复真实 Key，而不是把掩码写进配置。
	step["label"] = "StepFun 2"
	resp, _ = env.postJSON("/api/upstream-quota/save", map[string]any{
		"providers": map[string]any{"stepfun": step},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	cfg = env.cfg.Current()
	if got := cfg.UpstreamQuota.Providers["stepfun"]; got == nil ||
		got.APIKey != "sk-live-secret-key" || got.Label != "StepFun 2" {
		t.Fatalf("masked secret not restored: %+v", got)
	}

	// 白名单：未知字段直接 400。
	resp, _ = env.postJSON("/api/upstream-quota/save", map[string]any{"unknownField": 1}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	// 旧 Node 的 xiaomimimo-plan + 未知 legacy id 不应阻断整页保存。
	resp, _ = env.postJSON("/api/upstream-quota/save", map[string]any{
		"providers": map[string]any{
			"xiaomimimo-plan": map[string]any{"enabled": false, "keySource": "inline", "apiKey": "tp-test"},
			"legacy-gone":     map[string]any{"enabled": false, "keySource": "inline", "apiKey": "sk-old"},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	cfg = env.cfg.Current()
	if cfg.UpstreamQuota.Providers["xiaomimimo-plan"] == nil || cfg.UpstreamQuota.Providers["legacy-gone"] == nil {
		t.Fatalf("legacy providers not persisted: %+v", cfg.UpstreamQuota.Providers)
	}

	// Snapshot / refresh(unknown id) / console-login(不支持的接入点 400)。
	resp, _ = env.get("/api/upstream-quota")
	mustStatus(t, resp, http.StatusOK)
	resp, _ = env.postJSON("/api/upstream-quota/refresh", map[string]any{"id": "nope"}, csrf)
	mustStatus(t, resp, http.StatusNotFound)
	resp, _ = env.postJSON("/api/upstream-quota/console-login/start", map[string]any{"id": "stepfun"}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
}

// ---------------------------------------------------------------------------
// data import / export / clear
// ---------------------------------------------------------------------------

func legacyImportData() map[string]any {
	return map[string]any{
		"users": map[string]any{
			"u1": map[string]any{
				"name":                "用户1",
				"totalInputTokens":    100,
				"totalOutputTokens":   50,
				"totalRequests":       2,
				"cacheCreationTokens": 10,
				"cacheReadTokens":     5,
				"lastActive":          "2026-01-02T00:00:00Z",
			},
		},
		"daily": map[string]any{
			"2026-01-02": map[string]any{
				"u1": map[string]any{
					"inputTokens": 100, "outputTokens": 50, "requests": 2,
					"cacheCreationTokens": 10, "cacheReadTokens": 5,
				},
			},
		},
		"models": map[string]any{
			"glm-4.5": map[string]any{"tokens": 150, "requests": 2},
		},
		"errors": []any{map[string]any{
			"time": "2026-01-02T00:00:00Z", "userName": "用户1", "userKey": "u1",
			"statusCode": 500, "error": "boom", "path": "/v1/messages", "model": "glm-4.5",
		}},
	}
}

func previewImport(t *testing.T, env *testEnv, csrf string, data map[string]any) map[string]any {
	t.Helper()
	resp, raw := env.postJSON("/api/data-import/preview", map[string]any{"data": data}, csrf)
	mustStatus(t, resp, http.StatusOK)
	return decodeMap(t, raw)
}

func TestWave4DataImportPreviewApplyConflict(t *testing.T) {
	env := newWave4Env(t)
	csrf := env.login()
	data := legacyImportData()

	preview := previewImport(t, env, csrf, data)
	hash, _ := preview["sourceHash"].(string)
	if len(hash) != 64 {
		t.Fatalf("sourceHash = %q", hash)
	}
	summary, _ := preview["summary"].(map[string]any)
	if fmt.Sprint(summary["users"]) != "1" || fmt.Sprint(summary["requests"]) != "2" {
		t.Fatalf("summary = %+v", summary)
	}
	sources, _ := preview["sourceProfiles"].([]any)
	if len(sources) != 1 {
		t.Fatalf("sourceProfiles = %+v", preview["sourceProfiles"])
	}
	if got := sources[0].(map[string]any)["suffix"]; got != "glm" {
		t.Fatalf("resolved source suffix = %v", got)
	}

	// merge 自动映射到默认方案 glm。
	resp, raw := env.postJSON("/api/data-import/apply", map[string]any{
		"mode": "merge", "data": data, "sourceHash": hash,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	var totalInput, requests int64
	if err := env.srv.db.QueryRow(
		"SELECT total_input, total_requests FROM users WHERE profile = 'glm' AND user_key = 'u1'",
	).Scan(&totalInput, &requests); err != nil {
		t.Fatalf("query imported user: %v", err)
	}
	if totalInput != 100 || requests != 2 {
		t.Fatalf("imported user = input %d requests %d", totalInput, requests)
	}
	var dailyInput int64
	if err := env.srv.db.QueryRow(
		"SELECT input_tokens FROM usage_daily WHERE profile = 'glm' AND date = '2026-01-02' AND user_key = 'u1'",
	).Scan(&dailyInput); err != nil {
		t.Fatalf("query imported daily: %v", err)
	}
	if dailyInput != 100 {
		t.Fatalf("daily input = %d", dailyInput)
	}

	// 同一 hash 再次导入 → 409；错误 hash → 400。
	resp, _ = env.postJSON("/api/data-import/apply", map[string]any{
		"mode": "merge", "data": data, "sourceHash": hash,
	}, csrf)
	mustStatus(t, resp, http.StatusConflict)
	resp, _ = env.postJSON("/api/data-import/apply", map[string]any{
		"mode": "merge", "data": data, "sourceHash": strings.Repeat("0", 64),
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	// replace 需要口令：用一份新数据拿到未使用过的指纹，确保走到口令校验而不是指纹校验。
	replaceData := legacyImportData()
	replaceData["users"].(map[string]any)["u2"] = map[string]any{
		"name": "用户2", "totalInputTokens": 7, "totalOutputTokens": 3, "totalRequests": 1,
	}
	replacePreview := previewImport(t, env, csrf, replaceData)
	replaceHash, _ := replacePreview["sourceHash"].(string)
	resp, _ = env.postJSON("/api/data-import/apply", map[string]any{
		"mode": "replace", "data": replaceData, "sourceHash": replaceHash,
	}, csrf)
	mustStatus(t, resp, http.StatusUnauthorized)

	// 导出：只读、形状与旧版一致。
	resp, raw = env.get("/api/data-export?profile=glm")
	mustStatus(t, resp, http.StatusOK)
	exported := decodeMap(t, raw)
	profiles := exported["profiles"].(map[string]any)
	glm, ok := profiles["glm"].(map[string]any)
	if !ok {
		t.Fatalf("export missing glm profile: %s", raw)
	}
	users := glm["users"].(map[string]any)
	u1, ok := users["u1"].(map[string]any)
	if !ok || fmt.Sprint(u1["totalInputTokens"]) != "100" {
		t.Fatalf("export users = %+v", users)
	}
}

func TestWave4DataClear(t *testing.T) {
	env := newWave4Env(t)
	csrf := env.login()

	// 先落一条数据，确认清理生效。
	if err := env.srv.store.RecordUsage(context.Background(), store.UsageEvent{
		Profile: "glm", UserKey: "u-clear", UserName: "待清空", Date: "2026-01-04",
		Hour: "10:00", Model: "glm-4.5", InputTokens: 1, OutputTokens: 1, Requests: 1,
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if err := env.srv.store.SetMeta(context.Background(), "k1", "v1"); err != nil {
		t.Fatalf("seed meta: %v", err)
	}

	resp, raw := env.postJSON("/api/data-clear", map[string]any{"password": "wrong"}, csrf)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d %s", resp.StatusCode, raw)
	}

	resp, raw = env.postJSON("/api/data-clear", map[string]any{"password": "s3cret"}, csrf)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("data-clear: %d %s", resp.StatusCode, raw)
	}

	for _, table := range requestDataTables {
		var count int64
		if err := env.srv.db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s still has %d rows", table, count)
		}
	}
	var metaCount int64
	if err := env.srv.db.QueryRow("SELECT COUNT(*) FROM kv_meta").Scan(&metaCount); err != nil {
		t.Fatalf("count kv_meta: %v", err)
	}
	if metaCount != 0 {
		t.Fatalf("kv_meta still has %d rows", metaCount)
	}

	cfg := env.cfg.Current()
	if len(cfg.Profiles) != 0 {
		t.Fatalf("config profiles not reset: %+v", cfg.Profiles)
	}
	if len(cfg.Users) != 0 {
		t.Fatalf("config users not reset: %+v", cfg.Users)
	}
	if cfg.Database.Driver != "sqlite" || cfg.Database.DSN == "" {
		t.Fatalf("infrastructure config lost: %+v", cfg.Database)
	}
	if cfg.Admin.PasswordHash == "" {
		t.Fatalf("admin credentials lost: %+v", cfg.Admin)
	}
}

// ---------------------------------------------------------------------------
// stats cleanup
// ---------------------------------------------------------------------------

func seedUsage(t *testing.T, env *testEnv, userKey, model string) {
	t.Helper()
	if err := env.srv.store.RecordUsage(context.Background(), store.UsageEvent{
		Profile: "glm", UserKey: userKey, UserName: userKey, Date: "2026-01-03",
		Hour: "11:30", Model: model, InputTokens: 10, OutputTokens: 5, Requests: 1,
		WeightedTokens: 15,
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
}

func TestWave4StatsCleanupAndDelete(t *testing.T) {
	env := newWave4Env(t)
	csrf := env.login()
	seedUsage(t, env, "u-clean", "glm-4.5")

	resp, raw := env.get("/api/stats-cleanup/list")
	mustStatus(t, resp, http.StatusOK)
	list := decodeMap(t, raw)
	users, _ := list["users"].([]any)
	found := false
	for _, item := range users {
		if m, ok := item.(map[string]any); ok && m["key"] == "u-clean" {
			found = true
			if m["existsInConfig"] != false {
				t.Fatalf("unexpected existsInConfig: %+v", m)
			}
		}
	}
	if !found {
		t.Fatalf("u-clean missing from stats-cleanup list: %s", raw)
	}

	resp, raw = env.postJSON("/api/stats-user/delete", map[string]any{"key": "u-clean"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	deleted := decodeMap(t, raw)["deleted"].(map[string]any)
	if fmt.Sprint(deleted["users"]) != "1" {
		t.Fatalf("deleted.users = %v", deleted["users"])
	}
	var left int64
	if err := env.srv.db.QueryRow("SELECT COUNT(*) FROM usage_daily WHERE user_key = 'u-clean'").Scan(&left); err != nil {
		t.Fatalf("count usage_daily: %v", err)
	}
	if left != 0 {
		t.Fatalf("usage_daily rows left = %d", left)
	}

	// 模型删除。
	seedUsage(t, env, "u-model", "glm-4.5")
	resp, raw = env.postJSON("/api/stats-model/delete", map[string]any{"model": "glm-4.5"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	deleted = decodeMap(t, raw)["deleted"].(map[string]any)
	if fmt.Sprint(deleted["usage_model"]) != "1" {
		t.Fatalf("deleted.usage_model = %v", deleted["usage_model"])
	}
	if err := env.srv.db.QueryRow("SELECT COUNT(*) FROM usage_model").Scan(&left); err != nil {
		t.Fatalf("count usage_model: %v", err)
	}
	if left != 0 {
		t.Fatalf("usage_model rows left = %d", left)
	}
}

// ---------------------------------------------------------------------------
// operator actions / point usage / profile test
// ---------------------------------------------------------------------------

func TestWave4OpsActions(t *testing.T) {
	env := newWave4Env(t)
	csrf := env.login()
	ctx := context.Background()

	if err := env.srv.store.InsertError(ctx, store.ErrorEvent{
		Profile: "glm", Time: "2026-01-05T00:00:00Z", UserName: "u", UserKey: "u-err",
		StatusCode: 500, Error: "boom", Path: "/v1/messages", Model: "glm-4.5",
	}); err != nil {
		t.Fatalf("seed error: %v", err)
	}
	if _, err := env.srv.db.Exec("INSERT INTO image_bridge_cache (hash, text, ts) VALUES (?,?,?)", "h1", "cache", 1); err != nil {
		t.Fatalf("seed image cache: %v", err)
	}

	resp, raw := env.postJSON("/api/clear-errors", map[string]any{}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if fmt.Sprint(decodeMap(t, raw)["cleared"]) != "1" {
		t.Fatalf("clear-errors body = %s", raw)
	}
	resp, raw = env.postJSON("/api/image-bridge/cache/clear", map[string]any{}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if fmt.Sprint(decodeMap(t, raw)["cleared"]) != "1" {
		t.Fatalf("image-bridge clear body = %s", raw)
	}
	for _, path := range []string{"/api/sticky/clear", "/api/rate-limit/clear", "/api/circuit-breaker-reset"} {
		resp, raw = env.postJSON(path, map[string]any{}, csrf)
		mustStatus(t, resp, http.StatusOK)
		if fmt.Sprint(decodeMap(t, raw)["cleared"]) != "0" {
			t.Fatalf("%s body = %s", path, raw)
		}
	}

	// point-usage
	if _, err := env.srv.db.Exec(
		"INSERT INTO point_usage (user_key, granularity, bucket_start, billing_weighted_tokens, requests, updated_at) VALUES (?,?,?,?,?,?)",
		"u-points", "day", "2026-01-06", 12345, 3, int64(1767225600000),
	); err != nil {
		t.Fatalf("seed point_usage: %v", err)
	}
	resp, raw = env.get("/api/point-usage?granularity=day&key=u-points")
	mustStatus(t, resp, http.StatusOK)
	var body struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode point-usage: %v body=%s", err, raw)
	}
	if len(body.Rows) != 1 {
		t.Fatalf("point-usage rows = %s", raw)
	}
	if ok, _ := decodeMap(t, raw)["ok"].(bool); !ok {
		t.Fatalf("point-usage ok = %s", raw)
	}
	if fmt.Sprint(body.Rows[0]["points"]) != "1.23" || fmt.Sprint(body.Rows[0]["requests"]) != "3" {
		t.Fatalf("point-usage row = %+v", body.Rows[0])
	}
	resp, _ = env.get("/api/point-usage?granularity=year")
	mustStatus(t, resp, http.StatusBadRequest)
}

func TestWave4ProfileTest(t *testing.T) {
	env := newWave4Env(t)
	csrf := env.login()

	var gotKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-api-key")
		if r.URL.Path != "/v1/messages" {
			t.Errorf("upstream path = %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"pong"}]}`)
	}))
	t.Cleanup(upstream.Close)

	if err := env.cfg.Update(context.Background(), func(c *config.Config) error {
		profile := c.Profiles["GLM"]
		profile.Upstream = upstream.URL
		profile.Users = map[string]*config.ProfileUser{"k1": {Key: "sk-test-key"}}
		return nil
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}

	resp, raw := env.postJSON("/api/profile/test", map[string]any{"profile": "glm"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	result := decodeMap(t, raw)
	if result["ok"] != true || fmt.Sprint(result["status"]) != "200" || result["model"] != "glm-4.5" {
		t.Fatalf("profile test result = %s", raw)
	}
	if gotKey != "sk-test-key" {
		t.Fatalf("upstream api key = %q", gotKey)
	}
	if strings.Contains(string(raw), "sk-test-key") {
		t.Fatalf("response leaked credential: %s", raw)
	}

	// 未知方案 → 404（不是 200）。
	resp, _ = env.postJSON("/api/profile/test", map[string]any{"profile": "nope"}, csrf)
	mustStatus(t, resp, http.StatusNotFound)
}
