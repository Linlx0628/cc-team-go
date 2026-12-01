package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/state"
)

// adminTestNow is the fixed clock installed by newTestEnv: 2026-11-06 02:00 UTC
// (= 10:00 Beijing).
var adminTestNow = time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)

func seedRateLimited(t *testing.T, env *testEnv, profile string, resumeAt time.Time) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"resumeAtMs": resumeAt.UnixMilli(), "source": "upstream"})
	if err != nil {
		t.Fatalf("marshal rate window: %v", err)
	}
	env.srv.st.Set(context.Background(), state.Key("rlstate", profile), string(raw), time.Hour)
}

func readRateWindow(t *testing.T, env *testEnv, profile string) adminRateWindow {
	t.Helper()
	raw, ok := env.srv.st.Get(context.Background(), state.Key("rlstate", profile))
	if !ok {
		t.Fatalf("rate window for %s missing", profile)
	}
	var win adminRateWindow
	if err := json.Unmarshal([]byte(raw), &win); err != nil {
		t.Fatalf("decode rate window: %v", err)
	}
	return win
}

func TestRateLimitOverrideSuccess(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()
	seedRateLimited(t, env, "GLM", adminTestNow.Add(time.Hour))

	resp, raw := env.postJSON("/api/rate-limit/override", map[string]any{
		"suffix": "glm",
		"until":  "2026-11-06 12:00",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	body := decodeMap(t, raw)
	if body["ok"] != true || body["profile"] != "GLM" || body["suffix"] != "glm" || body["source"] != "manual" {
		t.Fatalf("body = %#v", body)
	}
	wantUntil := time.Date(2026, 11, 6, 12, 0, 0, 0, biztime.Location)
	if got, ok := body["resumeAt"].(float64); !ok || int64(got) != wantUntil.UnixMilli() {
		t.Fatalf("resumeAt = %v, want %d", body["resumeAt"], wantUntil.UnixMilli())
	}

	win := readRateWindow(t, env, "GLM")
	if win.ResumeAtMS != wantUntil.UnixMilli() {
		t.Fatalf("stored resumeAtMs = %d, want %d", win.ResumeAtMS, wantUntil.UnixMilli())
	}
	if win.Source != "manual" {
		t.Fatalf("stored source = %q, want manual", win.Source)
	}

	var audits int
	if err := env.srv.db.QueryRow("SELECT COUNT(*) FROM audit_log WHERE action = ?", "ratelimit.override").Scan(&audits); err != nil {
		t.Fatalf("query audit_log: %v", err)
	}
	if audits != 1 {
		t.Fatalf("audit rows = %d, want 1", audits)
	}
}

func TestRateLimitOverrideRejectsNotLimited(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, raw := env.postJSON("/api/rate-limit/override", map[string]any{
		"suffix": "glm",
		"until":  "2026-11-06 12:00",
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
	if body := decodeMap(t, raw); body["code"] != "not_rate_limited" {
		t.Fatalf("body = %#v", body)
	}
	if _, ok := env.srv.st.Get(context.Background(), state.Key("rlstate", "GLM")); ok {
		t.Fatal("rejected override must not write a rate window")
	}
}

func TestRateLimitOverrideRejectsUnknownSuffix(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()
	seedRateLimited(t, env, "GLM", adminTestNow.Add(time.Hour))

	resp, raw := env.postJSON("/api/rate-limit/override", map[string]any{
		"suffix": "nope",
		"until":  "2026-11-06 12:00",
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
	if body := decodeMap(t, raw); body["code"] != "invalid_suffix" {
		t.Fatalf("body = %#v", body)
	}
}

func TestRateLimitOverrideRejectsInvalidUntil(t *testing.T) {
	cases := []struct{ name, until string }{
		{"bad format", "2026/11/06 12:00"},
		{"calendar overflow", "2026-02-30 12:00"},
		{"hour overflow", "2026-11-06 25:00"},
		{"past", "2026-11-06 09:00"},
		{"equal to now", "2026-11-06 10:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			csrf := env.login()
			seedRateLimited(t, env, "GLM", adminTestNow.Add(time.Hour))

			resp, raw := env.postJSON("/api/rate-limit/override", map[string]any{
				"suffix": "glm",
				"until":  tc.until,
			}, csrf)
			mustStatus(t, resp, http.StatusBadRequest)
			if body := decodeMap(t, raw); body["code"] != "invalid_until" {
				t.Fatalf("body = %#v", body)
			}
			// The seeded upstream window must survive a rejected manual override.
			win := readRateWindow(t, env, "GLM")
			if win.Source != "upstream" {
				t.Fatalf("stored source = %q, want upstream", win.Source)
			}
		})
	}
}

func TestRateLimitOverrideRequiresCSRF(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	seedRateLimited(t, env, "GLM", adminTestNow.Add(time.Hour))

	resp, raw := env.postJSON("/api/rate-limit/override", map[string]any{
		"suffix": "glm",
		"until":  "2026-11-06 12:00",
	}, "")
	mustStatus(t, resp, http.StatusForbidden)
	if body := decodeMap(t, raw); body["error"] != "missing csrf token" {
		t.Fatalf("body = %#v", body)
	}
}

func TestRateLimitOverrideISO8601(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()
	seedRateLimited(t, env, "GLM", adminTestNow.Add(time.Hour))

	resp, raw := env.postJSON("/api/rate-limit/override", map[string]any{
		"suffix": "glm",
		"until":  "2026-11-06T04:30:00Z",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	want := time.Date(2026, 11, 6, 4, 30, 0, 0, time.UTC).UnixMilli()
	if got, ok := body["resumeAt"].(float64); !ok || int64(got) != want {
		t.Fatalf("resumeAt = %v, want %d", body["resumeAt"], want)
	}
}
