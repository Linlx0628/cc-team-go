package store

import (
	"context"
	"database/sql"
	"time"
)

// Retention windows, identical to the old server's pruneOldDataIfNewDay:
//   - short (7 days): fine-grained hourly rows, quota daily ops, error log rows
//   - long (400 days): model/client/hourly rollups
//   - session (90 days): session table and raw points request rows
//
// usage_daily and usage_model are kept forever (the dashboard's lifetime read).
const (
	RetentionShortDays   = 7
	RetentionUsageDays   = 400
	RetentionSessionDays = 90
)

// Trim limits for append-only tables (row counts, not days).
const (
	ErrorKeep       = 200
	AuditKeep       = 3000
	QuotaAdjustKeep = 100
)

// PruneStateKey is the kv_meta key remembering the last pruned Beijing date, so
// a multi-instance deployment prunes at most once per day even with N workers.
const PruneStateKey = "store:last-prune-date"

// PruneStats reports how many rows each table lost in one prune run.
type PruneStats struct {
	Tables map[string]int64 `json:"tables"`
	Total  int64            `json:"total"`
}

func (p *PruneStats) add(table string, n int64) {
	if n <= 0 {
		return
	}
	if p.Tables == nil {
		p.Tables = make(map[string]int64)
	}
	p.Tables[table] += n
	p.Total += n
}

// Prune deletes rows outside the retention windows and trims the append-only
// logs, all in one transaction. It is safe to call from several instances but
// the day marker is only claimed by PruneIfNeeded.
func (s *Store) Prune(ctx context.Context, now time.Time) (PruneStats, error) {
	var stats PruneStats
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return s.pruneTx(ctx, tx, now, &stats)
	})
	return stats, err
}

// PruneIfNeeded claims the current Beijing day in kv_meta and prunes only when
// it succeeds. Claiming and deleting share one transaction, so concurrent
// instances observe an atomic once-per-day guarantee.
func (s *Store) PruneIfNeeded(ctx context.Context, now time.Time) (PruneStats, bool, error) {
	var stats PruneStats
	ran := false
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		claimed, err := s.claimPrune(ctx, tx, beijingDate(now))
		if err != nil || !claimed {
			return err
		}
		ran = true
		return s.pruneTx(ctx, tx, now, &stats)
	})
	return stats, ran, err
}

// pruneTx performs the actual deletes.
func (s *Store) pruneTx(ctx context.Context, tx *sql.Tx, now time.Time, stats *PruneStats) error {
	shortDate := dateCutoff(now, RetentionShortDays)
	usageDate := dateCutoff(now, RetentionUsageDays)
	sessionDate := dateCutoff(now, RetentionSessionDays)
	shortISO := isoMillis(now.AddDate(0, 0, -RetentionShortDays))

	type deletion struct {
		table string
		query string
		args  []any
	}
	deletions := []deletion{
		// 7 days
		{"usage_daily_hourly", "DELETE FROM usage_daily_hourly WHERE date < ?", []any{shortDate}},
		{"quota_daily_ops", "DELETE FROM quota_daily_ops WHERE date < ?", []any{shortDate}},
		{"errors", "DELETE FROM errors WHERE time < ?", []any{shortISO}},
		// 400 days
		{"usage_daily_model", "DELETE FROM usage_daily_model WHERE date < ?", []any{usageDate}},
		{"usage_daily_client", "DELETE FROM usage_daily_client WHERE date < ?", []any{usageDate}},
		{"usage_hourly_model", "DELETE FROM usage_hourly_model WHERE date < ?", []any{usageDate}},
		{"usage_hourly", "DELETE FROM usage_hourly WHERE date < ?", []any{usageDate}},
		// 90 days
		{"usage_session", "DELETE FROM usage_session WHERE date < ?", []any{sessionDate}},
		{"point_requests", "DELETE FROM point_requests WHERE day < ?", []any{sessionDate}},
		{"request_logs", "DELETE FROM request_logs WHERE day < ?", []any{sessionDate}},
	}
	for _, d := range deletions {
		res, err := tx.ExecContext(ctx, s.rebind(d.query), d.args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		stats.add(d.table, n)
	}

	// Row-count trims for append-only logs.
	for _, tr := range []struct {
		table string
		keep  int
	}{
		{"errors", ErrorKeep},
		{"audit_log", AuditKeep},
		{"quota_adjust_history", QuotaAdjustKeep},
	} {
		res, err := tx.ExecContext(ctx, s.trimSQL(tr.table, tr.keep))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		stats.add(tr.table, n)
	}
	return nil
}

// claimPrune atomically records today's Beijing date as pruned. It returns
// true only for the writer that actually set the new value; a second instance
// hitting the same day gets false and skips pruning.
func (s *Store) claimPrune(ctx context.Context, tx *sql.Tx, date string) (bool, error) {
	ident := s.ident("key")
	if s.dialectName() == "mysql" {
		q := "INSERT INTO kv_meta (" + ident + ", value) VALUES (?, ?) " +
			"ON DUPLICATE KEY UPDATE value = IF(value <> VALUES(value), VALUES(value), value)"
		res, err := tx.ExecContext(ctx, q, PruneStateKey, date)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		return n > 0, err
	}
	q := "INSERT INTO kv_meta (" + ident + ", value) VALUES (?, ?) " +
		"ON CONFLICT (" + ident + ") DO UPDATE SET value = excluded.value " +
		"WHERE kv_meta.value <> excluded.value"
	res, err := tx.ExecContext(ctx, s.rebind(q), PruneStateKey, date)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
