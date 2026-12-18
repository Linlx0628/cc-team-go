package member

import (
	"bytes"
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
	"cc-team-go/internal/store"
	"cc-team-go/migrations"
)

// These tests exercise the member HTTP surface end-to-end against a real
// migrated SQLite database (the same path as production sqlite deployments).
// They intentionally cover the contracts the task asked for: authentication,
// the my-usage section whitelist, check-in idempotency, quota-request limits,
// preferred-profile switches, notification read state and review visibility.

const (
	keyAlice    = "jx-alice-0000000000000001"
	keyPoints   = "jx-points-000000000000002"
	keyCarol    = "jx-carol-0000000000000003"
	keyDisabled = "jx-disabled-000000000000004"
	keyExpired  = "jx-expired-0000000000000005"
)

func i64(v int64) *int64    { return &v }
func strp(v string) *string { return &v }

func baseConfig() *config.Config {
	member := func() *config.ProfileUser { return &config.ProfileUser{Key: "sk-real"} }
	p1 := &config.Profile{
		Name: "方案一", Suffix: "p1", Protocol: config.ProtocolAnthropic,
		Users: map[string]*config.ProfileUser{
			keyAlice: member(), keyPoints: member(), keyCarol: member(),
			keyDisabled: member(), keyExpired: member(),
		},
		AllowedModels:  []string{"m1"},
		PointsEligible: true,
		QuotaPool:      "pool-a",
	}
	p2 := &config.Profile{
		Name: "方案二", Suffix: "p2", Protocol: config.ProtocolResponses,
		Users:          map[string]*config.ProfileUser{keyPoints: member()},
		AllowedModels:  []string{"m2"},
		PointsEligible: true,
	}
	return &config.Config{
		Users: map[string]*config.User{
			keyAlice:    {Username: "Alice"},
			keyPoints:   {Username: "Points"},
			keyCarol:    {Username: "Carol"},
			keyDisabled: {Username: "Disabled", Disabled: true},
			keyExpired:  {Username: "Expired", ExpiresAt: strp("2020-01-01T00:00:00Z")},
		},
		Profiles:     map[string]*config.Profile{"p1": p1, "p2": p2},
		QuotaPools:   map[string]*config.QuotaPool{"pool-a": {Label: "池A", DailyTokenLimit: i64(1000000)}},
		CheckIn:      config.CheckInConfig{Enabled: true, MinTokens: 10, MaxTokens: 10, PointMinPoints: 10, PointMaxPoints: 10},
		QuotaRequest: config.QuotaRequestConfig{Enabled: true, WeeklyLimit: 3},
		PointSettings: config.PointSettings{
			DefaultPeriod: "month", AllowSelfSelect: true, CacheReadFactor: 0.1, CacheWriteFactor: 0.01,
		},
		PointBudgets: map[string]*config.PointBudget{
			keyPoints: {Enabled: true, BudgetPoints: 1000, Period: "month", BillingFactor: 1},
		},
		CodeReview: config.CodeReviewConfig{
			Enabled: true,
			Repos: []*config.ReviewRepo{
				{ID: "r1", Name: "仓库一", Enabled: true, Members: []string{keyAlice}},
				{ID: "r2", Name: "仓库二", Enabled: true, Members: []string{keyCarol}},
			},
		},
	}
}

type testEnv struct {
	srv   *Server
	st    *store.Store
	sqlDB *sql.DB
	mgr   *config.Manager
}

func newTestEnv(t *testing.T, mutate func(*config.Config)) *testEnv {
	t.Helper()
	dir := t.TempDir()
	sqlDB, d, err := db.Open(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(dir, "test.db")})
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, d, migrations.FS); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	st := store.New(sqlDB, d)
	st.Logf = t.Logf
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = st.Shutdown(ctx)
	})
	cfg := baseConfig()
	if mutate != nil {
		mutate(cfg)
	}
	mgr := config.NewManager("", cfg)
	return &testEnv{srv: New(Options{Config: mgr, Store: st, Logger: nil}), st: st, sqlDB: sqlDB, mgr: mgr}
}

// do issues a JSON request with the virtual key and decodes the JSON response.
func (e *testEnv) do(t *testing.T, method, path, key string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec, out
}

