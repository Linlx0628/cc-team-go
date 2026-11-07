// Package etl migrates the legacy token-monitor SQLite database into a fresh
// CC Team database (PostgreSQL 18, MySQL 8 or SQLite).
//
// The legacy schema and the new core schema share table and column names by
// design, so the job is a deterministic table-by-table copy with three rules:
//
//   - inserts are idempotent: conflicting rows are skipped, so an interrupted
//     run can be restarted and a second run is a no-op;
//   - auto-increment surrogate keys are regenerated, except for the tables that
//     are referenced by other tables (code_review_runs <- code_review_comments,
//     notifications <- notification_reads), whose ids are preserved and whose
//     PostgreSQL sequences are advanced afterwards;
//   - the legacy server must be stopped for the duration of the copy (SQLite
//     WAL checkpoint + consistent snapshot). The command does a read-only open
//     of the source file and never writes to it.
package etl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/migrations"

	_ "modernc.org/sqlite"
)

// Table describes one legacy table and how its ids must be handled.
type Table struct {
	Name string
	// PreserveID keeps the legacy AUTOINCREMENT value. Required when another
	// table references this table's id.
	PreserveID bool
}

// Tables lists every legacy table in dependency order (referenced tables
// first). Tables that do not exist in the source are skipped.
var Tables = []Table{
	{Name: "users"},
	{Name: "usage_daily"},
	{Name: "usage_daily_model"},
	{Name: "usage_daily_hourly"},
	{Name: "usage_model"},
	{Name: "usage_hourly"},
	{Name: "errors", PreserveID: true},
	{Name: "quota_adjust_history", PreserveID: true},
	{Name: "kv_meta"},
	{Name: "usage_hourly_model"},
	{Name: "audit_log", PreserveID: true},
	{Name: "quota_daily_ops"},
	{Name: "check_ins"},
	{Name: "quota_requests", PreserveID: true},
	{Name: "image_bridge_cache"},
	{Name: "tool_events", PreserveID: true},
	{Name: "production_alerts", PreserveID: true},
	{Name: "usage_session"},
	{Name: "usage_daily_client"},
	{Name: "notifications", PreserveID: true},
	{Name: "notification_reads"},
	{Name: "code_review_runs", PreserveID: true},
	{Name: "code_review_comments", PreserveID: true},
	{Name: "code_review_repo_state"},
	{Name: "member_notify"},
	{Name: "member_profile_preference"},
	{Name: "point_usage"},
	{Name: "point_check_ins"},
	{Name: "point_requests", PreserveID: true},
	{Name: "point_grants", PreserveID: true},
	{Name: "point_period_ops"},
	{Name: "concurrency_minute"},
}

// Options configures a migration run.
type Options struct {
	// SourcePath is the legacy data.db (SQLite) file.
	SourcePath string
	// TargetDriver is postgres, mysql or sqlite.
	TargetDriver string
	// TargetDSN is the target database DSN (for sqlite this is the file path).
	TargetDSN string
	// Tables restricts the copy to these table names (empty means all).
	Tables []string
	// BatchSize is the number of rows per INSERT statement (default 1000).
	BatchSize int
	// DryRun only counts source rows; no target connection is opened.
	DryRun bool
	// Logger receives progress logs; nil means slog.Default().
	Logger *slog.Logger
}

// TableReport is the per-table outcome.
type TableReport struct {
	Table      string
	SourceRows int64
	Inserted   int64
	Skipped    int64
	// Note carries non-fatal warnings (for example "source table missing").
	Note string
}

// Report is the full migration result.
type Report struct {
	StartedAt  time.Time
	FinishedAt time.Time
	Tables     []TableReport
	TotalRead  int64
	TotalWrite int64
	DryRun     bool
}

