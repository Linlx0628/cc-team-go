// Package store is the single persistence layer of CC Team. It owns every
// write path that used to live in token-monitor's lib/db.mjs + persistence.mjs
// (usage accounting, quotas, points, audit/error logs, retention pruning) and
// the admin read queries that feed /api/stats.
//
// Design constraints coming from the product contract:
//
//   - Multi-database: PostgreSQL, MySQL and SQLite through one binary. SQL is
//     written with '?' placeholders and rebound through db.Dialect; upserts are
//     generated per dialect (ON CONFLICT for pg/sqlite, ON DUPLICATE KEY UPDATE
//     with VALUES(col) for MySQL).
//   - Concurrency: a Store is safe for concurrent use by many gateway
//     goroutines. Usage events are aggregated in memory per batch and written
//     in one transaction; batching is driven by a channel + goroutine
//     (500ms / 200 events, whichever comes first).
//   - Time: dates are Beijing calendar dates ("2006-01-02"); hour slots are
//     "HH:00"/"HH:30"; event timestamps are RFC3339 UTC with milliseconds,
//     matching the JavaScript toISOString() strings stored by the old server.
//   - Accounting transaction: one logical event appends to users + eight
//     usage_* tables (and optionally the point_* tables), in one transaction.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cc-team-go/internal/db"
)

// Defaults for the asynchronous accounting writer.
const (
	DefaultQueueSize     = 4096
	DefaultBatchSize     = 200
	DefaultFlushInterval = 500 * time.Millisecond
	DefaultWriteTimeout  = 30 * time.Second
)

// cst is the fixed Beijing timezone (UTC+8, no DST). All business dates are
// expressed in this zone, like the old server did with a +8h offset.
var cst = time.FixedZone("CST", 8*3600)

// Store wraps a database handle and the dialect used to generate SQL.
type Store struct {
	DB *sql.DB
	D  *db.Dialect

	// QueueSize is the capacity of the asynchronous accounting channels;
	// BatchSize and FlushInterval control when a batch is written.
	QueueSize     int
	BatchSize     int
	FlushInterval time.Duration
	WriteTimeout  time.Duration
	// Logf receives background writer warnings; defaults to a no-op.
	Logf func(format string, args ...any)

	queue      chan UsageEvent
	pointQueue chan PointRecord

	pendingMu sync.Mutex
	pending   []batchItem

	// writeMu serialises transactions: one writer at a time keeps batch
	// ordering predictable and avoids database-side hot spots.
	writeMu sync.Mutex

	startOnce sync.Once
	started   atomic.Bool
	wg        sync.WaitGroup
	done      chan struct{}
	stop      chan struct{}
	stopOnce  sync.Once

	queued        atomic.Int64
	written       atomic.Int64
	pointsWritten atomic.Int64
	failed        atomic.Int64
	syncFallbacks atomic.Int64
	flushes       atomic.Int64
}

// New creates a Store. A nil dialect is treated as SQLite (the zero
// configuration single-binary mode). The asynchronous writer is not started
// until Start is called; RecordUsageBatch works synchronously without it.
func New(sqlDB *sql.DB, d *db.Dialect) *Store {
	s := &Store{
		DB:            sqlDB,
		D:             d,
		QueueSize:     DefaultQueueSize,
		BatchSize:     DefaultBatchSize,
		FlushInterval: DefaultFlushInterval,
		WriteTimeout:  DefaultWriteTimeout,
		done:          make(chan struct{}),
		stop:          make(chan struct{}),
	}
	s.queue = make(chan UsageEvent, s.QueueSize)
	s.pointQueue = make(chan PointRecord, s.QueueSize)
	return s
}

// dialectName returns postgres, mysql or sqlite.
func (s *Store) dialectName() string {
	if s == nil || s.D == nil {
		return "sqlite"
	}
	return s.D.Name()
}

// rebind converts '?' placeholders to the dialect's style.
func (s *Store) rebind(query string) string {
	if s == nil || s.D == nil {
		return query
	}
	return s.D.Rebind(query)
}

func (s *Store) logf(format string, args ...any) {
	if s != nil && s.Logf != nil {
		s.Logf(format, args...)
	}
}

// beijingDate formats a timestamp as the Beijing calendar date.
func beijingDate(t time.Time) string {
	return t.In(cst).Format("2006-01-02")
}

// beijingHourSlot formats a timestamp as the 30-minute slot "HH:00"/"HH:30".
func beijingHourSlot(t time.Time) string {
	lt := t.In(cst)
	if lt.Minute() >= 30 {
		return fmt.Sprintf("%02d:30", lt.Hour())
	}
	return fmt.Sprintf("%02d:00", lt.Hour())
}