func count(t *testing.T, sqlDB *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := sqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func exec(t *testing.T, sqlDB *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := sqlDB.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func seedPointRequest(t *testing.T, e *testEnv, key, day, model string, billing int64) {
	t.Helper()
	now := time.Now().UnixMilli()
	exec(t, e.sqlDB, `INSERT INTO point_requests
		(user_key, day, created_at, profile, model, protocol, client, input_tokens, output_tokens,
		 cache_read_tokens, cache_creation_tokens, weighted_tokens, billing_weighted_tokens, point_rate, turn_kind, duration_ms, reasoning_effort)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key, day, now, "p1", model, "anthropic", "claude-cli",
		1000, 500, 0, 0, 1500, billing, 1.0, "user", 120, "high")
	exec(t, e.sqlDB, `INSERT INTO request_logs
		(user_key, day, created_at, profile, model, protocol, client, turn_kind, points_mode, reasoning_effort,
		 input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, weighted_tokens,
		 billing_weighted_tokens, point_rate, duration_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		key, day, now, "p1", model, "anthropic", "claude-cli", "user", 1, "high",
		1000, 500, 0, 0, 1500, billing, 1.0, 120)
}

func TestAuthFailures(t *testing.T) {
	e := newTestEnv(t, nil)

	if rec, body := e.do(t, http.MethodGet, "/api/my-usage", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key: got %d body %v", rec.Code, body)
	} else if body["code"] != "member_unauthorized" {
		t.Fatalf("no key: unexpected body %v", body)
	}
	if rec, _ := e.do(t, http.MethodGet, "/api/my-usage", "jx-not-a-key", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key: got %d", rec.Code)
	}
	if rec, body := e.do(t, http.MethodGet, "/api/my-usage", keyDisabled, nil); rec.Code != http.StatusForbidden || body["code"] != "member_disabled" {
		t.Fatalf("disabled key: got %d %v", rec.Code, body)
	}
	if rec, body := e.do(t, http.MethodGet, "/api/my-usage", keyExpired, nil); rec.Code != http.StatusForbidden || body["code"] != "member_expired" {
		t.Fatalf("expired key: got %d %v", rec.Code, body)
	}
	// Unique prefix of >= 8 characters resolves to the full key.
	if rec, _ := e.do(t, http.MethodGet, "/api/my-usage", keyAlice[:12], nil); rec.Code != http.StatusOK {
		t.Fatalf("prefix key: got %d", rec.Code)
	}
}

func TestMyUsageSections(t *testing.T) {
	e := newTestEnv(t, nil)

	if rec, _ := e.do(t, http.MethodGet, "/api/my-usage?section=bogus", keyAlice, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bogus section: got %d", rec.Code)
	}
	if rec, body := e.do(t, http.MethodGet, "/api/my-usage", keyAlice, nil); rec.Code != http.StatusOK {
		t.Fatalf("overview: got %d %v", rec.Code, body)
	} else if body["section"] != "overview" {
		t.Fatalf("default section: %v", body["section"])
	} else if _, ok := body["today"]; !ok {
		t.Fatalf("overview missing today: %v", body)
	}
	if rec, _ := e.do(t, http.MethodGet, "/api/my-usage?protocol=xxx", keyAlice, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad protocol: got %d", rec.Code)
	}
	if rec, _ := e.do(t, http.MethodGet, "/api/my-usage?profile=p2", keyAlice, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign profile: got %d", rec.Code)
	}

	// points section for a member without a point budget.
	if rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=points", keyAlice, nil); rec.Code != http.StatusOK {
		t.Fatalf("points: got %d", rec.Code)
	} else if pts, _ := body["pointsSection"].(map[string]any); pts["enabled"] != false {
		t.Fatalf("points should be disabled: %v", pts)
	}

	// rates exposes the profile/model matrix.
	if rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=rates", keyAlice, nil); rec.Code != http.StatusOK {
		t.Fatalf("rates: got %d", rec.Code)
	} else {
		rates, _ := body["rates"].([]any)
		if len(rates) != 1 {
			t.Fatalf("rates len = %d", len(rates))
		}
		row := rates[0].(map[string]any)
		if row["suffix"] != "p1" || row["quotaPool"] != "pool-a" {
			t.Fatalf("rate row: %v", row)
		}
		models, _ := row["models"].([]any)
		if len(models) == 0 {
			t.Fatalf("rate row has no models")
		}
	}

	// requests section: available in both billing modes (unified request_logs).
	if rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=requests", keyAlice, nil); rec.Code != http.StatusOK {
		t.Fatalf("requests: got %d", rec.Code)
	} else if reqs, _ := body["requests"].(map[string]any); reqs["enabled"] != true || reqs["billingMode"] != "quota" {
		t.Fatalf("quota requests should be enabled in quota mode: %v", reqs)
	}

	sections := []string{"sessions", "leaderboard", "review", "notify", "agent"}
	for _, section := range sections {
		rec, body := e.do(t, http.MethodGet, "/api/my-usage?section="+section, keyAlice, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d %v", section, rec.Code, body)
		}
	}
	if rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=review", keyAlice, nil); rec.Code == http.StatusOK {
		rv, _ := body["review"].(map[string]any)
		if rv["available"] != true {
			t.Fatalf("review should be available: %v", rv)
		}
	}
}

