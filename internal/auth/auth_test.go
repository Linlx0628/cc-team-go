package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/migrations"
)

func testManager(t *testing.T) (*Manager, *config.Manager, *sql.DB, func()) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(dir, "auth.db")

	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.Migrate(context.Background(), sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	hash, err := HashPassword("s3cret")
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	cfg.Admin.PasswordHash = hash
	cfg.Admin.Username = "admin"
	cfg.Admin.SessionTTLHours = 24
	cfgMgr := config.NewManager("", cfg)
	mgr := NewManager(sqlDB, dialect, cfgMgr)
	mgr.SetClock(func() time.Time { return time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC) })
	cleanup := func() { _ = sqlDB.Close() }
	return mgr, cfgMgr, sqlDB, cleanup
}

func TestPasswordHashRoundtrip(t *testing.T) {
	hash, err := HashPassword("hunter2")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "scrypt$16384$8$1$") {
		t.Fatalf("unexpected format: %s", hash)
	}
	if !VerifyPassword(hash, "hunter2") {
		t.Fatal("correct password rejected")
	}
	if VerifyPassword(hash, "wrong") {
		t.Fatal("wrong password accepted")
	}
	if VerifyPassword("garbage", "hunter2") {
		t.Fatal("malformed hash accepted")
	}
}

func TestSessionLifecycle(t *testing.T) {
	mgr, _, _, cleanup := testManager(t)
	defer cleanup()
	ctx := context.Background()

	s, err := mgr.Create(ctx, "127.0.0.1", "test-agent")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(s.Token) != 64 || len(s.CSRF) != 64 {
		t.Fatalf("token/csrf not 32 bytes hex: %d/%d", len(s.Token), len(s.CSRF))
	}
	got, err := mgr.Get(ctx, s.Token)
	if err != nil || got.Username != "admin" {
		t.Fatalf("get: %v %+v", err, got)
	}
	if err := mgr.Revoke(ctx, s.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Get(ctx, s.Token); err != ErrUnauthorized {
		t.Fatalf("expected unauthorized after revoke, got %v", err)
	}
}

func TestSessionExpiry(t *testing.T) {
	mgr, _, _, cleanup := testManager(t)
	defer cleanup()
	ctx := context.Background()
	s, err := mgr.Create(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Jump past the 24h TTL.
	mgr.SetClock(func() time.Time { return time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC) })
	if _, err := mgr.Get(ctx, s.Token); err != ErrUnauthorized {
		t.Fatalf("expected expired session, got %v", err)
	}
}

func TestVerifyPasswordLegacyPlaintext(t *testing.T) {
	cfg := config.Default()
	cfg.DashboardPassword = "legacy-pass"
	cfg.Admin.PasswordHash = ""
	mgr := &Manager{cfg: config.NewManager("", cfg)}
	if !mgr.VerifyPassword("legacy-pass") {
		t.Fatal("legacy plaintext rejected")
	}
	if mgr.VerifyPassword("nope") {
		t.Fatal("wrong legacy password accepted")
	}
}

func TestLoginHandler(t *testing.T) {
	mgr, _, _, cleanup := testManager(t)
	defer cleanup()

	login := mgr.LoginHandler()
	wrong := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"bad"}`))
	wrong.RemoteAddr = "10.0.0.1:1234"
	rec := httptest.NewRecorder()
	login(rec, wrong)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d", rec.Code)
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["attemptsRemaining"].(float64) != 4 {
		t.Fatalf("attemptsRemaining = %v", body["attemptsRemaining"])
	}

	ok := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"s3cret"}`))
	ok.RemoteAddr = "10.0.0.1:1234"
	rec = httptest.NewRecorder()
	login(rec, ok)
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d body=%s", rec.Code, rec.Body.String())
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("expected 2 cookies, got %d", len(cookies))
	}
	// Successful login resets the IP bucket.
	if wait, allowed := mgr.loginAllowed("10.0.0.1"); !allowed {
		t.Fatalf("bucket not reset, wait=%v", wait)
	}
}

func TestLoginRateLimit(t *testing.T) {
	mgr, _, _, cleanup := testManager(t)
	defer cleanup()
	login := mgr.LoginHandler()
	for i := 0; i < maxLoginAttempts; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"bad"}`))
		req.RemoteAddr = "10.0.0.2:9999"
		rec := httptest.NewRecorder()
		login(rec, req)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"password":"s3cret"}`))
	req.RemoteAddr = "10.0.0.2:9999"
	rec := httptest.NewRecorder()
	login(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header")
	}
}

func TestCSRFMiddleware(t *testing.T) {
	mgr, _, _, cleanup := testManager(t)
	defer cleanup()

	var sess *Session
	handler := mgr.Middleware(mgr.RequireCSRF(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess = SessionFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})))

	req := httptest.NewRequest(http.MethodPost, "/api/settings-save", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d", rec.Code)
	}

	s, err := mgr.Create(context.Background(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Valid session but missing CSRF token.
	req = httptest.NewRequest(http.MethodPost, "/api/settings-save", strings.NewReader("{}"))
	req.AddCookie(&http.Cookie{Name: TokenCookie, Value: s.Token})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing csrf status = %d", rec.Code)
	}

	// Header token accepted.
	req = httptest.NewRequest(http.MethodPost, "/api/settings-save", strings.NewReader("{}"))
	req.AddCookie(&http.Cookie{Name: TokenCookie, Value: s.Token})
	req.Header.Set("X-CSRF-Token", s.CSRF)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid csrf status = %d body=%s", rec.Code, rec.Body.String())
	}
	if sess == nil || sess.Token != s.Token {
		t.Fatal("session not injected into context")
	}
}

func TestAuthenticateMember(t *testing.T) {
	expired := "2020-01-01T00:00:00Z"
	future := time.Now().Add(24 * time.Hour).Format(time.RFC3339)
	cfg := config.Default()
	cfg.Users = map[string]*config.User{
		"jx-super":    {Username: "root", SuperUser: true, ExpiresAt: &future},
		"jx-disabled": {Username: "off", Disabled: true},
		"jx-expired":  {Username: "old", ExpiresAt: &expired},
	}
	m, ok := AuthenticateMember(cfg, "jx-super")
	if !ok || !m.Super || m.Name != "root" {
		t.Fatalf("super key rejected: %+v %v", m, ok)
	}
	if _, ok := AuthenticateMember(cfg, "jx-disabled"); ok {
		t.Fatal("disabled key accepted")
	}
	if _, ok := AuthenticateMember(cfg, "jx-expired"); ok {
		t.Fatal("expired key accepted")
	}
	if _, ok := AuthenticateMember(cfg, "jx-missing"); ok {
		t.Fatal("unknown key accepted")
	}
}

func TestExtractVirtualKey(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Authorization", "Bearer jx-abc")
	if got := ExtractVirtualKey(req); got != "jx-abc" {
		t.Fatalf("bearer = %q", got)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("x-api-key", "jx-xyz")
	if got := ExtractVirtualKey(req); got != "jx-xyz" {
		t.Fatalf("x-api-key = %q", got)
	}
	req = httptest.NewRequest(http.MethodPost, "/my-usage?key=jx-q", nil)
	if got := ExtractVirtualKey(req); got != "jx-q" {
		t.Fatalf("query = %q", got)
	}
}
