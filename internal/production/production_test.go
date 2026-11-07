package production

import (
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/migrations"
)

// fixedNow is Friday 2026-11-06 10:00 Beijing time (02:00 UTC).
var fixedNow = time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)

func newTestService(t *testing.T) (*Service, *sql.DB, *db.Dialect) {
	t.Helper()
	cfg := config.Default()
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(t.TempDir(), "production.db")
	cfg.ProductionTracking.Enabled = true
	cfg.ProductionTracking.StoreFilePaths = true
	cfg.Profiles = map[string]*config.Profile{
		"GLM": {
			Name:      "GLM",
			Suffix:    "glm",
			Protocol:  config.ProtocolAnthropic,
			Upstream:  "https://api.example.com/v1",
			QuotaPool: "GLM",
		},
	}
	cfg.DefaultProfileGroup = []string{"GLM"}
	manager := config.NewManager("", cfg)

	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	svc, err := New(Deps{
		DB: sqlDB, Dialect: dialect, Config: manager,
		Logger: slog.Default(),
		Now:    func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("production.New: %v", err)
	}
	return svc, sqlDB, dialect
}

func TestExtractAnthropicAndResponses(t *testing.T) {
	parsed := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type":  "tool_use",
						"id":    "t1",
						"name":  "Edit",
						"input": map[string]any{"file_path": "/work/proj/src/main.go", "old_string": "a\nb", "new_string": "a\nb\nc"},
					},
					map[string]any{
						"type":  "tool_use",
						"id":    "t2",
						"name":  "Bash",
						"input": map[string]any{"command": "go test ./..."},
					},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "t1", "is_error": true, "content": "String to replace not found"},
				},
			},
		},
	}
	events, cursor := ExtractEvents("anthropic", parsed, 0, ExtractOptions{})
	if cursor != 2 {
		t.Fatalf("cursor = %d, want 2", cursor)
	}
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3: %+v", len(events), events)
	}
	if events[0].Tool != "edit" || events[0].LinesAdd != 3 || events[0].LinesDel != 2 || events[0].Ext != "go" {
		t.Fatalf("unexpected edit event: %+v", events[0])
	}
	if events[1].Tool != "bash" || events[1].CmdClass != "test" {
		t.Fatalf("unexpected bash event: %+v", events[1])
	}
	if !events[2].Result || events[2].Outcome != "error" || events[2].ErrorKind != "not_found" {
		t.Fatalf("unexpected result event: %+v", events[2])
	}

	responses := map[string]any{
		"input": []any{
			map[string]any{
				"type": "custom_tool_call", "call_id": "c1", "name": "apply_patch",
				"input": "*** Begin Patch\n*** Update File: a.go\n@@\n-x\n+y\n+z\n*** End Patch",
			},
		},
	}
	rEvents, rCursor := ExtractEvents("responses", responses, 0, ExtractOptions{})
	if rCursor != 1 || len(rEvents) != 1 {
		t.Fatalf("responses events = %d cursor = %d", len(rEvents), rCursor)
	}
	if rEvents[0].Tool != "apply_patch" || rEvents[0].LinesAdd != 2 || rEvents[0].LinesDel != 1 {
		t.Fatalf("unexpected apply_patch event: %+v", rEvents[0])
	}
	if !strings.HasPrefix(rEvents[0].ToolID, "c1#") {
		t.Fatalf("apply_patch child tool id = %q", rEvents[0].ToolID)
	}
}

func TestIngestIdempotentAndBackfill(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	meta := IngestMeta{UserKey: "jx-a", UserName: "Alice", Profile: "GLM", Session: "s1", At: fixedNow}

	call := Event{ToolID: "call-1", Tool: "edit", FilePath: "/work/proj/src/main.go", Ext: "go", LinesAdd: 3, LinesDel: 1}
	if n, err := svc.Ingest(ctx, meta, []Event{call}); err != nil || n != 1 {
		t.Fatalf("ingest call = %d, %v", n, err)
	}
	// Duplicate calls are ignored.
	if n, err := svc.Ingest(ctx, meta, []Event{call}); err != nil || n != 0 {
		t.Fatalf("duplicate ingest = %d, %v", n, err)
	}
	// A result event backfills the pending outcome.
	result := Event{ToolID: "call-1", Result: true, Outcome: "error", ErrorKind: "test_fail"}
	if n, err := svc.Ingest(ctx, meta, []Event{result}); err != nil || n != 1 {
		t.Fatalf("ingest result = %d, %v", n, err)
	}
	var outcome, kind string
	if err := svc.db.QueryRowContext(ctx,
		svc.d.Rebind(`SELECT outcome, error_kind FROM tool_events WHERE tool_id = ?`), "call-1").
		Scan(&outcome, &kind); err != nil {
		t.Fatalf("query outcome: %v", err)
	}
	if outcome != "error" || kind != "test_fail" {
		t.Fatalf("outcome = %q kind = %q", outcome, kind)
	}

	// Disabled tracking is a no-op.
	disabled := false
	if _, err := svc.UpdateSettings(ctx, SettingsPatch{Enabled: &disabled}); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if n, err := svc.Ingest(ctx, meta, []Event{{ToolID: "call-2", Tool: "edit"}}); err != nil || n != 0 {
		t.Fatalf("disabled ingest = %d, %v", n, err)
	}
}

