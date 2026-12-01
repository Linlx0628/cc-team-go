package admin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/state"
	"cc-team-go/migrations"
)

type testEnv struct {
	t      *testing.T
	srv    *Server
	cfg    *config.Manager
	auth   *auth.Manager
	client *http.Client
	base   *url.URL
}

// newTestEnv builds a sqlite-backed admin server with a seeded profile, two
// global users and a schedule group.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	cfg := config.Default()
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(t.TempDir(), "admin.db")
	cfg.Server.TrustProxyHeaders = false
	cfg.Admin.Username = "admin"
	cfg.Admin.SessionTTLHours = 24
	hash, err := auth.HashPassword("s3cret")
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	cfg.Admin.PasswordHash = hash
	cfg.Profiles = map[string]*config.Profile{
		"GLM": {
			Name:          "GLM",
			Suffix:        "glm",
			Protocol:      config.ProtocolAnthropic,
			IsDefault:     true,
			Upstream:      "https://user:secret@api.example.com/v1?api_key=sk-real",
			AllowedModels: []string{"glm-4.5"},
			QuotaPool:     "GLM",
		},
		"Kimi": {
			Name:          "Kimi",
			Suffix:        "kimi",
			Protocol:      config.ProtocolAnthropic,
			Upstream:      "https://api.moonshot.cn/v1",
			AllowedModels: []string{"kimi-k2"},
			QuotaPool:     "GLM",
		},
	}
	cfg.Users = map[string]*config.User{
		"jx-test": {Username: "测试账号"},
		"jx-old":  {Username: "old", Disabled: true},
	}
	cfg.DefaultProfileGroup = []string{"GLM", "Kimi"}
	cfg.QuotaPools = map[string]*config.QuotaPool{
		"GLM": {Label: "GLM", Users: map[string]*config.QuotaPoolUser{}},
	}
	cfg.ScheduleGroups = map[string]map[string]*config.ScheduleGroup{
		"anthropic": {
			"day": {Protocol: config.ProtocolAnthropic, Members: []string{"GLM", "Kimi"}},
		},
	}
	cfg.ScheduleRules = map[string][]config.ScheduleRule{
		"anthropic": {{Days: []int{1, 2, 3, 4, 5}, Start: "09:00", End: "18:00", Group: "day"}},
	}
	cfg.ScheduleOverride = map[string]*config.ScheduleOverride{}

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save test config: %v", err)
	}
	cfgMgr := config.NewManager(cfgPath, cfg)

	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	authMgr := auth.NewManager(sqlDB, dialect, cfgMgr)
	fixed := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	authMgr.SetClock(func() time.Time { return fixed })
	if err := authMgr.Bootstrap(context.Background()); err != nil {
		t.Fatalf("bootstrap auth: %v", err)
	}

	staticDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<!doctype html><html><body>cc-team admin</body></html>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(staticDir, "assets"), 0o755); err != nil {
		t.Fatalf("mkdir assets: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staticDir, "assets", "app-abc12345.js"), []byte("console.log(1)"), 0o644); err != nil {
		t.Fatalf("write asset: %v", err)
	}

	srv, err := New(Options{
		Config:    cfgMgr,
		DB:        sqlDB,
		Dialect:   dialect,
		Auth:      authMgr,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:       func() time.Time { return fixed },
		StaticDir: staticDir,
		State:     state.NewMemory("admin:"),
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	base, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse base url: %v", err)
	}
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
	return &testEnv{t: t, srv: srv, cfg: cfgMgr, auth: authMgr, client: client, base: base}
}

func (e *testEnv) request(method, path string, body []byte, contentType, csrf string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.base.String()+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("do request %s %s: %v", method, path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		e.t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return resp, raw
}

func (e *testEnv) get(path string) (*http.Response, []byte) {
	e.t.Helper()
	return e.request(http.MethodGet, path, nil, "", "")
}

func (e *testEnv) postJSON(path string, payload any, csrf string) (*http.Response, []byte) {
	e.t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		e.t.Fatalf("marshal payload: %v", err)
	}
	return e.request(http.MethodPost, path, raw, "application/json", csrf)
}

func (e *testEnv) postForm(path string, values url.Values) (*http.Response, []byte) {
	e.t.Helper()
	return e.request(http.MethodPost, path, []byte(values.Encode()), "application/x-www-form-urlencoded", "")
}

func (e *testEnv) cookie(name string) string {
	e.t.Helper()
	for _, cookie := range e.client.Jar.Cookies(e.base) {
		if cookie.Name == name {
			return cookie.Value
		}
	}
	return ""
}

func (e *testEnv) login() string {
	e.t.Helper()
	resp, raw := e.postJSON("/api/login", map[string]any{"password": "s3cret"}, "")
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("login status = %d body=%s", resp.StatusCode, raw)
	}
	csrf := e.cookie("tm_csrf")
	if csrf == "" {
		e.t.Fatalf("csrf cookie not set")
	}
	return csrf
}

