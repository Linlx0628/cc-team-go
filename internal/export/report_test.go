package export

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/migrations"
)

// fixedNow is Friday 2026-11-06 10:00 Beijing time.
var fixedNow = time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)

func newExportTestDB(t *testing.T) (*sql.DB, *db.Dialect) {
	t.Helper()
	cfg := config.Default()
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(t.TempDir(), "export.db")
	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	return sqlDB, dialect
}

func execSQL(t *testing.T, sqlDB *sql.DB, dialect *db.Dialect, query string, args ...any) {
	t.Helper()
	if _, err := sqlDB.Exec(dialect.Rebind(query), args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func seedPlanUsage(t *testing.T, sqlDB *sql.DB, dialect *db.Dialect) {
	t.Helper()
	for _, day := range []string{"2026-10-01", "2026-10-02"} {
		execSQL(t, sqlDB, dialect, `INSERT INTO usage_daily (profile, date, user_key, input_tokens, output_tokens, requests, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "glm", day, "jx-a", 100, 50, 1, 0, 0, 150, 150)
	}
	execSQL(t, sqlDB, dialect, `INSERT INTO usage_daily_model (profile, date, user_key, model, input_tokens, output_tokens, requests, weighted_tokens, billing_weighted_tokens, cache_creation, cache_read)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, "glm", "2026-10-01", "jx-a", "claude-opus-4", 100, 50, 1, 150, 150, 0, 0)
	execSQL(t, sqlDB, dialect, `INSERT INTO users (profile, user_key, name, total_input, total_output, total_requests, cache_creation, cache_read, last_active)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, "glm", "jx-a", "Alice", 200, 100, 2, 0, 0, "2026-10-02T03:00:00Z")
}

func TestResolvePeriod(t *testing.T) {
	from, to, err := ResolvePeriod("month", "2026-10", fixedNow)
	if err != nil || from != "2026-10-01" || to != "2026-10-31" {
		t.Fatalf("month = %q %q %v", from, to, err)
	}
	from, to, err = ResolvePeriod("week", "2026-10-05", fixedNow)
	if err != nil || from != "2026-10-05" || to != "2026-10-11" {
		t.Fatalf("week = %q %q %v", from, to, err)
	}
	if _, _, err := ResolvePeriod("week", "2026-10-06", fixedNow); err == nil {
		t.Fatal("expected error for non-Monday week value")
	}
	if _, _, err := ResolvePeriod("day", "2026-10-06", fixedNow); err == nil {
		t.Fatal("expected error for unsupported period")
	}
}

func TestListPeriods(t *testing.T) {
	sqlDB, dialect := newExportTestDB(t)
	seedPlanUsage(t, sqlDB, dialect)
	periods, err := ListPeriods(context.Background(), sqlDB, dialect, "glm", fixedNow)
	if err != nil {
		t.Fatalf("ListPeriods: %v", err)
	}
	if len(periods.Months) != 2 || periods.Months[0] != "2026-11" || periods.Months[1] != "2026-10" {
		t.Fatalf("months = %v", periods.Months)
	}
	if len(periods.Weeks) == 0 || periods.Weeks[0].Start != "2026-11-02" {
		t.Fatalf("weeks = %v", periods.Weeks)
	}
	if periods.Current.Month != "2026-11" {
		t.Fatalf("current = %+v", periods.Current)
	}
}

func TestCollectAndRender(t *testing.T) {
	sqlDB, dialect := newExportTestDB(t)
	seedPlanUsage(t, sqlDB, dialect)
	report, err := CollectPlanReport(context.Background(), sqlDB, dialect, Params{
		Suffix: "glm", ProfileName: "GLM", Protocol: "anthropic", Upstream: "https://api.example.com/v1",
		Period: "month", From: "2026-10-01", To: "2026-10-31",
	})
	if err != nil {
		t.Fatalf("CollectPlanReport: %v", err)
	}
	if report.Summary.Requests != 2 || report.Summary.Total != 300 || report.Summary.Input != 200 || report.Summary.Output != 100 {
		t.Fatalf("summary = %+v", report.Summary)
	}
	if report.Summary.ActiveUsers != 1 || report.Summary.DaysWithData != 2 {
		t.Fatalf("summary users/days = %+v", report.Summary)
	}
	if len(report.Daily) != 2 || len(report.Users) != 1 || len(report.Models) != 1 {
		t.Fatalf("rows daily=%d users=%d models=%d", len(report.Daily), len(report.Users), len(report.Models))
	}
	if report.ModelAnalysis.Attribution < 0.49 || report.ModelAnalysis.Attribution > 0.51 {
		t.Fatalf("attribution = %v", report.ModelAnalysis.Attribution)
	}

	html := report.HTML()
	for _, want := range []string{"<!doctype html>", "用量报告", "合计", "北京时间", "Alice"} {
		if !strings.Contains(html, want) {
			t.Fatalf("HTML missing %q", want)
		}
	}
	if !strings.Contains(html, "****") {
		t.Fatal("HTML user table does not mask keys")
	}

	csvBody, err := report.CSV()
	if err != nil {
		t.Fatalf("CSV: %v", err)
	}
	csvText := string(csvBody)
	if !strings.Contains(csvText, "指标,数值") || !strings.Contains(csvText, "日期,请求") {
		t.Fatalf("CSV sections missing: %.300s", csvText)
	}

	xlsxBody, err := report.XLSX()
	if err != nil {
		t.Fatalf("XLSX: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(xlsxBody), int64(len(xlsxBody)))
	if err != nil {
		t.Fatalf("XLSX zip: %v", err)
	}
	sheets := 0
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "xl/worksheets/sheet") {
			sheets++
		}
	}
	if sheets != 5 {
		t.Fatalf("xlsx sheets = %d, want 5", sheets)
	}
}

func TestAnalyzeModelConsumptionShares(t *testing.T) {
	report := &Report{
		Summary: Summary{Weighted: 1000},
		Models: []ModelRow{
			{Model: "a", Requests: 1, Input: 100, Weighted: 700},
			{Model: "b", Requests: 1, Input: 100, Weighted: 200},
		},
	}
	analysis := AnalyzeModelConsumption(report)
	if len(analysis.Rows) != 2 {
		t.Fatalf("rows = %+v", analysis.Rows)
	}
	if analysis.Rows[0].Model != "a" || analysis.Rows[0].BillShare < 0.699 || analysis.Rows[0].BillShare > 0.701 {
		t.Fatalf("top row = %+v", analysis.Rows[0])
	}
	if analysis.Rows[1].CumShare == nil || *analysis.Rows[1].CumShare < 0.899 || *analysis.Rows[1].CumShare > 0.901 {
		t.Fatalf("cum share = %+v", analysis.Rows[1])
	}
	if analysis.TopModel == nil || analysis.TopModel.Model != "a" {
		t.Fatalf("top model = %+v", analysis.TopModel)
	}
	if analysis.Attribution < 0.899 || analysis.Attribution > 0.901 {
		t.Fatalf("attribution = %v", analysis.Attribution)
	}
}
