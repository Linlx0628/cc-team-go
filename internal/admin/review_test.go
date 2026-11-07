package admin

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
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
	"cc-team-go/internal/review"
	"cc-team-go/migrations"
)

type reviewTestEnv struct {
	*testEnv
	db  *sql.DB
	svc *review.Service
}

// newReviewTestEnv builds a sqlite-backed admin server with a live review
// service pointed at a throwaway workspace.
func newReviewTestEnv(t *testing.T) *reviewTestEnv {
	t.Helper()

	cfg := config.Default()
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(t.TempDir(), "admin-review.db")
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
			Upstream:      "https://api.example.com/v1",
			AllowedModels: []string{"glm-4.5"},
		},
	}
	cfg.Users = map[string]*config.User{
		"jx-test":  {Username: "测试账号"},
		"jx-other": {Username: "其他人"},
	}
	cfg.DefaultProfileGroup = []string{"GLM"}
	workspace := t.TempDir()
	cfg.CodeReview.Enabled = true
	cfg.CodeReview.WorkspaceDir = workspace
	cfg.CodeReview.WebhookSecret = "test-secret"
	cfg.CodeReview.WebhookDebounceSeconds = 0

	cfgMgr := config.NewManager("", cfg)

	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	authMgr := auth.NewManager(sqlDB, dialect, cfgMgr)
	authMgr.SetClock(func() time.Time { return time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC) })
	if err := authMgr.Bootstrap(context.Background()); err != nil {
		t.Fatalf("bootstrap auth: %v", err)
	}

	rc := review.FromCodeReviewConfig(cfg.CodeReview, 6789)
	rc.Enabled = true
	rc.WorkspaceDir = workspace
	svc, err := review.New(review.Options{
		DB:         sqlDB,
		Dialect:    dialect,
		Config:     rc,
		ServerPort: 6789,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("new review service: %v", err)
	}

	staticDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(staticDir, "index.html"), []byte("<!doctype html><html></html>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}
	srv, err := New(Options{
		Config:    cfgMgr,
		DB:        sqlDB,
		Dialect:   dialect,
		Auth:      authMgr,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		StaticDir: staticDir,
		Review:    svc,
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
	return &reviewTestEnv{
		testEnv: &testEnv{t: t, srv: srv, cfg: cfgMgr, auth: authMgr, client: client, base: base},
		db:      sqlDB,
		svc:     svc,
	}
}

func (e *reviewTestEnv) rawRequest(method, path string, body []byte, headers map[string]string, csrf string) (*http.Response, []byte) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.base.String()+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatalf("new request %s %s: %v", method, path, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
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
		e.t.Fatalf("read body: %v", err)
	}
	return resp, raw
}

func (e *reviewTestEnv) createRepo(t *testing.T, csrf string, payload map[string]any) string {
	t.Helper()
	resp, raw := e.postJSON("/api/code-review/repos", payload, csrf)
	mustStatus(t, resp, http.StatusOK)
	m := decodeMap(t, raw)
	id, _ := m["id"].(string)
	if id == "" {
		t.Fatalf("created repo has no id: %s", raw)
	}
	return id
}

func githubSignature(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func runsTotal(t *testing.T, env *reviewTestEnv) int {
	t.Helper()
	resp, raw := env.get("/api/code-review/runs")
	mustStatus(t, resp, http.StatusOK)
	m := decodeMap(t, raw)
	total, _ := m["total"].(float64)
	return int(total)
}

func TestReviewSettingsAndReposCRUD(t *testing.T) {
	env := newReviewTestEnv(t)
	csrf := env.login()

	resp, raw := env.get("/api/code-review/settings")
	mustStatus(t, resp, http.StatusOK)
	settings := decodeMap(t, raw)
	if settings["enabled"] != true {
		t.Fatalf("settings.enabled = %v, want true", settings["enabled"])
	}
	if settings["hasWebhookSecret"] != true {
		t.Fatalf("settings.hasWebhookSecret = %v, want true", settings["hasWebhookSecret"])
	}

	resp, _ = env.postJSON("/api/code-review/settings", map[string]any{
		"maxParallelJobs":  3,
		"dailyTokenBudget": 1234,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if got := env.cfg.Current().CodeReview.MaxParallelJobs; got != 3 {
		t.Fatalf("maxParallelJobs = %d, want 3", got)
	}
	if got := env.cfg.Current().CodeReview.DailyTokenBudget; got != 1234 {
		t.Fatalf("dailyTokenBudget = %d, want 1234", got)
	}

	repoID := env.createRepo(t, csrf, map[string]any{
		"name":        "demo",
		"source":      "remote",
		"url":         "https://git.example.com/team/demo.git",
		"branch":      "main",
		"pushTrigger": true,
		"apiTrigger":  true,
	})

	resp, raw = env.get("/api/code-review/repos")
	mustStatus(t, resp, http.StatusOK)
	repos, _ := decodeMap(t, raw)["repos"].([]any)
	if len(repos) != 1 {
		t.Fatalf("repos length = %d, want 1", len(repos))
	}
	first, _ := repos[0].(map[string]any)
	if first["id"] != repoID {
		t.Fatalf("repo id = %v, want %s", first["id"], repoID)
	}

	// Legacy alias used by the Vue SPA: same repo, renamed.
	resp, _ = env.postJSON("/api/code-review/repos/save", map[string]any{"id": repoID, "name": "demo-renamed"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if got := env.cfg.Current().CodeReview.Repos[0].Name; got != "demo-renamed" {
		t.Fatalf("repo name = %q, want demo-renamed", got)
	}

	// Invalid remote URL is rejected.
	resp, _ = env.postJSON("/api/code-review/repos", map[string]any{
		"name": "bad", "source": "remote", "url": "file:///etc/passwd",
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.request(http.MethodDelete, "/api/code-review/repos?id="+repoID, nil, "", csrf)
	mustStatus(t, resp, http.StatusOK)
	if got := len(env.cfg.Current().CodeReview.Repos); got != 0 {
		t.Fatalf("repos after delete = %d, want 0", got)
	}
}

func TestReviewRunsListDetailResolveDismiss(t *testing.T) {
	env := newReviewTestEnv(t)
	csrf := env.login()
	repoID := env.createRepo(t, csrf, map[string]any{
		"name":        "demo",
		"source":      "remote",
		"url":         "https://git.example.com/team/demo.git",
		"branch":      "main",
		"apiTrigger":  true,
		"pushTrigger": false,
	})

	enq, err := env.svc.Enqueue(context.Background(), repoID, review.EnqueueOptions{
		Trigger: review.TriggerManual,
		Actor:   "tester",
		Branch:  "main",
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if enq.RunID == 0 {
		t.Fatalf("enqueue returned empty run id")
	}

	resp, raw := env.get("/api/code-review/runs?repo=" + repoID + "&limit=10")
	mustStatus(t, resp, http.StatusOK)
	list := decodeMap(t, raw)
	if total, _ := list["total"].(float64); int(total) != 1 {
		t.Fatalf("runs total = %v, want 1", list["total"])
	}
	rows, _ := list["rows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("rows length = %d, want 1", len(rows))
	}
	row, _ := rows[0].(map[string]any)
	if row["status"] != "queued" {
		t.Fatalf("row status = %v, want queued", row["status"])
	}

	resp, raw = env.get(fmt.Sprintf("/api/code-review/runs/%d", enq.RunID))
	mustStatus(t, resp, http.StatusOK)
	detail := decodeMap(t, raw)
	run, _ := detail["run"].(map[string]any)
	if run["id"] == nil {
		t.Fatalf("detail missing run: %s", raw)
	}

	insert := env.srv.d.Rebind(`INSERT INTO code_review_comments (run_id, repo_id, idx, path, content) VALUES (?, ?, ?, ?, ?)`)
	res, err := env.db.Exec(insert, enq.RunID, repoID, 0, "internal/app.go", "这里可能是空指针")
	if err != nil {
		t.Fatalf("insert comment: %v", err)
	}
	commentID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("comment id: %v", err)
	}
	finish := env.srv.d.Rebind(`UPDATE code_review_runs SET status = 'success', comments_count = 1, finished_at = ? WHERE id = ?`)
	if _, err := env.db.Exec(finish, time.Now().UTC().Format(time.RFC3339), enq.RunID); err != nil {
		t.Fatalf("finish run: %v", err)
	}

	resp, raw = env.postJSON(fmt.Sprintf("/api/code-review/runs/%d/resolve", enq.RunID), map[string]any{"resolved": true}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if got := env.cfg.Current(); got == nil {
		t.Fatal("config missing")
	}

	// Dismissing without a reason is rejected.
	resp, _ = env.postJSON(fmt.Sprintf("/api/code-review/comment/%d/dismiss", commentID), map[string]any{"dismissed": true}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, raw = env.postJSON(fmt.Sprintf("/api/code-review/comment/%d/dismiss", commentID), map[string]any{
		"dismissed": true,
		"reason":    "历史代码，本次不改",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	comment, _ := decodeMap(t, raw)["comment"].(map[string]any)
	if comment["dismissed"] != true {
		t.Fatalf("comment.dismissed = %v, want true", comment["dismissed"])
	}
}

func TestReviewWebhookHMACAndIdempotency(t *testing.T) {
	env := newReviewTestEnv(t)
	csrf := env.login()
	repoID := env.createRepo(t, csrf, map[string]any{
		"name":        "demo",
		"source":      "remote",
		"url":         "https://git.example.com/team/demo.git",
		"branch":      "main",
		"pushTrigger": true,
	})

	payload, _ := json.Marshal(map[string]any{
		"ref":   "refs/heads/main",
		"after": strings.Repeat("a", 40),
		"repository": map[string]any{
			"clone_url": "https://git.example.com/team/demo.git",
		},
	})
	signature := githubSignature("test-secret", payload)
	headers := map[string]string{
		"Content-Type":        "application/json",
		"X-GitHub-Event":      "push",
		"X-GitHub-Delivery":   "delivery-1",
		"X-Hub-Signature-256": signature,
	}

	// Missing platform header is a 400.
	resp, _ := env.rawRequest(http.MethodPost, "/api/code-review/push", payload, map[string]string{"Content-Type": "application/json"}, "")
	mustStatus(t, resp, http.StatusBadRequest)

	// Wrong signature is a 403.
	bad := map[string]string{
		"Content-Type":        "application/json",
		"X-GitHub-Event":      "push",
		"X-Hub-Signature-256": "sha256=deadbeef",
	}
	resp, _ = env.rawRequest(http.MethodPost, "/api/code-review/push", payload, bad, "")
	mustStatus(t, resp, http.StatusForbidden)

	resp, raw := env.rawRequest(http.MethodPost, "/api/code-review/push", payload, headers, "")
	mustStatus(t, resp, http.StatusAccepted)
	first := decodeMap(t, raw)
	if first["triggered"] != true {
		t.Fatalf("webhook triggered = %v, want true (%s)", first["triggered"], raw)
	}

	// Replaying the same delivery id must not enqueue a second run.
	resp, raw = env.rawRequest(http.MethodPost, "/api/code-review/push", payload, headers, "")
	mustStatus(t, resp, http.StatusAccepted)
	results, _ := decodeMap(t, raw)["results"].([]any)
	if len(results) != 1 {
		t.Fatalf("results length = %d, want 1", len(results))
	}
	entry, _ := results[0].(map[string]any)
	if entry["deduped"] != true {
		t.Fatalf("replayed delivery deduped = %v, want true (%s)", entry["deduped"], raw)
	}
	if got := runsTotal(t, env); got != 1 {
		t.Fatalf("runs total after replay = %d, want 1", got)
	}

	// Branch mismatch is ignored with 200.
	otherBranch, _ := json.Marshal(map[string]any{
		"ref":        "refs/heads/dev",
		"after":      strings.Repeat("b", 40),
		"repository": map[string]any{"clone_url": "https://git.example.com/team/demo.git"},
	})
	otherHeaders := map[string]string{
		"Content-Type":        "application/json",
		"X-GitHub-Event":      "push",
		"X-Hub-Signature-256": githubSignature("test-secret", otherBranch),
	}
	resp, _ = env.rawRequest(http.MethodPost, "/api/code-review/push", otherBranch, otherHeaders, "")
	mustStatus(t, resp, http.StatusOK)
	if got := runsTotal(t, env); got != 1 {
		t.Fatalf("runs total after branch mismatch = %d, want 1", got)
	}
	_ = repoID
}

func TestReviewMemberPermissions(t *testing.T) {
	env := newReviewTestEnv(t)
	csrf := env.login()
	repoID := env.createRepo(t, csrf, map[string]any{
		"name":        "demo",
		"source":      "remote",
		"url":         "https://git.example.com/team/demo.git",
		"branch":      "main",
		"apiTrigger":  true,
		"pushTrigger": false,
	})

	body := []byte(fmt.Sprintf(`{"repo":%q}`, repoID))

	// No key at all.
	resp, _ := env.rawRequest(http.MethodPost, "/api/code-review/trigger", body, nil, "")
	mustStatus(t, resp, http.StatusUnauthorized)

	// Valid member key, but not on the repo's member list.
	resp, _ = env.rawRequest(http.MethodPost, "/api/code-review/trigger", body, map[string]string{
		"Authorization": "Bearer jx-test",
	}, "")
	mustStatus(t, resp, http.StatusForbidden)

	// Add the member, then the trigger is accepted.
	resp, _ = env.postJSON("/api/code-review/repos/save", map[string]any{
		"id":      repoID,
		"members": []string{"jx-test"},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	resp, _ = env.rawRequest(http.MethodPost, "/api/code-review/trigger", body, map[string]string{
		"Authorization": "Bearer jx-test",
	}, "")
	mustStatus(t, resp, http.StatusAccepted)

	// The member view lists the repo it now owns.
	resp, raw := env.rawRequest(http.MethodGet, "/api/my-review", nil, map[string]string{
		"Authorization": "Bearer jx-test",
	}, "")
	mustStatus(t, resp, http.StatusOK)
	view := decodeMap(t, raw)
	repos, _ := view["repos"].([]any)
	if len(repos) != 1 {
		t.Fatalf("my-review repos = %d, want 1 (%s)", len(repos), raw)
	}

	// Unknown key is 401.
	resp, _ = env.rawRequest(http.MethodGet, "/api/my-review", nil, map[string]string{
		"Authorization": "Bearer jx-nope",
	}, "")
	mustStatus(t, resp, http.StatusUnauthorized)
}

func TestReviewUnavailableWithoutService(t *testing.T) {
	env := newTestEnv(t)
	_ = env.login()

	resp, raw := env.get("/api/code-review/runs")
	mustStatus(t, resp, http.StatusServiceUnavailable)
	if code, _ := decodeMap(t, raw)["code"].(string); code != "code_review_unavailable" {
		t.Fatalf("error code = %q, want code_review_unavailable (%s)", code, raw)
	}

	resp, _ = env.get("/api/code-review/repos")
	mustStatus(t, resp, http.StatusOK) // settings/CRUD still works without a service
}
