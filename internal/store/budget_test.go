package store

import (
	"context"
	"testing"
)

func TestBudgetAlertDedupeListAck(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	alert := BudgetAlert{
		Kind: "budget", Scope: "profile", Target: "anth", Label: "Anthropic",
		Level: "warn", Threshold: 80, PeriodKey: "2026-12", Used: 900, LimitTokens: 1000,
		Message: "80% budget",
	}
	created, err := s.InsertBudgetAlert(ctx, alert)
	if err != nil || !created {
		t.Fatalf("first insert created=%v err=%v", created, err)
	}
	alert.Used = 1100
	created, err = s.InsertBudgetAlert(ctx, alert)
	if err != nil {
		t.Fatalf("duplicate insert err=%v", err)
	}
	if created {
		t.Fatal("duplicate alert must not be inserted twice")
	}
	rows, err := s.ListBudgetAlerts(ctx, 10, "open")
	if err != nil || len(rows) != 1 {
		t.Fatalf("list rows=%v err=%v", rows, err)
	}
	if rows[0].Label != "Anthropic" || rows[0].Threshold != 80 {
		t.Fatalf("unexpected row: %+v", rows[0])
	}
	ok, err := s.AckBudgetAlert(ctx, rows[0].ID, "admin")
	if err != nil || !ok {
		t.Fatalf("ack ok=%v err=%v", ok, err)
	}
	open, _ := s.ListBudgetAlerts(ctx, 10, "open")
	if len(open) != 0 {
		t.Fatalf("acked alert still open: %+v", open)
	}
	acked, _ := s.ListBudgetAlerts(ctx, 10, "acked")
	if len(acked) != 1 || acked[0].AckedBy != "admin" {
		t.Fatalf("acked list: %+v", acked)
	}
}

func TestDailyBillingSeries(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	_, err := db.ExecContext(ctx, s.rebind(`INSERT INTO usage_daily(profile, date, user_key, weighted_tokens, billing_weighted_tokens)
VALUES(?,?,?,?,?)`), "anth", "2026-12-01", "jx-user", 100, 120)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, s.rebind(`INSERT INTO usage_daily(profile, date, user_key, weighted_tokens, billing_weighted_tokens)
VALUES(?,?,?,?,?)`), "anth", "2026-12-01", "jx-user2", 50, 60)
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.DailyBillingSeries(ctx, "profile", "anth", "2026-12-01", "2026-12-01")
	if err != nil {
		t.Fatal(err)
	}
	if m["2026-12-01"] != 180 {
		t.Fatalf("daily series = %v", m)
	}
	m, err = s.DailyBillingSeries(ctx, "member", "jx-user", "2026-12-01", "2026-12-01")
	if err != nil || m["2026-12-01"] != 120 {
		t.Fatalf("member series = %v err=%v", m, err)
	}
}