func TestMyUsageRequestsForPointsMember(t *testing.T) {
	e := newTestEnv(t, nil)
	day := todayDate()
	seedPointRequest(t, e, keyPoints, day, "m1", 12345)
	seedPointRequest(t, e, keyPoints, day, "m2", 1000)

	rec, body := e.do(t, http.MethodGet, "/api/my-usage/requests", keyPoints, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("requests: got %d %v", rec.Code, body)
	}
	if body["enabled"] != true {
		t.Fatalf("requests should be enabled: %v", body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("items = %d", len(items))
	}
	// Newest first (cursor is id DESC): 1000 billing tokens = 0.1 point
	// (1 point = 10000 billing-weighted tokens).
	first := items[0].(map[string]any)
	if first["points"] != 0.1 {
		t.Fatalf("points = %v", first["points"])
	}
	second := items[1].(map[string]any)
	if second["points"] != 1.23 {
		t.Fatalf("second points = %v", second["points"])
	}
	if body["total"].(float64) != 2 {
		t.Fatalf("total = %v", body["total"])
	}
	if body["retentionDays"].(float64) != 90 {
		t.Fatalf("retention = %v", body["retentionDays"])
	}
	// Cursor: limit=1 returns one row plus nextBeforeId.
	rec, body = e.do(t, http.MethodGet, "/api/my-usage/requests?limit=1", keyPoints, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cursor page: got %d", rec.Code)
	}
	items, _ = body["items"].([]any)
	if len(items) != 1 || body["hasMore"] != true {
		t.Fatalf("cursor page: items=%d hasMore=%v", len(items), body["hasMore"])
	}
	next, ok := body["nextBeforeId"].(float64)
	if !ok || next <= 0 {
		t.Fatalf("nextBeforeId = %v", body["nextBeforeId"])
	}
	rec, body = e.do(t, http.MethodGet, "/api/my-usage/requests?beforeId="+itoa(int64(next)), keyPoints, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("second page: got %d", rec.Code)
	}
	items, _ = body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("second page items = %d", len(items))
	}
}

func TestCheckinIdempotentQuotaMode(t *testing.T) {
	e := newTestEnv(t, nil)
	rec, body := e.do(t, http.MethodGet, "/api/checkin/status", keyAlice, nil)
	if rec.Code != http.StatusOK || body["checkedInToday"] != false {
		t.Fatalf("status: %d %v", rec.Code, body)
	}
	rec, body = e.do(t, http.MethodPost, "/api/checkin", keyAlice, nil)
	if rec.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("checkin: %d %v", rec.Code, body)
	}
	if body["mode"] != "quota" || body["amount"].(float64) != 10 {
		t.Fatalf("checkin body: %v", body)
	}
	if pools, _ := body["pools"].([]any); len(pools) != 1 || pools[0] != "池A" {
		t.Fatalf("pools = %v", body["pools"])
	}
	rec, body = e.do(t, http.MethodPost, "/api/checkin", keyAlice, nil)
	if rec.Code != http.StatusBadRequest || body["ok"] != false {
		t.Fatalf("second checkin: %d %v", rec.Code, body)
	}
	if !strings.Contains(body["reason"].(string), "已签到") {
		t.Fatalf("second checkin reason: %v", body["reason"])
	}
	if n := count(t, e.sqlDB, "SELECT COUNT(*) FROM check_ins WHERE user_key = ?", keyAlice); n != 1 {
		t.Fatalf("check_ins rows = %d", n)
	}
	if n := count(t, e.sqlDB, "SELECT COALESCE(SUM(bonus),0) FROM quota_daily_ops WHERE user_key = ? AND pool = 'pool-a'", keyAlice); n != 10 {
		t.Fatalf("bonus = %d", n)
	}
}