func (o *Options) normalize() error {
	if strings.TrimSpace(o.SourcePath) == "" {
		return errors.New("source path is required")
	}
	if o.BatchSize <= 0 {
		o.BatchSize = 1000
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if !o.DryRun {
		if o.TargetDriver == "" {
			o.TargetDriver = "postgres"
		}
		switch o.TargetDriver {
		case "postgres", "mysql", "sqlite":
		default:
			return fmt.Errorf("unsupported target driver %q", o.TargetDriver)
		}
	}
	return nil
}

// Run performs (or, in dry-run mode, plans) the migration.
func Run(ctx context.Context, opts Options) (*Report, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}
	src, err := openSource(opts.SourcePath)
	if err != nil {
		return nil, err
	}
	defer src.Close()

	report := &Report{StartedAt: time.Now().UTC(), DryRun: opts.DryRun}
	tables, err := selectTables(opts.Tables)
	if err != nil {
		return nil, err
	}

	if opts.DryRun {
		for _, table := range tables {
			n, err := countRows(ctx, src, table.Name)
			if err != nil {
				report.Tables = append(report.Tables, TableReport{Table: table.Name, Note: err.Error()})
				continue
			}
			report.Tables = append(report.Tables, TableReport{Table: table.Name, SourceRows: n})
			report.TotalRead += n
		}
		report.FinishedAt = time.Now().UTC()
		return report, nil
	}

	target, dialect, err := db.Open(config.DatabaseConfig{Driver: opts.TargetDriver, DSN: opts.TargetDSN})
	if err != nil {
		return nil, fmt.Errorf("open target: %w", err)
	}
	defer target.Close()
	if err := db.Migrate(ctx, target, dialect, migrations.FS); err != nil {
		return nil, fmt.Errorf("migrate target: %w", err)
	}
	if dialect.Name() == "postgres" {
		// The migration itself may have used the sequence; make sure the
		// initial value is at least 1 for explicit-id tables.
	}

	for _, table := range tables {
		tr, err := copyTable(ctx, src, target, dialect, table, opts)
		if err != nil {
			return report, fmt.Errorf("table %s: %w", table.Name, err)
		}
		report.Tables = append(report.Tables, tr)
		report.TotalRead += tr.SourceRows
		report.TotalWrite += tr.Inserted
		opts.Logger.Info("etl: table copied", "table", table.Name, "read", tr.SourceRows, "inserted", tr.Inserted, "note", tr.Note)
	}

	if dialect.Name() == "postgres" {
		if err := advancePostgresSequences(ctx, target, tables); err != nil {
			return report, err
		}
	}
	report.FinishedAt = time.Now().UTC()
	return report, nil
}

func openSource(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(abs); err != nil {
		return nil, fmt.Errorf("source database: %w", err)
	}
	dsn := "file:" + abs + "?mode=ro&_pragma=busy_timeout(5000)"
	src, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	src.SetMaxOpenConns(1)
	if err := src.Ping(); err != nil {
		src.Close()
		return nil, fmt.Errorf("open source: %w", err)
	}
	return src, nil
}

func selectTables(only []string) ([]Table, error) {
	if len(only) == 0 {
		return Tables, nil
	}
	want := make(map[string]bool, len(only))
	for _, name := range only {
		want[strings.TrimSpace(name)] = true
	}
	var out []Table
	for _, t := range Tables {
		if want[t.Name] {
			out = append(out, t)
			delete(want, t.Name)
		}
	}
	for name := range want {
		return nil, fmt.Errorf("unknown table %q", name)
	}
	return out, nil
}

func countRows(ctx context.Context, db *sql.DB, table string) (int64, error) {
	var n int64
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n)
	return n, err
}

func tableExists(ctx context.Context, db *sql.DB, table string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&n)
	return n > 0, err
}