func TestSummaryAndUserReport(t *testing.T) {
	svc, sqlDB, dialect := newTestService(t)
	ctx := context.Background()
	meta := IngestMeta{UserKey: "jx-a", UserName: "Alice", Profile: "GLM", Session: "s1", At: fixedNow}
	events := []Event{
		{ToolID: "e1", Tool: "edit", FilePath: "/work/proj/src/a.go", Ext: "go", LinesAdd: 10, LinesDel: 2, Outcome: "ok"},
		{ToolID: "e2", Tool: "edit", FilePath: "/work/proj/src/b.ts", Ext: "ts", LinesAdd: 5, LinesDel: 0, Outcome: "ok"},
		{ToolID: "e3", Tool: "edit", FilePath: "/work/proj/src/a.go", Ext: "go", LinesAdd: 0, LinesDel: 0, Outcome: "error", ErrorKind: "not_found"},
		{ToolID: "e4", Tool: "bash", CmdClass: "test", Outcome: "ok"},
	}
	if _, err := svc.Ingest(ctx, meta, events); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	insertUsageDaily(t, sqlDB, dialect, "GLM", "2026-11-06", "jx-a", 100, 50, 2)

	result, err := svc.Summary(ctx, "2026-11-06", "2026-11-06")
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if len(result.Rows) != 1 {
		t.Fatalf("rows = %d", len(result.Rows))
	}
	row := result.Rows[0]
	if row.ToolCalls != 4 || row.EditCount != 3 || row.LinesAdd != 15 || row.LinesDel != 2 {
		t.Fatalf("unexpected counts: %+v", row)
	}
	if row.Files != 2 || row.EditErrors != 1 || row.VerifyRuns != 1 || row.OutputTokens != 50 {
		t.Fatalf("unexpected aggregates: %+v", row)
	}
	if row.NetLines != 13 {
		t.Fatalf("net_lines = %d", row.NetLines)
	}
	if row.FailRate == nil || *row.FailRate < 0.333 || *row.FailRate > 0.334 {
		t.Fatalf("fail_rate = %v", row.FailRate)
	}
	if row.RewriteRate == nil || *row.RewriteRate < 0.133 || *row.RewriteRate > 0.134 {
		t.Fatalf("rewrite_rate = %v", row.RewriteRate)
	}
	if row.VerifyDensity == nil || *row.VerifyDensity < 0.333 || *row.VerifyDensity > 0.334 {
		t.Fatalf("verify_density = %v", row.VerifyDensity)
	}
	if row.TokenPerLine == nil || *row.TokenPerLine < 3.8 || *row.TokenPerLine > 3.9 {
		t.Fatalf("token_per_line = %v", row.TokenPerLine)
	}

	report, err := svc.UserReport(ctx, "jx-a", "2026-11-06", "2026-11-06")
	if err != nil {
		t.Fatalf("user report: %v", err)
	}
	if report.Totals.ToolCalls != 4 {
		t.Fatalf("user totals = %+v", report.Totals)
	}
	if len(report.Files) == 0 || len(report.Languages) == 0 || len(report.Tools) == 0 {
		t.Fatalf("missing detail rows: %+v", report)
	}
}

