package budget

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/store"
	"cc-team-go/migrations"
)

func testStore(t *testing.T) (*store.Store, *config.Manager) {
	t.Helper()
	sqlDB, d, err := db.Open(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "budget.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, d, migrations.FS); err != nil {
		t.Fatal(err)
	}
	st := store.New(sqlDB, d)
	cfg := config.Default()
	cfg.Profiles = map[string]*config.Profile{
		"anth": {Name: "Anthropic", Suffix: "anth", Protocol: "anthropic", Upstream: "http://127.0.0.1:1"},
	}
	cfg.Users = map[string]*config.User{"jx-user": {Username: "Alice"}}
	mgr := config.NewManager("", cfg)
	return st, mgr
}

func TestEvaluateCreatesBudgetAlertOnce(t *testing.T) {
	st, mgr := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, biztime.Location)
	if _, err := st.DB.ExecContext(ctx, (`INSERT INTO usage_daily(profile,date,user_key,billing_weighted_tokens) VALUES(?,?,?,?)`),
		"anth", "2026-12-10", "jx-user", 900); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, (`INSERT INTO usage_daily(profile,date,user_key,billing_weighted_tokens) VALUES(?,?,?,?)`),
		"anth", "2026-12-11", "jx-user", 200); err != nil {
		t.Fatal(err)
	}
	mgr.Update(ctx, func(c *config.Config) error {
		c.BudgetAlerts.Enabled = true
		c.BudgetAlerts.AnomalyEnabled = false
		c.BudgetAlerts.Thresholds = []int{80, 100, 120}
		c.BudgetAlerts.Rules = []config.BudgetRule{{Scope: "profile", Target: "anth", LimitTokens: 1000, Period: "month"}}
		return nil
	})
	m := &Manager{Store: st, Config: mgr, Now: func() time.Time { return now }}
	res := m.Evaluate(ctx)
	if res.Created != 2 { // 80% and 100%, 120% not reached
		t.Fatalf("created=%d result=%+v", res.Created, res)
	}
	res = m.Evaluate(ctx)
	if res.Created != 0 {
		t.Fatalf("second pass must not duplicate: %+v", res)
	}
	rows, err := st.ListBudgetAlerts(ctx, 10, "open")
	if err != nil || len(rows) != 2 {
		t.Fatalf("alerts=%v err=%v", rows, err)
	}
	if rows[0].Scope != "profile" || rows[0].Target != "anth" || rows[0].LimitTokens != 1000 {
		t.Fatalf("unexpected alert: %+v", rows[0])
	}
}

func TestEvaluateAnomaly(t *testing.T) {
	st, mgr := testStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, biztime.Location)
	for day, used := range map[string]int64{
		"2026-12-07": 100000, "2026-12-08": 100000, "2026-12-09": 100000,
		"2026-12-10": 100000, "2026-12-11": 100000, "2026-12-12": 100000,
		"2026-12-13": 100000, "2026-12-14": 100000, "2026-12-15": 1000000,
	} {
		if _, err := st.DB.ExecContext(ctx, (`INSERT INTO usage_daily(profile,date,user_key,billing_weighted_tokens) VALUES(?,?,?,?)`),
			"anth", day, "jx-user", used); err != nil {
			t.Fatal(err)
		}
	}
	mgr.Update(ctx, func(c *config.Config) error {
		c.BudgetAlerts.Enabled = false
		c.BudgetAlerts.AnomalyEnabled = true
		c.BudgetAlerts.AnomalyMultiplier = 3
		c.BudgetAlerts.AnomalyMinTokens = 500000
		c.BudgetAlerts.Rules = nil
		return nil
	})
	m := &Manager{Store: st, Config: mgr, Now: func() time.Time { return now }}
	res := m.Evaluate(ctx)
	if res.Created != 1 {
		t.Fatalf("anomaly created=%d result=%+v", res.Created, res)
	}
	rows, _ := st.ListBudgetAlerts(ctx, 10, "")
	if len(rows) != 1 || rows[0].Kind != "anomaly" || rows[0].PeriodKey != "2026-12-15" {
		t.Fatalf("alerts=%+v", rows)
	}
}
