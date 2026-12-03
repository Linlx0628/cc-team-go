package policy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/gateway"
	"cc-team-go/internal/store"
	"cc-team-go/migrations"
)

var testNow = time.Date(2026, 3, 10, 12, 0, 0, 0, biztime.Location)

func newTestEngine(t *testing.T, cfg *config.Config) (*Engine, *store.Store) {
	t.Helper()
	sqlDB, dialect, err := db.Open(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "policy.db")})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx, sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st := store.New(sqlDB, dialect)
	eng := New(func() *config.Config { return cfg }, st, nil)
	eng.SetClock(func() time.Time { return testNow })
	return eng, st
}

func int64Ptr(v int64) *int64 { return &v }

func seedUsage(t *testing.T, st *store.Store, profile, userKey string, input, weighted, billing int64) {
	t.Helper()
	err := st.RecordUsage(context.Background(), store.UsageEvent{
		Profile:               profile,
		UserKey:               userKey,
		UserName:              userKey,
		Date:                  biztime.Date(testNow),
		Hour:                  "12",
		Model:                 "glm-5",
		Requests:              1,
		InputTokens:           input,
		WeightedTokens:        weighted,
		BillingWeightedTokens: billing,
		At:                    testNow,
		FirstSeen:             testNow,
		LastSeen:              testNow,
	})
	if err != nil {
		t.Fatalf("record usage: %v", err)
	}
}

func baseConfig() *config.Config {
	cfg := config.Default()
	cfg.Profiles = map[string]*config.Profile{
		"glm": {
			Name:      "glm",
			Suffix:    "glm",
			Protocol:  "anthropic",
			QuotaPool: "team",
		},
	}
	cfg.QuotaPools = map[string]*config.QuotaPool{
		"team": {Label: "团队池", DailyTokenLimit: int64Ptr(1000)},
	}
	return cfg
}

func TestPreflightPointsBudgetExhausted(t *testing.T) {
	cfg := baseConfig()
	cfg.PointBudgets = map[string]*config.PointBudget{
		"jx-u1": {Enabled: true, BudgetPoints: 2, Period: "month"},
	}
	eng, st := newTestEngine(t, cfg)
	if err := st.RecordPointsBatch(context.Background(), []store.PointRecord{{
		UserKey:               "jx-u1",
		At:                    testNow,
		Day:                   biztime.Date(testNow),
		Profile:               "glm",
		Model:                 "glm-5",
		BillingWeightedTokens: 30_000,
		WeightedTokens:        30_000,
	}}); err != nil {
		t.Fatalf("record points: %v", err)
	}
	rej := eng.Preflight(&gateway.RequestContext{UserKey: "jx-u1", Protocol: "anthropic"})
	if rej == nil {
		t.Fatal("expected points rejection")
	}
	if rej.Kind != "points" || rej.Status != 429 || rej.Code != "points_exceeded" {
		t.Fatalf("unexpected reject: %+v", rej)
	}
	if rej.RetryAfter <= 0 || rej.PointsReset.IsZero() {
		t.Fatalf("expected retry hints, got %+v", rej)
	}
	if rej.Points == nil || rej.Points.Limit != 2 {
		t.Fatalf("unexpected points detail: %+v", rej.Points)
	}
}

func TestPreflightWithoutBudgetAllows(t *testing.T) {
	cfg := baseConfig()
	eng, _ := newTestEngine(t, cfg)
	if rej := eng.Preflight(&gateway.RequestContext{UserKey: "jx-u2"}); rej != nil {
		t.Fatalf("expected allow, got %+v", rej)
	}
}

func TestCheckCandidatePoolQuotaExceeded(t *testing.T) {
	cfg := baseConfig()
	eng, st := newTestEngine(t, cfg)
	seedUsage(t, st, "glm", "jx-u1", 1200, 1200, 1200)
	rej := eng.CheckCandidate(
		&gateway.RequestContext{UserKey: "jx-u1", Protocol: "anthropic", Suffix: "glm", Model: "glm-5"},
		&gateway.Candidate{Profile: cfg.Profiles["glm"], Suffix: "glm"},
	)
	if rej == nil {
		t.Fatal("expected quota rejection")
	}
	if rej.Kind != "quota" || rej.Code != "quota_exceeded" || !rej.Failover {
		t.Fatalf("unexpected reject: %+v", rej)
	}
	if rej.Quota == nil || rej.Quota.Used != 1200 || rej.Quota.Limit != 1000 {
		t.Fatalf("unexpected quota detail: %+v", rej.Quota)
	}
}

