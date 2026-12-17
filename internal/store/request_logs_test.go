package store

import (
	"context"
	"testing"
	"time"
)

func TestRequestLogsCoverBothBillingModes(t *testing.T) {
	st, sqlDB := newTestStore(t)
	ctx := context.Background()
	at := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)

	// Quota-pool request: no point record, but one request_logs row.
	if err := st.RecordUsage(ctx, UsageEvent{
		Profile: "p1", UserKey: "u-quota", Date: "2026-12-17", Hour: "11:00",
		Model: "glm-5", Client: "claude-cli", Protocol: "anthropic", TurnKind: "user",
		At: at, InputTokens: 100, OutputTokens: 20, WeightedTokens: 120,
		ReasoningEffort: "xhigh", DurationMs: 321, LogRequest: true,
	}); err != nil {
		t.Fatalf("quota RecordUsage: %v", err)
	}

	// Points request: both the billing ledger and the unified request log.
	ev := UsageEvent{
		Profile: "p1", UserKey: "u-points", Date: "2026-12-17", Hour: "11:00",
		Model: "glm-5", Client: "codex", Protocol: "responses", TurnKind: "main",
		At: at.Add(time.Second), InputTokens: 80, OutputTokens: 30, WeightedTokens: 110,
		BillingWeightedTokens: 1000, PointRate: 1, PointsMode: true,
		ReasoningEffort: "max", DurationMs: 654, LogRequest: true,
	}
	pr := PointRecord{
		UserKey: "u-points", At: ev.At, Day: ev.Date, Profile: "p1", Model: "glm-5",
		Protocol: "responses", Client: "codex", TurnKind: "main", WeightedTokens: 110,
		BillingWeightedTokens: 1000, PointRate: 1, DurationMs: 654, ReasoningEffort: "max",
	}
	if err := st.RecordUsageAndPoints(ctx, []UsageEvent{ev}, []PointRecord{pr}); err != nil {
		t.Fatalf("points RecordUsageAndPoints: %v", err)
	}

	// Plain usage events (ETL/fixtures) must not invent request history.
	if err := st.RecordUsage(ctx, UsageEvent{
		Profile: "p1", UserKey: "u-import", Date: "2026-12-17", Hour: "11:00", At: at,
		InputTokens: 1, OutputTokens: 1,
	}); err != nil {
		t.Fatalf("import RecordUsage: %v", err)
	}

	if got := countTable(t, sqlDB, "request_logs"); got != 2 {
		t.Fatalf("request_logs rows = %d, want 2", got)
	}
	if got := countTable(t, sqlDB, "point_requests"); got != 1 {
		t.Fatalf("point_requests rows = %d, want 1", got)
	}

	rows, err := sqlDB.Query(`SELECT user_key, points_mode, reasoning_effort, duration_ms, input_tokens, point_rate, billing_weighted_tokens FROM request_logs ORDER BY id`)
	if err != nil {
		t.Fatalf("query request_logs: %v", err)
	}
	defer rows.Close()
	type gotRow struct {
		key           string
		pointsMode    int
		effort        string
		duration, in  int64
		rate, billing float64
	}
	var got []gotRow
	for rows.Next() {
		var r gotRow
		if err := rows.Scan(&r.key, &r.pointsMode, &r.effort, &r.duration, &r.in, &r.rate, &r.billing); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, r)
	}
	if len(got) != 2 || got[0].key != "u-quota" || got[0].pointsMode != 0 || got[0].effort != "xhigh" || got[0].duration != 321 || got[0].billing != 0 {
		t.Fatalf("quota request log = %+v", got)
	}
	if got[1].key != "u-points" || got[1].pointsMode != 1 || got[1].effort != "max" || got[1].billing != 1000 || got[1].in != 80 {
		t.Fatalf("points request log = %+v", got)
	}
}

func TestPointRequestsPersistReasoningEffort(t *testing.T) {
	st, sqlDB := newTestStore(t)
	now := time.Now()
	if err := st.RecordPointsBatch(context.Background(), []PointRecord{{
		UserKey: "u-effort", At: now, Day: now.Format("2006-01-02"), Profile: "p1",
		Model: "m", BillingWeightedTokens: 100, ReasoningEffort: "budget:32000",
	}}); err != nil {
		t.Fatalf("RecordPointsBatch: %v", err)
	}
	if got := mustString(t, sqlDB, `SELECT reasoning_effort FROM point_requests WHERE user_key = ?`, "u-effort"); got != "budget:32000" {
		t.Fatalf("point_requests.reasoning_effort = %q", got)
	}
}