// isoMillis formats a timestamp like JavaScript's Date.toISOString(): always
// UTC with exactly three fractional digits and a trailing Z.
func isoMillis(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// isoMillisFromMs formats an epoch-millisecond timestamp the same way.
func isoMillisFromMs(ms int64) string {
	return isoMillis(time.UnixMilli(ms))
}

// dateCutoff returns the Beijing date `days` days before now ("2006-01-02"),
// the value retention pruning compares date columns against.
func dateCutoff(now time.Time, days int) string {
	return beijingDate(now.AddDate(0, 0, -days))
}

// hourSlotOf normalises an explicit hour field: empty derives it from t,
// "14" becomes "14:00", and "14:30" passes through unchanged.
func hourSlotOf(hour string, t time.Time) string {
	hour = strings.TrimSpace(hour)
	switch {
	case hour == "":
		return beijingHourSlot(t)
	case strings.Contains(hour, ":"):
		return hour
	case len(hour) == 2:
		return hour + ":00"
	default:
		return hour
	}
}

// ident quotes a column name where the dialect needs it. MySQL reserves KEY,
// which kv_meta uses as its primary key column, so it is the only special case.
func (s *Store) ident(name string) string {
	if s.dialectName() == "mysql" && strings.EqualFold(name, "key") {
		return "`" + name + "`"
	}
	return name
}

// greatest returns a two-argument max expression valid on every dialect
// (SQLite spells it MAX(value, value)).
func (s *Store) greatest(a, b string) string {
	if s.dialectName() == "sqlite" {
		return "MAX(" + a + ", " + b + ")"
	}
	return "GREATEST(" + a + ", " + b + ")"
}

// least returns a two-argument min expression valid on every dialect.
func (s *Store) least(a, b string) string {
	if s.dialectName() == "sqlite" {
		return "MIN(" + a + ", " + b + ")"
	}
	return "LEAST(" + a + ", " + b + ")"
}

// expandInsertExpr replaces the "{x}col" token with the dialect's "excluded
// row" expression: EXCLUDED.col (PostgreSQL), excluded.col (SQLite) and
// VALUES(col) (MySQL).
func (s *Store) expandInsertExpr(expr string) string {
	const token = "{x}"
	if !strings.Contains(expr, token) {
		return expr
	}
	var b strings.Builder
	b.Grow(len(expr) + 16)
	for {
		j := strings.Index(expr, token)
		if j < 0 {
			b.WriteString(expr)
			break
		}
		b.WriteString(expr[:j])
		rest := expr[j+len(token):]
		k := 0
		for k < len(rest) && (isIdentByte(rest[k]) || rest[k] == '.') {
			k++
		}
		col := rest[:k]
		switch s.dialectName() {
		case "postgres":
			b.WriteString("EXCLUDED." + col)
		case "mysql":
			b.WriteString("VALUES(" + col + ")")
		default:
			b.WriteString("excluded." + col)
		}
		expr = rest[k:]
	}
	return b.String()
}

func isIdentByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// upsertTable describes one multi-row upsert: column order is the same for all
// rows, pk lists the conflict target and updates holds SET expressions where
// "{x}col" means the value proposed by the inserted row.
type upsertTable struct {
	name    string
	cols    []string
	pk      []string
	updates []string
}

// insertSQL builds a single multi-row INSERT ... ON CONFLICT statement.
func (s *Store) insertSQL(t upsertTable, rows int) string {
	if rows <= 0 {
		panic("store: insertSQL called with no rows")
	}
	quoted := make([]string, len(t.cols))
	for i, c := range t.cols {
		quoted[i] = s.ident(c)
	}
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(t.name)
	b.WriteString(" (")
	b.WriteString(strings.Join(quoted, ", "))
	b.WriteString(") VALUES ")
	placeholder := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(t.cols)), ", ") + ")"
	for r := 0; r < rows; r++ {
		if r > 0 {
			b.WriteString(", ")
		}
		b.WriteString(placeholder)
	}
	updates := make([]string, len(t.updates))
	for i, u := range t.updates {
		updates[i] = s.expandInsertExpr(u)
		if s.dialectName() == "mysql" {
			updates[i] = strings.ReplaceAll(updates[i], "{t}", "")
		} else {
			updates[i] = strings.ReplaceAll(updates[i], "{t}", t.name+".")
		}
	}
	if s.dialectName() == "mysql" {
		b.WriteString(" ON DUPLICATE KEY UPDATE ")
		b.WriteString(strings.Join(updates, ", "))
	} else {
		pk := make([]string, len(t.pk))
		for i, c := range t.pk {
			pk[i] = s.ident(c)
		}
		b.WriteString(" ON CONFLICT (")
		b.WriteString(strings.Join(pk, ", "))
		b.WriteString(") DO UPDATE SET ")
		b.WriteString(strings.Join(updates, ", "))
	}
	return s.rebind(b.String())
}

// flattenRows flattens a matrix of row values into ExecContext arguments.
func flattenRows(rows [][]any) []any {
	total := 0
	for _, r := range rows {
		total += len(r)
	}
	out := make([]any, 0, total)
	for _, r := range rows {
		out = append(out, r...)
	}
	return out
}

// execUpsert writes every row of one table inside the transaction.
func (s *Store) execUpsert(ctx context.Context, tx *sql.Tx, t upsertTable, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	query := s.insertSQL(t, len(rows))
	if _, err := tx.ExecContext(ctx, query, flattenRows(rows)...); err != nil {
		return fmt.Errorf("upsert %s: %w", t.name, err)
	}
	return nil
}

// nullStr maps an empty string to SQL NULL.
func nullStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}

// int64Or maps a zero to SQL NULL (useful for nullable counters).
func int64Or(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