func TestProjectsCluster(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	meta := IngestMeta{UserKey: "jx-p", UserName: "Pat", Profile: "GLM", Session: "s1", At: fixedNow}
	events := []Event{
		{ToolID: "p1", Tool: "edit", FilePath: "/work/proj/src/a.go", Ext: "go", LinesAdd: 10, Outcome: "ok"},
		{ToolID: "p2", Tool: "edit", FilePath: "/work/proj/src/b.go", Ext: "go", LinesAdd: 5, Outcome: "ok"},
		{ToolID: "p3", Tool: "edit", FilePath: "/work/proj/tests/c_test.go", Ext: "go", LinesAdd: 2, Outcome: "ok"},
	}
	if _, err := svc.Ingest(ctx, meta, events); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	rows, err := svc.Projects(ctx, "2026-11-06", "2026-11-06")
	if err != nil {
		t.Fatalf("projects: %v", err)
	}
	var files int64
	for _, row := range rows {
		files += row.Files
	}
	if files != 3 {
		t.Fatalf("project files = %d, rows = %+v", files, rows)
	}
	if len(rows) == 0 || !strings.Contains(rows[0].Project, "proj") {
		t.Fatalf("first project = %+v", rows)
	}
}

func TestCostsAndHealth(t *testing.T) {
	svc, sqlDB, dialect := newTestService(t)
	ctx := context.Background()
	exec(t, sqlDB, dialect, `INSERT INTO usage_daily_model (profile, date, user_key, model, input_tokens, output_tokens, requests, weighted_tokens, billing_weighted_tokens, cache_creation, cache_read)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "GLM", "2026-11-06", "jx-a", "claude-opus-4", 1000000, 0, 1, 1000000, 1000000, 0, 0)
	insertUsageDaily(t, sqlDB, dialect, "GLM", "2026-11-06", "jx-a", 10, 0, 1)

	costs, err := svc.Costs(ctx, "2026-11-06", "2026-11-06")
	if err != nil {
		t.Fatalf("costs: %v", err)
	}
	if len(costs.Rows) != 1 {
		t.Fatalf("cost rows = %+v", costs.Rows)
	}
	if costs.Rows[0].TotalCost < 14.999 || costs.Rows[0].TotalCost > 15.001 {
		t.Fatalf("total cost = %v", costs.Rows[0].TotalCost)
	}

	exec(t, sqlDB, dialect, `UPDATE usage_daily SET cache_read = 90 WHERE profile = ? AND date = ? AND user_key = ?`, "GLM", "2026-11-06", "jx-a")
	health, err := svc.Health(ctx, "2026-11-06", "2026-11-06")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	if len(health) != 1 || health[0].Ratio < 0.899 || health[0].Advice != "优秀" {
		t.Fatalf("health = %+v", health)
	}
}

func TestAlertsAndSeen(t *testing.T) {
	svc, sqlDB, dialect := newTestService(t)
	ctx := context.Background()
	loopMeta := IngestMeta{UserKey: "jx-loop", UserName: "Loop", Profile: "GLM", Session: "s1", At: fixedNow.Add(-2 * time.Minute)}
	for i := 0; i < 5; i++ {
		event := Event{ToolID: "l" + string(rune('a'+i)), Tool: "edit", FilePath: "/work/proj/src/a.go", Ext: "go", Outcome: "error", ErrorKind: "test_fail"}
		if _, err := svc.Ingest(ctx, loopMeta, []Event{event}); err != nil {
			t.Fatalf("ingest loop: %v", err)
		}
	}
	exec(t, sqlDB, dialect, `INSERT INTO usage_daily_hourly (profile, date, user_key, hour, requests, input_tokens, output_tokens, cache_creation, cache_read, weighted_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "GLM", "2026-11-06", "jx-idle", "10:00", 1, 100, 200000, 0, 0, 200000)

	alerts, err := svc.ScanAlerts(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	kinds := map[string]bool{}
	for _, alert := range alerts {
		kinds[alert.Kind] = true
		if alert.KindLabel == "" || alert.DetailText == "" {
			t.Fatalf("alert lacks label/detail: %+v", alert)
		}
	}
	if !kinds[AlertErrorLoop] || !kinds[AlertIdleBurn] {
		t.Fatalf("alert kinds = %+v alerts = %+v", kinds, alerts)
	}
	// A second immediate scan is throttled by the cooldown.
	again, err := svc.ScanAlerts(ctx)
	if err != nil {
		t.Fatalf("second scan: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second scan fired %+v", again)
	}
	counts, err := svc.AlertCounts(ctx, "2026-11-06", "2026-11-06")
	if err != nil || counts["jx-loop"] == 0 {
		t.Fatalf("alert counts = %+v, %v", counts, err)
	}
	if changed, err := svc.MarkSeen(ctx, 0); err != nil || !changed {
		t.Fatalf("mark seen = %v, %v", changed, err)
	}
	if idle, err := svc.UnreadIdle(ctx); err != nil || idle != 0 {
		t.Fatalf("unread idle = %d, %v", idle, err)
	}
}

func TestReportHTMLEscapes(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	meta := IngestMeta{UserKey: "jx-x", UserName: `<script>alert(1)</script>`, Profile: "GLM", Session: "s1", At: fixedNow}
	if _, err := svc.Ingest(ctx, meta, []Event{{ToolID: "x1", Tool: "edit", FilePath: "/work/proj/src/a.go", Ext: "go", LinesAdd: 1}}); err != nil {
		t.Fatalf("ingest: %v", err)
	}
	summary, err := svc.Summary(ctx, "2026-11-06", "2026-11-06")
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	projects, _ := svc.Projects(ctx, "2026-11-06", "2026-11-06")
	costs, _ := svc.Costs(ctx, "2026-11-06", "2026-11-06")
	health, _ := svc.Health(ctx, "2026-11-06", "2026-11-06")
	alerts, _ := svc.Alerts(ctx, "2026-11-06", "2026-11-06", 50)
	html := BuildReportHTML(ReportData{
		From: "2026-11-06", To: "2026-11-06", Summary: summary, Projects: projects,
		Costs: costs, Health: health, Alerts: alerts, GeneratedAt: fixedNow,
	})
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Fatal("report HTML contains unescaped script tag")
	}
	if !strings.Contains(html, "&lt;script&gt;") || !strings.Contains(html, "产出质量报告") {
		t.Fatalf("report missing escaped user or title: %.200s", html)
	}
}

func TestPrune(t *testing.T) {
	svc, sqlDB, _ := newTestService(t)
	ctx := context.Background()
	old := IngestMeta{UserKey: "jx-old", UserName: "Old", Profile: "GLM", Session: "s1", At: fixedNow.AddDate(0, 0, -120)}
	if _, err := svc.Ingest(ctx, old, []Event{{ToolID: "old-1", Tool: "edit", FilePath: "/work/proj/src/old.go", Ext: "go", LinesAdd: 1}}); err != nil {
		t.Fatalf("ingest old: %v", err)
	}
	deleted, err := svc.Prune(ctx, 90)
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if deleted["tool_events"] != 1 {
		t.Fatalf("pruned = %+v", deleted)
	}
	var count int
	if err := sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM tool_events`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 0 {
		t.Fatalf("remaining tool_events = %d", count)
	}
}

func TestSettingsPersistCostRates(t *testing.T) {
	svc, _, _ := newTestService(t)
	ctx := context.Background()
	settings, err := svc.Settings(ctx)
	if err != nil {
		t.Fatalf("settings: %v", err)
	}
	if !settings.Enabled || !settings.StoreFilePaths {
		t.Fatalf("settings = %+v", settings)
	}
	rates := map[string]Rate{"custom-model": {Input: 2, Output: 4}}
	enabled := true
	if _, err := svc.UpdateSettings(ctx, SettingsPatch{CostRates: &rates, Enabled: &enabled}); err != nil {
		t.Fatalf("update settings: %v", err)
	}
	// A fresh service reads the persisted kv_meta entry.
	svc2, _, _ := newTestServiceFrom(t, svc.cfg, svc.db, svc.d)
	settings2, err := svc2.Settings(ctx)
	if err != nil {
		t.Fatalf("settings2: %v", err)
	}
	if settings2.CostRates["custom-model"].Input != 2 {
		t.Fatalf("cost rates not persisted: %+v", settings2.CostRates)
	}
}

func newTestServiceFrom(t *testing.T, cfg *config.Manager, sqlDB *sql.DB, dialect *db.Dialect) (*Service, *sql.DB, *db.Dialect) {
	t.Helper()
	svc, err := New(Deps{DB: sqlDB, Dialect: dialect, Config: cfg, Logger: slog.Default(), Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("production.New: %v", err)
	}
	return svc, sqlDB, dialect
}

func insertUsageDaily(t *testing.T, sqlDB *sql.DB, dialect *db.Dialect, profile, date, userKey string, input, output, requests int64) {
	t.Helper()
	exec(t, sqlDB, dialect, `INSERT INTO usage_daily (profile, date, user_key, input_tokens, output_tokens, requests, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, profile, date, userKey, input, output, requests, 0, 0, input+output, input+output)
}

func exec(t *testing.T, sqlDB *sql.DB, dialect *db.Dialect, query string, args ...any) {
	t.Helper()
	if _, err := sqlDB.Exec(dialect.Rebind(query), args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}