// copyTable copies one table. Missing source tables produce a warning instead
// of an error so older deployments (that predate a feature) still migrate.
func copyTable(ctx context.Context, src, target *sql.DB, dialect *db.Dialect, table Table, opts Options) (TableReport, error) {
	tr := TableReport{Table: table.Name}
	exists, err := tableExists(ctx, src, table.Name)
	if err != nil {
		return tr, err
	}
	if !exists {
		tr.Note = "source table missing"
		return tr, nil
	}
	sourceCount, err := countRows(ctx, src, table.Name)
	if err != nil {
		return tr, err
	}
	tr.SourceRows = sourceCount
	if sourceCount == 0 {
		return tr, nil
	}

	sourceCols, err := tableColumns(ctx, src, table.Name, "source")
	if err != nil {
		return tr, err
	}
	targetCols, err := tableColumns(ctx, target, table.Name, "target")
	if err != nil {
		return tr, err
	}
	// New schemas may add columns that the legacy database never had; only
	// columns present on both sides can be copied.
	columns := intersectColumns(sourceCols, targetCols)
	if len(columns) == 0 {
		return tr, fmt.Errorf("no shared columns for %s", table.Name)
	}
	if !table.PreserveID {
		columns = removeColumn(columns, "id")
	}
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = quoteIdent(dialect, c)
	}
	selectSQL := "SELECT " + strings.Join(quoted, ", ") + " FROM " + quoteIdent(dialect, table.Name)
	rows, err := src.QueryContext(ctx, selectSQL)
	if err != nil {
		return tr, fmt.Errorf("select source: %w", err)
	}
	defer rows.Close()

	insertPrefix := "INSERT INTO " + quoteIdent(dialect, table.Name) + " (" + strings.Join(quoted, ", ") + ") VALUES "
	if dialect.Name() == "mysql" {
		insertPrefix = "INSERT IGNORE INTO " + quoteIdent(dialect, table.Name) + " (" + strings.Join(quoted, ", ") + ") VALUES "
	}

	placeholders := "(" + strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",") + ")"
	batch := make([][]any, 0, opts.BatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		values := make([]byte, 0, len(batch)*len(columns)*8)
		args := make([]any, 0, len(batch)*len(columns))
		for i, row := range batch {
			if i > 0 {
				values = append(values, ',')
			}
			values = append(values, placeholders...)
			args = append(args, row...)
		}
		query := insertPrefix + string(values)
		if dialect.Name() != "mysql" {
			query += " ON CONFLICT DO NOTHING"
		}
		query = dialect.Rebind(query)
		res, err := target.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("insert batch: %w", err)
		}
		n, _ := res.RowsAffected()
		tr.Inserted += n
		if n < int64(len(batch)) {
			tr.Skipped += int64(len(batch)) - n
		}
		batch = batch[:0]
		return nil
	}

	seen := 0
	for rows.Next() {
		row := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range row {
			ptrs[i] = &row[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return tr, fmt.Errorf("scan: %w", err)
		}
		batch = append(batch, row)
		seen++
		if len(batch) >= opts.BatchSize {
			if err := flush(); err != nil {
				return tr, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return tr, err
	}
	if err := flush(); err != nil {
		return tr, err
	}
	if int64(seen) != sourceCount {
		tr.Note = fmt.Sprintf("source changed during copy (scanned %d of %d)", seen, sourceCount)
	}
	return tr, nil
}

func tableColumns(ctx context.Context, conn *sql.DB, table, side string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT * FROM "+table+" LIMIT 0")
	if err != nil {
		return nil, fmt.Errorf("inspect %s table: %w", side, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("%s table %s has no columns", side, table)
	}
	return cols, nil
}

func intersectColumns(source, target []string) []string {
	allowed := make(map[string]bool, len(source))
	for _, c := range source {
		allowed[c] = true
	}
	out := make([]string, 0, len(target))
	for _, c := range target {
		if allowed[c] {
			out = append(out, c)
		}
	}
	return out
}

func removeColumn(cols []string, name string) []string {
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		if c != name {
			out = append(out, c)
		}
	}
	return out
}

// advancePostgresSequences sets each preserved-id table's sequence past the
// largest copied id so future inserts do not collide.
func advancePostgresSequences(ctx context.Context, target *sql.DB, tables []Table) error {
	for _, t := range tables {
		if !t.PreserveID {
			continue
		}
		stmt := fmt.Sprintf(`SELECT setval(pg_get_serial_sequence('%s','id'), COALESCE(MAX(id), 1), MAX(id) IS NOT NULL) FROM %s`, t.Name, t.Name)
		if _, err := target.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("advance sequence for %s: %w", t.Name, err)
		}
	}
	return nil
}

// Verify compares row counts between source and target for the copied tables.
// It is intended for the end of a migration while the legacy server is still
// stopped.
func Verify(ctx context.Context, opts Options) (map[string][2]int64, error) {
	if err := opts.normalize(); err != nil {
		return nil, err
	}
	src, err := openSource(opts.SourcePath)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	target, dialect, err := db.Open(config.DatabaseConfig{Driver: opts.TargetDriver, DSN: opts.TargetDSN})
	if err != nil {
		return nil, err
	}
	defer target.Close()
	tables, err := selectTables(opts.Tables)
	if err != nil {
		return nil, err
	}
	out := make(map[string][2]int64, len(tables))
	for _, t := range tables {
		exists, err := tableExists(ctx, src, t.Name)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		sourceCount, err := countRows(ctx, src, t.Name)
		if err != nil {
			return nil, err
		}
		var targetCount int64
		if err := target.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+t.Name).Scan(&targetCount); err != nil {
			return nil, fmt.Errorf("count target %s: %w", t.Name, err)
		}
		out[t.Name] = [2]int64{sourceCount, targetCount}
	}
	_ = dialect
	return out, nil
}

var _ fs.FS = migrations.FS

// quoteIdent quotes a table or column identifier for the target dialect so
// reserved words such as MySQL's "key" work across all three engines.
func quoteIdent(d *db.Dialect, name string) string {
	switch d.Name() {
	case "mysql":
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	default:
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
}
