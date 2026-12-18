package member

import (
	"net/http"
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

// These tests lock the member-insights contracts added for the parity work:
// the zero-filled 371-day heatmap, the 30-day point distribution, the analysis
// per-plan/model aggregates, the quota notices and the preferred-plan list.

func seedUsageDaily(t *testing.T, e *testEnv, key, profile, date string, in, out, cacheWrite, cacheRead, requests, weighted, billing int64) {
	t.Helper()
	exec(t, e.sqlDB, `INSERT INTO usage_daily
		(profile, date, user_key, input_tokens, output_tokens, requests, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		profile, date, key, in, out, requests, cacheWrite, cacheRead, weighted, billing)
	exec(t, e.sqlDB, `INSERT INTO usage_daily_model
		(profile, date, user_key, model, input_tokens, output_tokens, requests, weighted_tokens, billing_weighted_tokens, cache_creation, cache_read)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		profile, date, key, "m1", in, out, requests, weighted, billing, cacheWrite, cacheRead)
}

func TestHeatmapZeroFilled(t *testing.T) {
	e := newTestEnv(t, nil)
	today := biztime.Date(biztime.Now())
	day := addDays(today, -5)
	seedUsageDaily(t, e, keyAlice, "p1", day, 800, 200, 0, 0, 2, 1000, 100000)

	rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=overview&heatmap=1", keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	hm, ok := body["heatmap"].(map[string]any)
	if !ok {
		t.Fatalf("missing heatmap: %v", body["heatmap"])
	}
	days, _ := hm["days"].([]any)
	if len(days) != 371 {
		t.Fatalf("heatmap days = %d, want 371", len(days))
	}
	first, _ := days[0].(map[string]any)
	if first["date"] != addDays(today, -370) {
		t.Fatalf("first day = %v, want %s", first["date"], addDays(today, -370))
	}
	// The seeded day keeps its totals; every other day is a zero row.
	found := false
	for _, raw := range days {
		d, _ := raw.(map[string]any)
		if d["date"] == day {
			found = true
			if d["total"] != float64(1000) || d["requests"] != float64(2) {
				t.Fatalf("seeded day = %v", d)
			}
		}
	}
	if !found {
		t.Fatalf("seeded day %s missing from heatmap", day)
	}
	summary, _ := hm["summary"].(map[string]any)
	if summary["activeDays"] != float64(1) {
		t.Fatalf("activeDays = %v", summary["activeDays"])
	}
	if summary["longestStreak"] != float64(1) {
		t.Fatalf("longestStreak = %v", summary["longestStreak"])
	}
	if summary["totalTokens"] != float64(1000) {
		t.Fatalf("totalTokens = %v", summary["totalTokens"])
	}
}

func TestPointStatsDistribution(t *testing.T) {
	e := newTestEnv(t, nil)
	today := biztime.Date(biztime.Now())
	seedPointRequest(t, e, keyPoints, addDays(today, -1), "m1", 150000) // 1500 points
	seedPointRequest(t, e, keyPoints, today, "m2", 50000)               //  500 points

	rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=points", keyPoints, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	stats, ok := body["pointStats"].(map[string]any)
	if !ok {
		t.Fatalf("missing pointStats: %v", body["pointStats"])
	}
	daily, _ := stats["daily"].([]any)
	if len(daily) != 30 {
		t.Fatalf("daily buckets = %d, want 30", len(daily))
	}
	if stats["totalPoints"] != float64(20) {
		t.Fatalf("totalPoints = %v", stats["totalPoints"])
	}
	if stats["activeDays"] != float64(2) {
		t.Fatalf("activeDays = %v", stats["activeDays"])
	}
	byProfile, _ := stats["byProfile"].(map[string]any)
	entry, _ := byProfile["p1"].(map[string]any)
	if entry == nil || entry["points"] != float64(20) || entry["name"] != "方案一" {
		t.Fatalf("byProfile[p1] = %v", byProfile["p1"])
	}
	byModel, _ := stats["byModel"].(map[string]any)
	if _, ok := byModel["m1 · anthropic"]; !ok {
		t.Fatalf("byModel keys = %v", byModel)
	}
	topProfiles, _ := stats["topProfiles"].([]any)
	if len(topProfiles) != 1 {
		t.Fatalf("topProfiles = %v", topProfiles)
	}
}

func TestAnalysisProfileStatsAndModelRows(t *testing.T) {
	e := newTestEnv(t, nil)
	today := biztime.Date(biztime.Now())
	seedUsageDaily(t, e, keyAlice, "p1", today, 1000, 200, 50, 500, 3, 1200, 120000)
	seedPointRequest(t, e, keyAlice, today, "m1", 120000) // 12 points

	rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=analysis&start="+today+"&end="+today, keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	stats, _ := body["profileStats"].(map[string]any)
	row, _ := stats["p1"].(map[string]any)
	if row == nil {
		t.Fatalf("profileStats = %v", body["profileStats"])
	}
	if row["requests"] != float64(3) || row["tokens"] != float64(1200) || row["points"] != float64(12) {
		t.Fatalf("profileStats[p1] = %v", row)
	}
	rows, _ := body["modelRows"].([]any)
	if len(rows) != 1 {
		t.Fatalf("modelRows = %v", body["modelRows"])
	}
	m, _ := rows[0].(map[string]any)
	if m["profileName"] != "方案一" || m["cacheRead"] != float64(500) || m["cacheWrite"] != float64(50) {
		t.Fatalf("model row = %v", m)
	}
	if m["points"] != float64(12) || m["rate"] != float64(1) {
		t.Fatalf("model row points/rate = %v", m)
	}
	if m["protocol"] != "anthropic" {
		t.Fatalf("model row protocol = %v", m["protocol"])
	}
}

func TestQuotaNotices(t *testing.T) {
	e := newTestEnv(t, nil)
	today := biztime.Date(biztime.Now())
	// 1000 raw tokens counted as 800 weighted → the conversion notice fires.
	seedUsageDaily(t, e, keyAlice, "p1", today, 1000, 0, 0, 0, 1, 800, 80000)
	exec(t, e.sqlDB, `INSERT INTO quota_daily_ops (pool, user_key, date, bonus, reset_baseline, reset_time, updated_at)
		VALUES (?,?,?,?,?,?,?)`, "pool-a", keyAlice, today, 5000, 0, "", "")

	rec, body := e.do(t, http.MethodGet, "/api/my-usage?section=overview", keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	notices, _ := body["quotaNotice"].([]any)
	kinds := map[string]bool{}
	for _, raw := range notices {
		n, _ := raw.(map[string]any)
		kinds[n["kind"].(string)] = true
		if n["title"] == "" || n["text"] == "" {
			t.Fatalf("notice missing copy: %v", n)
		}
	}
	if !kinds["bonus"] || !kinds["weighted"] {
		t.Fatalf("notice kinds = %v", kinds)
	}
	if kinds["reset"] {
		t.Fatalf("reset notice should not fire before a reset: %v", kinds)
	}

	exec(t, e.sqlDB, `UPDATE quota_daily_ops SET reset_time = ? WHERE pool = ? AND user_key = ? AND date = ?`,
		isoMillis(time.Now()), "pool-a", keyAlice, today)
	_, body = e.do(t, http.MethodGet, "/api/my-usage?section=overview", keyAlice, nil)
	notices, _ = body["quotaNotice"].([]any)
	resetSeen := false
	for _, raw := range notices {
		n, _ := raw.(map[string]any)
		if n["kind"] == "reset" {
			resetSeen = true
		}
	}
	if !resetSeen {
		t.Fatalf("reset notice missing after reset_time: %v", notices)
	}
	if q, _ := body["quota"].(map[string]any); q["resetApplied"] != true {
		t.Fatalf("quota.resetApplied = %v", q["resetApplied"])
	}
}

func TestProductionMeDegrades(t *testing.T) {
	e := newTestEnv(t, nil)
	rec, body := e.do(t, http.MethodGet, "/api/production/me?range=7d", keyAlice, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	if body["available"] != false {
		t.Fatalf("available = %v (tracking is off in the test config)", body["available"])
	}
	if body["range"] != "7d" {
		t.Fatalf("range = %v", body["range"])
	}
	if body["reason"] == "" {
		t.Fatalf("missing reason: %v", body)
	}
}

func TestPreferredPlansCarryNamesAndRates(t *testing.T) {
	e := newTestEnv(t, nil)
	rec, body := e.do(t, http.MethodGet, "/api/my-preferred-profile", keyPoints, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	plans, _ := body["plans"].(map[string]any)
	anthropic, _ := plans["anthropic"].([]any)
	if len(anthropic) == 0 {
		t.Fatalf("plans.anthropic = %v", plans["anthropic"])
	}
	p, _ := anthropic[0].(map[string]any)
	if p["name"] != "方案一" || p["suffix"] != "p1" || p["protocol"] != "anthropic" {
		t.Fatalf("plan = %v", p)
	}
	if p["peak"] != float64(1) || p["offPeak"] != float64(1) {
		t.Fatalf("plan rates = %v", p)
	}
	// keyPoints is a points member: pool limits are never enforced against it
	// (policy.checkPoolQuota), so the picker must not surface the pool's 1M.
	if p["limit"] != float64(0) || p["userLimit"] != float64(0) {
		t.Fatalf("points member plan limit = %v / %v", p["limit"], p["userLimit"])
	}
	if p["directUrl"] != "http://example.com/p1" {
		t.Fatalf("plan directUrl = %v", p["directUrl"])
	}
	// The my-usage payload carries the same list for the picker.
	_, usageBody := e.do(t, http.MethodGet, "/api/my-usage?section=points", keyPoints, nil)
	pref, _ := usageBody["preferredProfiles"].(map[string]any)
	prefPlans, _ := pref["plans"].(map[string]any)
	if len(prefPlans["anthropic"].([]any)) == 0 {
		t.Fatalf("my-usage preferredProfiles.plans = %v", prefPlans)
	}
}

func TestPreferredPlansCarryGroupAndDirectConnect(t *testing.T) {
	e := newTestEnv(t, func(cfg *config.Config) {
		cfg.DefaultProfileGroup = []string{"p1"}
		cfg.Profiles["p1"].AllowDirectConnect = true
	})
	rec, body := e.do(t, http.MethodGet, "/api/my-preferred-profile", keyPoints, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %v", rec.Code, body)
	}
	plans, _ := body["plans"].(map[string]any)
	anthropic, _ := plans["anthropic"].([]any)
	if len(anthropic) == 0 {
		t.Fatalf("plans.anthropic = %v", plans["anthropic"])
	}
	row, _ := anthropic[0].(map[string]any)
	if row["inGroup"] != true {
		t.Fatalf("inGroup = %v, want true (p1 is the base group member)", row["inGroup"])
	}
	if row["directConnect"] != true {
		t.Fatalf("directConnect = %v, want true", row["directConnect"])
	}

	auto, _ := body["auto"].(map[string]any)
	anth, _ := auto["anthropic"].(map[string]any)
	if anth["available"] != true || anth["headName"] != "方案一" || anth["headSuffix"] != "p1" {
		t.Fatalf("auto.anthropic = %v", anth)
	}
	if anth["groupName"] != "基础组" || anth["source"] != "base" {
		t.Fatalf("auto.anthropic group = %v/%v", anth["groupName"], anth["source"])
	}
	candidates, _ := anth["candidates"].([]any)
	if len(candidates) != 1 {
		t.Fatalf("auto.anthropic candidates = %v", anth["candidates"])
	}

	// my-usage carries the same auto/plans blocks for the picker.
	_, usageBody := e.do(t, http.MethodGet, "/api/my-usage?section=points", keyPoints, nil)
	pref, _ := usageBody["preferredProfiles"].(map[string]any)
	if pref["auto"] == nil {
		t.Fatalf("my-usage preferredProfiles.auto missing: %v", pref)
	}
}