func TestCheckCandidatePointsSkipsPoolQuota(t *testing.T) {
	cfg := baseConfig()
	cfg.PointBudgets = map[string]*config.PointBudget{
		"jx-u1": {Enabled: true, BudgetPoints: 1000, Period: "month"},
	}
	eng, st := newTestEngine(t, cfg)
	// Usage far above the team pool limit: a quota-mode member is rejected,
	// but a points-mode member must not be constrained by the pool at all.
	seedUsage(t, st, "glm", "jx-u1", 1200, 1200, 1200)
	rej := eng.CheckCandidate(
		&gateway.RequestContext{UserKey: "jx-u1", Protocol: "anthropic", Suffix: "glm", Model: "glm-5"},
		&gateway.Candidate{Profile: cfg.Profiles["glm"], Suffix: "glm"},
	)
	if rej != nil {
		t.Fatalf("points member must bypass pool quota, got %+v", rej)
	}
}

func TestCheckCandidateProfilePointsCapped(t *testing.T) {
	cfg := baseConfig()
	cfg.PointBudgets = map[string]*config.PointBudget{
		"jx-u1": {Enabled: true, BudgetPoints: 1000, Period: "month"},
	}
	cfg.ProfilePointLimits = map[string]*config.ProfilePointLimit{
		"glm": {Total: &config.PointCap{Enabled: true, Points: 1, Period: "month"}},
	}
	eng, st := newTestEngine(t, cfg)
	seedUsage(t, st, "glm", "jx-u1", 0, 0, 20_000)
	cand := &gateway.Candidate{Profile: cfg.Profiles["glm"], Suffix: "glm"}
	// Pinned suffix: a profile cap is a hard stop (no failover).
	rej := eng.CheckCandidate(&gateway.RequestContext{UserKey: "jx-u1", Suffix: "glm"}, cand)
	if rej == nil || rej.Kind != "profile_points" || rej.Code != "profile_points_exceeded" {
		t.Fatalf("unexpected reject: %+v", rej)
	}
	if rej.Failover {
		t.Fatal("pinned suffix should not fail over")
	}
	// Default entry: the old loop failed over to other candidates.
	rej = eng.CheckCandidate(&gateway.RequestContext{UserKey: "jx-u1"}, cand)
	if rej == nil || !rej.Failover {
		t.Fatalf("expected failover reject, got %+v", rej)
	}
}

func TestCheckCandidateUnlimitedPoolAllows(t *testing.T) {
	cfg := baseConfig()
	cfg.QuotaPools["team"].DailyTokenLimit = nil
	eng, st := newTestEngine(t, cfg)
	seedUsage(t, st, "glm", "jx-u1", 999_999, 999_999, 999_999)
	rej := eng.CheckCandidate(&gateway.RequestContext{UserKey: "jx-u1", Suffix: "glm"},
		&gateway.Candidate{Profile: cfg.Profiles["glm"], Suffix: "glm"})
	if rej != nil {
		t.Fatalf("unlimited pool should allow, got %+v", rej)
	}
}

func TestRateSelector(t *testing.T) {
	cfg := baseConfig()
	p := cfg.Profiles["glm"]
	p.PeakQuotaRate = 2
	p.OffPeakQuotaRate = 0.5
	cfg.PointBudgets = map[string]*config.PointBudget{
		"jx-u1": {Enabled: true, BudgetPoints: 10, Period: "month", BillingFactor: 2},
	}
	p.PointsBillingFactor = 3
	eng, _ := newTestEngine(t, cfg)
	if !eng.PointsMode("jx-u1") {
		t.Fatal("expected points mode")
	}
	rate := eng.QuotaRate(p, "glm-5", testNow)
	if rate != 0.5 && rate != 2 {
		t.Fatalf("unexpected quota rate %v", rate)
	}
	if got := eng.Factor("jx-u1", p); got != 6 {
		t.Fatalf("factor = %v, want 6", got)
	}
	if eng.ReadFactor() != 0.1 || eng.WriteFactor() != 0.01 {
		t.Fatalf("unexpected cache factors %v/%v", eng.ReadFactor(), eng.WriteFactor())
	}
}
