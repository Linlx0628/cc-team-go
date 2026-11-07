package etl

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"cc-team-go/internal/db"
	"cc-team-go/migrations"

	_ "modernc.org/sqlite"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newSource creates a SQLite database with the legacy schema and a small but
// representative data set (id-referencing tables included).
func newSource(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "legacy.db")
	raw, err := migrations.FS.ReadFile("sqlite/0001_core.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	conn, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer conn.Close()
	for _, stmt := range db.SplitStatements(string(raw)) {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("fixture schema: %v\n%s", err, stmt)
		}
	}
	seed := []string{
		`INSERT INTO users (profile, user_key, name, total_input, total_output, total_requests, cache_creation, cache_read, last_active)
		 VALUES ('p1','k1','Alice',10,20,3,1,2,'2026-11-01T00:00:00.000Z')`,
		`INSERT INTO users (profile, user_key, name) VALUES ('p1','k2','Bob')`,
		`INSERT INTO usage_daily (profile, date, user_key, input_tokens, output_tokens, requests, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
		 VALUES ('p1','2026-11-01','k1',10,20,3,1,2,33,44)`,
		`INSERT INTO tool_events (time, user_key, tool_id, tool, file_path, lines_add, lines_del, outcome)
		 VALUES ('2026-11-01T01:00:00.000Z','k1','tool-1','Edit','a.go',5,2,'ok')`,
		`INSERT INTO errors (profile, time, user_name, user_key, status_code, error, path, model)
		 VALUES ('p1','2026-11-01T02:00:00.000Z','Alice','k1',500,'boom','/v1/messages','m1')`,
		`INSERT INTO notifications (title, content, target_type, target_keys, status, created_at, notice_type)
		 VALUES ('n1','c1','all','[]','published','2026-11-01T00:00:00.000Z','notice')`,
		`INSERT INTO notifications (title, content, target_type, target_keys, status, created_at, notice_type)
		 VALUES ('n2','c2','all','[]','draft','2026-11-01T00:00:00.000Z','notice')`,
		`INSERT INTO notification_reads (notification_id, user_key, read_at) VALUES (2,'k1','2026-11-01T03:00:00.000Z')`,
	}
	for _, stmt := range seed {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatalf("seed: %v\n%s", err, stmt)
		}
	}
	// Explicit code review ids: comments reference the run id.
	if _, err := conn.Exec(`INSERT INTO code_review_runs (id, repo_id, repo_name, trigger, status, created_at)
		VALUES (5,'r1','repo','manual','complete','2026-11-01T00:00:00.000Z')`); err != nil {
		t.Fatalf("seed run: %v", err)
	}
	if _, err := conn.Exec(`INSERT INTO code_review_comments (id, run_id, repo_id, idx, path, content)
		VALUES (9,5,'r1',0,'a.go','looks good')`); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	return path
}

func TestRunCopiesAllTablesAndPreservesReferences(t *testing.T) {
	source := newSource(t)
	target := filepath.Join(t.TempDir(), "target.db")
	report, err := Run(context.Background(), Options{
		SourcePath:   source,
		TargetDriver: "sqlite",
		TargetDSN:    target,
		BatchSize:    2,
		Logger:       quietLogger(),
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report.DryRun {
		t.Fatal("unexpected dry run")
	}
	if report.TotalRead == 0 || report.TotalWrite == 0 {
		t.Fatalf("empty report: %+v", report)
	}
	conn, err := sql.Open("sqlite", target)
	if err != nil {
		t.Fatalf("open target: %v", err)
	}
	defer conn.Close()

	var users int
	if err := conn.QueryRow("SELECT COUNT(*) FROM users").Scan(&users); err != nil || users != 2 {
		t.Fatalf("users = %d (%v), want 2", users, err)
	}
	var readRunID int64
	if err := conn.QueryRow("SELECT notification_id FROM notification_reads WHERE user_key='k1'").Scan(&readRunID); err != nil || readRunID != 2 {
		t.Fatalf("notification_reads.notification_id = %d (%v), want 2 (ids preserved)", readRunID, err)
	}
	var runID, commentRunID int64
	if err := conn.QueryRow("SELECT id FROM code_review_runs").Scan(&runID); err != nil || runID != 5 {
		t.Fatalf("code_review_runs.id = %d (%v), want 5", runID, err)
	}
	if err := conn.QueryRow("SELECT run_id FROM code_review_comments").Scan(&commentRunID); err != nil || commentRunID != 5 {
		t.Fatalf("code_review_comments.run_id = %d (%v), want 5", commentRunID, err)
	}
	var weighted int64
	if err := conn.QueryRow("SELECT weighted_tokens FROM usage_daily WHERE user_key='k1'").Scan(&weighted); err != nil || weighted != 33 {
		t.Fatalf("weighted_tokens = %d (%v), want 33", weighted, err)
	}
	var note string
	for _, tr := range report.Tables {
		if tr.Table == "notification_reads" {
			note = tr.Note
		}
	}
	_ = note
}

func TestRunIsIdempotent(t *testing.T) {
	source := newSource(t)
	target := filepath.Join(t.TempDir(), "target.db")
	opts := Options{SourcePath: source, TargetDriver: "sqlite", TargetDSN: target, BatchSize: 3, Logger: quietLogger()}
	first, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	second, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if first.TotalWrite == 0 {
		t.Fatal("first run wrote nothing")
	}
	if second.TotalWrite != 0 {
		t.Fatalf("second run inserted %d rows, want 0 (idempotent)", second.TotalWrite)
	}
	if second.TotalRead != first.TotalRead {
		t.Fatalf("second run read %d rows, first read %d", second.TotalRead, first.TotalRead)
	}
}

func TestDryRunDoesNotTouchTarget(t *testing.T) {
	source := newSource(t)
	target := filepath.Join(t.TempDir(), "target.db")
	report, err := Run(context.Background(), Options{SourcePath: source, DryRun: true, Logger: quietLogger()})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if !report.DryRun || report.TotalRead == 0 {
		t.Fatalf("unexpected dry report: %+v", report)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("target unexpectedly exists: %v", err)
	}
}

func TestVerifyComparesCounts(t *testing.T) {
	source := newSource(t)
	target := filepath.Join(t.TempDir(), "target.db")
	opts := Options{SourcePath: source, TargetDriver: "sqlite", TargetDSN: target, Logger: quietLogger()}
	if _, err := Run(context.Background(), opts); err != nil {
		t.Fatalf("Run: %v", err)
	}
	counts, err := Verify(context.Background(), opts)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if c := counts["users"]; c[0] != c[1] {
		t.Fatalf("users counts differ: %v", c)
	}
	if c := counts["notification_reads"]; c[0] != c[1] {
		t.Fatalf("notification_reads counts differ: %v", c)
	}
}

func TestSelectTablesRejectsUnknown(t *testing.T) {
	if _, err := selectTables([]string{"users", "nope"}); err == nil {
		t.Fatal("expected error for unknown table")
	}
}