func TestCheckinIdempotentPointsMode(t *testing.T) {
	e := newTestEnv(t, nil)
	rec, body := e.do(t, http.MethodPost, "/api/checkin", keyPoints, nil)
	if rec.Code != http.StatusOK || body["mode"] != "points" {
		t.Fatalf("point checkin: %d %v", rec.Code, body)
	}
	if body["amount"].(float64) != 10 || body["billingWeighted"].(float64) != 100000 {
		t.Fatalf("point checkin body: %v", body)
	}
	if rec, _ := e.do(t, http.MethodPost, "/api/checkin", keyPoints, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("second point checkin: %d", rec.Code)
	}
	if n := count(t, e.sqlDB, "SELECT COUNT(*) FROM point_check_ins WHERE user_key = ?", keyPoints); n != 1 {
		t.Fatalf("point_check_ins rows = %d", n)
	}
}

func TestQuotaRequestRules(t *testing.T) {
	e := newTestEnv(t, nil)

	// Points mode rejects add-quota requests outright.
	if rec, body := e.do(t, http.MethodPost, "/api/quota-request", keyPoints, map[string]any{"reason": "x", "pool": "pool-a"}); rec.Code != http.StatusConflict {
		t.Fatalf("points mode request: %d %v", rec.Code, body)
	}
	// Unknown pool / unlimited pool rejected, then the happy path.
	if rec, _ := e.do(t, http.MethodPost, "/api/quota-request", keyAlice, map[string]any{"reason": "x", "pool": "nope"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown pool: %d", rec.Code)
	}
	rec, body := e.do(t, http.MethodPost, "/api/quota-request", keyAlice, map[string]any{"reason": " 扩容申请 ", "pool": "pool-a"})
	if rec.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("request: %d %v", rec.Code, body)
	}
	if id, _ := body["id"].(float64); id <= 0 {
		t.Fatalf("request id = %v", body["id"])
	}
	// Same day, second request is rejected.
	rec, body = e.do(t, http.MethodPost, "/api/quota-request", keyAlice, map[string]any{"reason": "again", "pool": "pool-a"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(body["reason"].(string), "每天限 1 次") {
		t.Fatalf("daily limit: %d %v", rec.Code, body)
	}
	// Weekly handled limit (counts requests already processed this week).
	now := isoMillis(time.Now())
	// created_at yesterday (so the daily limit does not fire) but handled_at
	// inside the current week (so the weekly cap does).
	yesterday := isoMillis(time.Now().Add(-24 * time.Hour))
	for i := 0; i < 3; i++ {
		exec(t, e.sqlDB, `INSERT INTO quota_requests (user_key, username, reason, amount, status, admin_note, created_at, handled_at, pool)
			VALUES (?,?,?,?,?,?,?,?,?)`, keyCarol, "Carol", "old", 1000, "approved", "", yesterday, now, "pool-a")
	}
	rec, body = e.do(t, http.MethodPost, "/api/quota-request", keyCarol, map[string]any{"reason": "x", "pool": "pool-a"})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(body["reason"].(string), "每周上限") {
		t.Fatalf("weekly limit: %d %v", rec.Code, body)
	}
	// Status endpoint reports the history and remaining quota.
	rec, body = e.do(t, http.MethodGet, "/api/quota-request", keyAlice, nil)
	if rec.Code != http.StatusOK || body["todaySubmitted"] != true {
		t.Fatalf("status: %d %v", rec.Code, body)
	}
	rec, body = e.do(t, http.MethodGet, "/api/quota-requests?mine=1", keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("history: %d", rec.Code)
	}
	if items, _ := body["items"].([]any); len(items) != 1 {
		t.Fatalf("history items = %v", body["items"])
	}
}

func TestQuotaRequestUnlimitedPoolRejected(t *testing.T) {
	e := newTestEnv(t, func(cfg *config.Config) {
		cfg.QuotaPools["pool-a"].DailyTokenLimit = nil
	})
	rec, body := e.do(t, http.MethodPost, "/api/quota-request", keyAlice, map[string]any{"reason": "x", "pool": "pool-a"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(body["reason"].(string), "不限量") {
		t.Fatalf("unlimited pool: %d %v", rec.Code, body)
	}
}

func TestPreferredProfile(t *testing.T) {
	e := newTestEnv(t, func(cfg *config.Config) {
		p1 := cfg.Profiles["p1"]
		p1.PointModelRates = map[string]config.ModelRate{
			"m1": {Peak: 1.5, OffPeak: 0.8},
			"m9": {Peak: 2}, // off-peak unset → profile default
		}
		p1.PointPeakRate, p1.PointOffPeakRate = 1.2, 0.6
		cfg.ProfilePointLimits = map[string]*config.ProfilePointLimit{
			"方案一": {Total: &config.PointCap{Enabled: true, Points: 500, Period: "week"}},
		}
	})
	planRow := func(body map[string]any, suffix string) map[string]any {
		plans, _ := body["plans"].(map[string]any)
		for _, proto := range []string{"anthropic", "responses"} {
			rows, _ := plans[proto].([]any)
			for _, raw := range rows {
				if row, _ := raw.(map[string]any); row["suffix"] == suffix {
					return row
				}
			}
		}
		t.Fatalf("plan %q missing from %v", suffix, plans)
		return nil
	}
	// Points member: the pool's daily limit is never enforced, so it must not be
	// surfaced; the per-model rates and the plan-wide point cap are what apply.
	_, body := e.do(t, http.MethodGet, "/api/my-preferred-profile", keyPoints, nil)
	row := planRow(body, "p1")
	if row["limit"] != float64(0) || row["userLimit"] != float64(0) {
		t.Fatalf("points member must not see pool limits: limit=%v userLimit=%v", row["limit"], row["userLimit"])
	}
	rateRows, _ := row["modelRates"].([]any)
	if len(rateRows) != 2 {
		t.Fatalf("modelRates = %v", row["modelRates"])
	}
	rates := make([]map[string]any, 0, 2)
	for _, raw := range rateRows {
		r, _ := raw.(map[string]any)
		rates = append(rates, r)
	}
	if rates[0]["model"] != "m1" || rates[1]["model"] != "m9" {
		t.Fatalf("modelRates order = %v", row["modelRates"])
	}
	if rates[0]["peak"] != 1.5 || rates[0]["offPeak"] != 0.8 {
		t.Fatalf("m1 rate = %v", rates[0])
	}
	// m9 has only a peak entry; billing (points.Rate) does NOT fall back to the
	// profile default for a configured model — the unset side is ×1.
	if rates[1]["peak"] != 2.0 || rates[1]["offPeak"] != 1.0 {
		t.Fatalf("m9 rate = %v", rates[1])
	}
	def, _ := row["pointDefault"].(map[string]any)
	if def["set"] != true || def["peak"] != 1.2 || def["offPeak"] != 0.6 {
		t.Fatalf("pointDefault = %v", row["pointDefault"])
	}
	cap, _ := row["pointCap"].(map[string]any)
	if cap["scope"] != "total" || cap["points"] != 500.0 || cap["period"] != "week" {
		t.Fatalf("pointCap = %v", row["pointCap"])
	}
	// p2 has no model rates and no cap: nothing to show rather than ×1.00 noise.
	row = planRow(body, "p2")
	if row["modelRates"] != nil || row["pointCap"] != nil {
		t.Fatalf("p2 should carry no model rates / cap: %v %v", row["modelRates"], row["pointCap"])
	}
	// Quota-pool member keeps the legacy pool limit and gets no points fields.
	_, body = e.do(t, http.MethodGet, "/api/my-preferred-profile", keyAlice, nil)
	row = planRow(body, "p1")
	if row["limit"] != float64(1000000) {
		t.Fatalf("quota member should still see pool limit: %v", row["limit"])
	}
	if _, ok := row["modelRates"]; ok {
		t.Fatalf("quota member must not receive points-only fields: %v", row)
	}

	// Members without a point budget cannot pick a preferred profile.
	if rec, body := e.do(t, http.MethodPost, "/api/my-preferred-profile", keyAlice, map[string]any{"protocol": "anthropic", "suffix": "p1"}); rec.Code != http.StatusConflict {
		t.Fatalf("no points: %d %v", rec.Code, body)
	}
	// Points member: happy path.
	rec, body := e.do(t, http.MethodPost, "/api/my-preferred-profile", keyPoints, map[string]any{"protocol": "anthropic", "suffix": "p1"})
	if rec.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("set preferred: %d %v", rec.Code, body)
	}
	rec, body = e.do(t, http.MethodGet, "/api/my-preferred-profile", keyPoints, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get preferred: %d", rec.Code)
	}
	pref, _ := body["preferred"].(map[string]any)
	if pref["anthropic"] != "p1" {
		t.Fatalf("preferred = %v", pref)
	}
	// Validation branches.
	if rec, _ := e.do(t, http.MethodPost, "/api/my-preferred-profile", keyPoints, map[string]any{"protocol": "bogus", "suffix": "p1"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad protocol: %d", rec.Code)
	}
	if rec, _ := e.do(t, http.MethodPost, "/api/my-preferred-profile", keyPoints, map[string]any{"protocol": "anthropic", "suffix": "nope"}); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign suffix: %d", rec.Code)
	}
	if rec, _ := e.do(t, http.MethodPost, "/api/my-preferred-profile", keyPoints, map[string]any{"protocol": "anthropic", "suffix": "p2"}); rec.Code != http.StatusForbidden {
		t.Fatalf("protocol mismatch: %d", rec.Code)
	}
	// Clearing restores the automatic choice.
	if rec, body := e.do(t, http.MethodPost, "/api/my-preferred-profile", keyPoints, map[string]any{"protocol": "anthropic", "suffix": ""}); rec.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("clear preferred: %d %v", rec.Code, body)
	}
}

func TestPreferredProfileSelfSelectDisabled(t *testing.T) {
	e := newTestEnv(t, func(cfg *config.Config) { cfg.PointSettings.AllowSelfSelect = false })
	rec, body := e.do(t, http.MethodPost, "/api/my-preferred-profile", keyPoints, map[string]any{"protocol": "anthropic", "suffix": "p1"})
	if rec.Code != http.StatusForbidden || body["code"] != "self_select_disabled" {
		t.Fatalf("self select disabled: %d %v", rec.Code, body)
	}
}

func TestNotificationsReadState(t *testing.T) {
	e := newTestEnv(t, nil)
	now := isoMillis(time.Now())
	exec(t, e.sqlDB, `INSERT INTO notifications (title, content, target_type, target_keys, status, created_at, published_at, notice_type)
		VALUES (?,?,?,?,?,?,?,?)`, "系统公告", "正文 **加粗**", "all", "[]", "published", now, now, "notice")
	exec(t, e.sqlDB, `INSERT INTO notifications (title, content, target_type, target_keys, status, created_at, published_at, notice_type)
		VALUES (?,?,?,?,?,?,?,?)`, "别人的公告", "正文", "users", `["`+keyCarol+`"]`, "published", now, now, "notice")

	rec, body := e.do(t, http.MethodGet, "/api/my-notifications", keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d", rec.Code)
	}
	if body["unread"].(float64) != 1 {
		t.Fatalf("unread = %v", body["unread"])
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d", len(items))
	}
	// poll=1 strips bodies but keeps the unread count.
	rec, body = e.do(t, http.MethodGet, "/api/my-notifications?poll=1", keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("poll: %d", rec.Code)
	}
	slim, _ := body["items"].([]any)
	if len(slim) != 1 {
		t.Fatalf("poll items = %d", len(slim))
	}
	if slim[0].(map[string]any)["content"] != "" {
		t.Fatalf("poll should not include content: %v", slim[0])
	}
	// Detail by id and 404 for a foreign id.
	id := int64(items[0].(map[string]any)["id"].(float64))
	rec, body = e.do(t, http.MethodGet, "/api/my-notifications?id="+itoa(id), keyAlice, nil)
	if rec.Code != http.StatusOK || body["item"] == nil {
		t.Fatalf("detail: %d %v", rec.Code, body)
	}
	if rec, _ := e.do(t, http.MethodGet, "/api/my-notifications?id=99999", keyAlice, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign detail: %d", rec.Code)
	}
	// Mark all read.
	rec, body = e.do(t, http.MethodPost, "/api/my-notifications/read", keyAlice, map[string]any{"all": true})
	if rec.Code != http.StatusOK || body["marked"].(float64) != 1 {
		t.Fatalf("read: %d %v", rec.Code, body)
	}
	rec, body = e.do(t, http.MethodGet, "/api/my-notifications", keyAlice, nil)
	if body["unread"].(float64) != 0 {
		t.Fatalf("unread after read = %v", body["unread"])
	}
	if n := count(t, e.sqlDB, "SELECT COUNT(*) FROM notification_reads WHERE user_key = ?", keyAlice); n != 1 {
		t.Fatalf("read rows = %d", n)
	}
}

func TestNotifySaveMergeSemantics(t *testing.T) {
	e := newTestEnv(t, nil)
	rec, body := e.do(t, http.MethodPost, "/api/my-notify", keyAlice, map[string]any{
		"enabled": true, "feishuWebhook": "https://hook", "email": "a@b.c",
	})
	if rec.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("save: %d %v", rec.Code, body)
	}
	prefs, _ := body["prefs"].(map[string]any)
	if prefs["feishuWebhook"] != "https://hook" || prefs["email"] != "a@b.c" {
		t.Fatalf("prefs = %v", prefs)
	}
	// null clears one field and keeps the other.
	rec, body = e.do(t, http.MethodPost, "/api/my-notify", keyAlice, map[string]any{"feishuWebhook": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("clear: %d", rec.Code)
	}
	prefs, _ = body["prefs"].(map[string]any)
	if prefs["feishuWebhook"] != "" || prefs["email"] != "a@b.c" {
		t.Fatalf("after clear: %v", prefs)
	}
	// Absent field keeps the stored value.
	_, self := e.do(t, http.MethodGet, "/api/my-notify", keyAlice, nil)
	prefs, _ = self["prefs"].(map[string]any)
	if prefs["email"] != "a@b.c" {
		t.Fatalf("get prefs = %v", prefs)
	}
}

func TestReviewVisibility(t *testing.T) {
	e := newTestEnv(t, nil)
	now := isoMillis(time.Now())
	insertRun := func(repo, status string) int64 {
		res, err := e.sqlDB.Exec(`INSERT INTO code_review_runs (repo_id, repo_name, trigger, branch, status, comments_count, files_reviewed, created_at)
			VALUES (?,?,?,?,?,?,?,?)`, repo, repo, "manual", "main", status, 2, 3, now)
		if err != nil {
			t.Fatalf("insert run: %v", err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	okRun := insertRun("r1", "success")
	hiddenRun := insertRun("r1", "failed")
	foreignRun := insertRun("r2", "success")
	exec(t, e.sqlDB, `INSERT INTO code_review_comments (run_id, repo_id, idx, path, start_line, end_line, content)
		VALUES (?,?,?,?,?,?,?)`, okRun, "r1", 1, "a.go", 10, 12, "问题描述")

	rec, body := e.do(t, http.MethodGet, "/api/my-review?limit=20", keyAlice, nil)
	if rec.Code != http.StatusOK || body["available"] != true {
		t.Fatalf("list: %d %v", rec.Code, body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items = %d (hidden and foreign runs must not appear)", len(items))
	}
	if items[0].(map[string]any)["id"].(float64) != float64(okRun) {
		t.Fatalf("item id = %v", items[0])
	}
	// Hidden status and foreign repo are both 404.
	if rec, _ := e.do(t, http.MethodGet, "/api/my-review/run?id="+itoa(hiddenRun), keyAlice, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden run: %d", rec.Code)
	}
	if rec, _ := e.do(t, http.MethodGet, "/api/my-review/run?id="+itoa(foreignRun), keyAlice, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign run: %d", rec.Code)
	}
	rec, body = e.do(t, http.MethodGet, "/api/my-review/run?id="+itoa(okRun), keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail: %d %v", rec.Code, body)
	}
	if comments, _ := body["comments"].([]any); len(comments) != 1 {
		t.Fatalf("comments = %v", body["comments"])
	}
	// Resolve the run.
	rec, body = e.do(t, http.MethodPost, "/api/my-review/resolve", keyAlice, map[string]any{"id": okRun})
	if rec.Code != http.StatusOK || body["resolved"] != true {
		t.Fatalf("resolve: %d %v", rec.Code, body)
	}
	if n := count(t, e.sqlDB, "SELECT COUNT(*) FROM code_review_runs WHERE id = ? AND resolved = 1 AND resolved_by = 'Alice'", okRun); n != 1 {
		t.Fatalf("resolved row = %d", n)
	}
	// Dismiss one comment with a reason (required).
	commentID := int64(1)
	if rec, _ := e.do(t, http.MethodPost, "/api/my-review/comment/dismiss", keyAlice, map[string]any{"id": commentID}); rec.Code != http.StatusBadRequest {
		t.Fatalf("dismiss without reason: %d", rec.Code)
	}
	rec, body = e.do(t, http.MethodPost, "/api/my-review/comment/dismiss", keyAlice, map[string]any{"id": commentID, "reason": "历史代码不改"})
	if rec.Code != http.StatusOK || body["dismissed"] != true {
		t.Fatalf("dismiss: %d %v", rec.Code, body)
	}
	if n := count(t, e.sqlDB, "SELECT COUNT(*) FROM code_review_comments WHERE id = ? AND dismissed = 1", commentID); n != 1 {
		t.Fatalf("dismissed row = %d", n)
	}
	// Seen clears the unread badge.
	rec, body = e.do(t, http.MethodPost, "/api/my-review/seen", keyAlice, nil)
	if rec.Code != http.StatusOK || body["ok"] != true {
		t.Fatalf("seen: %d %v", rec.Code, body)
	}
	rec, body = e.do(t, http.MethodGet, "/api/my-review?limit=20", keyAlice, nil)
	if body["unread"].(float64) != 0 {
		t.Fatalf("unread after seen = %v", body["unread"])
	}
}

func TestActivityAndProductionPlaceholders(t *testing.T) {
	e := newTestEnv(t, nil)
	rec, body := e.do(t, http.MethodGet, "/api/my-activity", keyAlice, nil)
	if rec.Code != http.StatusOK || body["rows"] == nil {
		t.Fatalf("activity: %d %v", rec.Code, body)
	}
	rec, body = e.do(t, http.MethodGet, "/api/production/me?range=7d", keyAlice, nil)
	if rec.Code != http.StatusOK || body["available"] != false {
		t.Fatalf("production: %d %v", rec.Code, body)
	}
}

// itoa is a tiny strconv.Itoa replacement so the tests keep the import list
// identical to the package under test.
func itoa(v int64) string { return intToString(v) }

func TestQuotaMemberRequestLogsIncludeReasoningEffort(t *testing.T) {
	e := newTestEnv(t, nil)
	day := todayDate()
	tomorrow := time.Now().In(time.FixedZone("CST", 8*3600)).AddDate(0, 0, 1).Format("2006-01-02")
	insert := `INSERT INTO request_logs
		(user_key, day, created_at, profile, model, protocol, client, turn_kind, points_mode, reasoning_effort,
		 input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, weighted_tokens,
		 billing_weighted_tokens, point_rate, duration_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
	now := time.Now().UnixMilli()
	exec(t, e.sqlDB, insert, keyAlice, day, now, "p1", "glm-5", "anthropic", "claude-cli", "user", 0, "xhigh",
		700, 300, 50, 0, 1050, 0, 0, 888)
	exec(t, e.sqlDB, insert, keyAlice, tomorrow, now+1, "p1", "glm-5", "responses", "codex", "main", 0, "max",
		10, 5, 0, 0, 15, 0, 0, 100)

	rec, body := e.do(t, http.MethodGet, "/api/my-usage/requests?date="+day, keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("quota requests: %d %v", rec.Code, body)
	}
	if body["enabled"] != true || body["billingMode"] != "quota" {
		t.Fatalf("quota mode: %v", body)
	}
	items, _ := body["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("date-filtered items = %d, want 1", len(items))
	}
	first := items[0].(map[string]any)
	if first["reasoningEffort"] != "xhigh" || first["pointsMode"] != false {
		t.Fatalf("item effort/mode: %v", first)
	}
	if first["inputTokens"].(float64) != 700 || first["outputTokens"].(float64) != 300 {
		t.Fatalf("item tokens: %v", first)
	}
	summary, _ := body["summary"].(map[string]any)
	if summary["requests"].(float64) != 1 || summary["inputTokens"].(float64) != 700 || summary["outputTokens"].(float64) != 300 {
		t.Fatalf("summary: %v", summary)
	}

	// The section endpoint shares the same date filter and data source.
	rec, body = e.do(t, http.MethodGet, "/api/my-usage?section=requests&date="+day, keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("quota requests section: %d %v", rec.Code, body)
	}
	if reqs, _ := body["requests"].(map[string]any); reqs["billingMode"] != "quota" || len(reqs["items"].([]any)) != 1 {
		t.Fatalf("quota requests section: %v", reqs)
	}

	// The next day picks up the second row only.
	rec, body = e.do(t, http.MethodGet, "/api/my-usage/requests?date="+tomorrow, keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tomorrow: %d %v", rec.Code, body)
	}
	if items, _ := body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["reasoningEffort"] != "max" {
		t.Fatalf("tomorrow items: %v", items)
	}

	rec, _ = e.do(t, http.MethodGet, "/api/my-usage/requests?date=bad-date", keyAlice, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad date status = %d", rec.Code)
	}
}