func mustStatus(t *testing.T, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("status = %d, want %d", resp.StatusCode, want)
	}
}

func decodeMap(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode JSON %q: %v", string(raw), err)
	}
	return out
}

func TestLoginSessionLogout(t *testing.T) {
	env := newTestEnv(t)

	resp, raw := env.get("/api/session")
	mustStatus(t, resp, http.StatusOK)
	session := decodeMap(t, raw)
	if session["authenticated"] != false || session["authDisabled"] != false {
		t.Fatalf("unexpected anonymous session: %v", session)
	}

	resp, _ = env.postJSON("/api/login", map[string]any{"password": "wrong"}, "")
	mustStatus(t, resp, http.StatusUnauthorized)

	csrf := env.login()

	resp, raw = env.get("/api/session")
	mustStatus(t, resp, http.StatusOK)
	session = decodeMap(t, raw)
	if session["authenticated"] != true || session["username"] != "admin" {
		t.Fatalf("unexpected authenticated session: %v", session)
	}

	resp, _ = env.request(http.MethodPost, "/api/settings", []byte(`{"proxy":{"maxRetries":4}}`), "application/json", "wrong-token")
	mustStatus(t, resp, http.StatusForbidden)

	resp, _ = env.postJSON("/api/settings", map[string]any{"proxy": map[string]any{"maxRetries": 4}}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if got := env.cfg.Current().Proxy.MaxRetries; got != 4 {
		t.Fatalf("maxRetries = %d, want 4", got)
	}

	resp, _ = env.request(http.MethodPost, "/api/logout", nil, "", "")
	mustStatus(t, resp, http.StatusOK)
	resp, raw = env.get("/api/session")
	mustStatus(t, resp, http.StatusOK)
	if decodeMap(t, raw)["authenticated"] != false {
		t.Fatalf("session still authenticated after logout")
	}
}

func TestSettingsViewMasksSecrets(t *testing.T) {
	env := newTestEnv(t)
	env.login()

	resp, raw := env.get("/api/settings")
	mustStatus(t, resp, http.StatusOK)
	body := string(raw)
	for _, leaked := range []string{"sk-real", ":secret@", "s3cret", "user:secret"} {
		if strings.Contains(body, leaked) {
			t.Fatalf("settings leaked %q: %s", leaked, body)
		}
	}
	if !strings.Contains(body, "****") {
		t.Fatalf("settings did not mask any credential: %s", body)
	}

	view := decodeMap(t, raw)
	if view["authDisabled"] != false || view["username"] != "admin" {
		t.Fatalf("missing top-level auth fields: %v", view)
	}
	settings, ok := view["settings"].(map[string]any)
	if !ok {
		t.Fatalf("missing settings object")
	}
	profiles, ok := view["profiles"].(map[string]any)
	if !ok || profiles["GLM"] == nil {
		t.Fatalf("missing profiles")
	}
	glm := profiles["GLM"].(map[string]any)
	upstream, _ := glm["upstream"].(string)
	if !strings.Contains(upstream, "****") || strings.Contains(upstream, "sk-real") {
		t.Fatalf("profile upstream not masked: %q", upstream)
	}
	dbView, _ := settings["database"].(map[string]any)
	if dsn, _ := dbView["dsn"].(string); dsn != "" && !strings.Contains(dsn, "****") {
		t.Fatalf("database dsn not masked: %q", dsn)
	}
}

func TestSettingsSaveJSONFormAndClamp(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, raw := env.postJSON("/api/settings", map[string]any{
		"proxy": map[string]any{"maxRetries": 6, "retryDelay": 300, "timeout": 1},
		"notifier": map[string]any{
			"enabled":           true,
			"serverchanSendKey": "SCT123456789ABC",
			"feishuWebhook":     "https://open.feishu.cn/hook/abc",
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if ok, _ := decodeMap(t, raw)["ok"].(bool); !ok {
		t.Fatalf("settings save did not return ok: %s", raw)
	}
	cfg := env.cfg.Current()
	if cfg.Proxy.MaxRetries != 6 || cfg.Proxy.RetryDelay != 300 {
		t.Fatalf("proxy not applied: %+v", cfg.Proxy)
	}
	if cfg.Proxy.Timeout != 10000 {
		t.Fatalf("proxy timeout not clamped: %d", cfg.Proxy.Timeout)
	}
	if !cfg.Notifier.Enabled || cfg.Notifier.ServerchanSendKey != "SCT123456789ABC" {
		t.Fatalf("notifier not applied: %+v", cfg.Notifier)
	}

	// The secret must not be echoed back by the read endpoint.
	_, raw = env.get("/api/settings")
	if strings.Contains(string(raw), "SCT123456789ABC") {
		t.Fatalf("settings GET leaked the serverchan key")
	}

	// Masked values round-trip without overwriting the stored secret.
	resp, _ = env.postJSON("/api/settings", map[string]any{
		"notifier": map[string]any{"serverchanSendKey": "****"},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if got := env.cfg.Current().Notifier.ServerchanSendKey; got != "SCT123456789ABC" {
		t.Fatalf("masked key overwritten: %q", got)
	}

	// Form variant: success is a 302 back to the settings page.
	form := url.Values{}
	form.Set("_csrf", csrf)
	form.Set("proxy.maxRetries", "7")
	form.Set("defaultProfileGroup", "GLM,Kimi")
	resp, _ = env.postForm("/api/settings-save", form)
	mustStatus(t, resp, http.StatusFound)
	if loc := resp.Header.Get("Location"); loc != "/settings?saved=1" {
		t.Fatalf("redirect = %q", loc)
	}
	if got := env.cfg.Current().Proxy.MaxRetries; got != 7 {
		t.Fatalf("form maxRetries = %d", got)
	}
	if got := env.cfg.Current().DefaultProfileGroup; len(got) != 2 || got[0] != "GLM" {
		t.Fatalf("form defaultProfileGroup = %v", got)
	}
}

func TestProfileCRUDExportImport(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, raw := env.postJSON("/api/profile/save", map[string]any{
		"name":          "NewPro",
		"protocol":      "anthropic",
		"upstream":      "https://api.example.org/v1",
		"allowedModels": []string{"m1"},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if created, _ := decodeMap(t, raw)["created"].(bool); !created {
		t.Fatalf("expected created=true: %s", raw)
	}
	saved := env.cfg.Current().Profiles["NewPro"]
	if saved == nil || saved.Suffix != "newpro" {
		t.Fatalf("profile not saved: %+v", saved)
	}
	if !containsString(env.cfg.Current().DefaultProfileGroup, "NewPro") {
		t.Fatalf("new profile not added to the default group")
	}

	// Partial update keeps fields that were not sent.
	resp, _ = env.postJSON("/api/profile/save", map[string]any{
		"name":            "NewPro",
		"suffix":          "newpro2",
		"dailyTokenLimit": 12345,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	saved = env.cfg.Current().Profiles["NewPro"]
	if saved.Suffix != "newpro2" || saved.Upstream != "https://api.example.org/v1" || saved.DailyTokenLimit != 12345 {
		t.Fatalf("partial update lost fields: %+v", saved)
	}

	resp, raw = env.get("/api/profile/export?profile=NewPro")
	mustStatus(t, resp, http.StatusOK)
	code, _ := decodeMap(t, raw)["code"].(string)
	if code == "" {
		t.Fatalf("export did not return a code")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(code)
	if err != nil {
		t.Fatalf("decode share code: %v", err)
	}
	if !strings.Contains(string(decoded), `"cc-team-profile"`) {
		t.Fatalf("share code format missing: %s", decoded)
	}

	resp, raw = env.postJSON("/api/profile/import", map[string]any{
		"code":   code,
		"name":   "Imported",
		"suffix": "imported",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	imported := env.cfg.Current().Profiles["Imported"]
	if imported == nil || imported.Upstream != "https://api.example.org/v1" {
		t.Fatalf("import failed: %+v", imported)
	}

	resp, _ = env.postJSON("/api/profile/import", map[string]any{"code": code, "name": "Imported"}, csrf)
	mustStatus(t, resp, http.StatusConflict)

	resp, _ = env.postJSON("/api/profile/rename", map[string]any{"name": "Imported", "newName": "Imported2"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if env.cfg.Current().Profiles["Imported2"] == nil || env.cfg.Current().Profiles["Imported"] != nil {
		t.Fatalf("rename did not move the profile key")
	}

	resp, _ = env.postJSON("/api/profile/default", map[string]any{"name": "Imported2", "protocol": "anthropic"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	cfg := env.cfg.Current()
	if !cfg.Profiles["Imported2"].IsDefault || cfg.DefaultProfileGroup[0] != "Imported2" {
		t.Fatalf("default not applied: %v", cfg.DefaultProfileGroup)
	}

	resp, raw = env.postJSON("/api/profile/clone", map[string]any{"name": "GLM"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if env.cfg.Current().Profiles["GLM-copy"] == nil {
		t.Fatalf("clone not created: %s", raw)
	}
	if users := env.cfg.Current().Profiles["GLM-copy"].Users; users != nil {
		t.Fatalf("clone copied members: %v", users)
	}

	resp, _ = env.postJSON("/api/profile/delete", map[string]any{"name": "Imported2"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if env.cfg.Current().Profiles["Imported2"] != nil {
		t.Fatalf("delete did not remove the profile")
	}
	resp, _ = env.postJSON("/api/profile/delete", map[string]any{"name": "nope"}, csrf)
	mustStatus(t, resp, http.StatusNotFound)
}

func TestGlobalUserSaveDelete(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, raw := env.postJSON("/api/global-user/save", map[string]any{
		"users": map[string]any{
			"jx-1": "Alice",
			"jx-2": map[string]any{"username": "Bob", "expiresAt": "2030-01-02", "superUser": true},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	cfg := env.cfg.Current()
	if len(cfg.Users) != 2 || cfg.Users["jx-2"] == nil || !cfg.Users["jx-2"].SuperUser {
		t.Fatalf("users not replaced: %+v", cfg.Users)
	}
	if cfg.Users["jx-2"].ExpiresAt == nil || *cfg.Users["jx-2"].ExpiresAt != "2030-01-02" {
		t.Fatalf("expiresAt not parsed: %+v", cfg.Users["jx-2"])
	}

	resp, _ = env.postJSON("/api/global-user/save", map[string]any{
		"profileSuffix": "glm",
		"profileUsers":  map[string]any{"jx-1": map[string]any{"disabled": true}},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if member := env.cfg.Current().Profiles["GLM"].Users["jx-1"]; member == nil || !member.Disabled {
		t.Fatalf("profile member not saved: %+v", member)
	}

	resp, _ = env.postJSON("/api/global-user/save", map[string]any{
		"profileSuffix": "glm",
		"profileUsers":  map[string]any{"jx-404": map[string]any{}},
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.postJSON("/api/global-user/delete", map[string]any{"key": "jx-1"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	cfg = env.cfg.Current()
	if cfg.Users["jx-1"] != nil || cfg.Profiles["GLM"].Users["jx-1"] != nil {
		t.Fatalf("delete left references behind")
	}
	resp, _ = env.postJSON("/api/global-user/delete", map[string]any{"key": "jx-404"}, csrf)
	mustStatus(t, resp, http.StatusNotFound)
	_ = raw
}

func TestAuditLog(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, _ := env.postJSON("/api/settings", map[string]any{"proxy": map[string]any{"maxRetries": 5}}, csrf)
	mustStatus(t, resp, http.StatusOK)
	resp, _ = env.postJSON("/api/global-user/save", map[string]any{"users": map[string]any{"jx-1": "Alice"}}, csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, raw := env.get("/api/audit-log?limit=50&category=admin")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	total, _ := body["total"].(float64)
	rows, _ := body["rows"].([]any)
	if total < 2 || len(rows) == 0 {
		t.Fatalf("audit rows missing: %s", raw)
	}
	row, _ := rows[0].(map[string]any)
	for _, key := range []string{"id", "time", "actor", "action", "target", "detail", "ip", "category"} {
		if _, exists := row[key]; !exists {
			t.Fatalf("audit row missing %q: %v", key, row)
		}
	}
	if row["actor"] != "admin" || row["category"] != "admin" {
		t.Fatalf("unexpected audit row: %v", row)
	}

	resp, _ = env.get("/api/audit-log?category=bogus")
	mustStatus(t, resp, http.StatusBadRequest)
}

func TestStaticFallback(t *testing.T) {
	env := newTestEnv(t)

	resp, raw := env.get("/dashboard")
	mustStatus(t, resp, http.StatusOK)
	if !strings.Contains(string(raw), "cc-team admin") {
		t.Fatalf("index fallback missing: %s", raw)
	}
	if resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("index cache-control = %q", resp.Header.Get("Cache-Control"))
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatalf("index has no ETag")
	}

	req, _ := http.NewRequest(http.MethodGet, env.base.String()+"/dashboard", nil)
	req.Header.Set("If-None-Match", etag)
	notModified, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("etag request: %v", err)
	}
	_ = notModified.Body.Close()
	if notModified.StatusCode != http.StatusNotModified {
		t.Fatalf("etag status = %d", notModified.StatusCode)
	}

	resp, _ = env.get("/assets/app-abc12345.js")
	mustStatus(t, resp, http.StatusOK)
	if cache := resp.Header.Get("Cache-Control"); !strings.Contains(cache, "max-age=604800") {
		t.Fatalf("asset cache-control = %q", cache)
	}

	resp, raw = env.get("/api/does-not-exist")
	mustStatus(t, resp, http.StatusNotFound)
	if !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("unknown API did not return JSON error: %s", raw)
	}

	resp, _ = env.get("/health")
	mustStatus(t, resp, http.StatusNotFound)
}

func TestUnauthenticatedWritesRejected(t *testing.T) {
	env := newTestEnv(t)
	for _, path := range []string{"/api/profile/save", "/api/global-user/save", "/api/settings"} {
		resp, _ := env.postJSON(path, map[string]any{}, "")
		mustStatus(t, resp, http.StatusUnauthorized)
	}
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
