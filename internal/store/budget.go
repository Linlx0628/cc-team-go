package store

import (
	"context"
	"strings"
	"time"
)

// BudgetAlert is one persisted budget/anomaly event. Deduplication is enforced
// by a unique index on (kind, scope, target, period_key, level), so running the
// evaluator repeatedly produces one alert per period/level.
type BudgetAlert struct {
	ID          int64  `json:"id"`
	Kind        string `json:"kind"`
	Scope       string `json:"scope"`
	Target      string `json:"target"`
	Label       string `json:"label"`
	Level       string `json:"level"`
	Threshold   int    `json:"threshold"`
	PeriodKey   string `json:"periodKey"`
	Used        int64  `json:"used"`
	LimitTokens int64  `json:"limitTokens"`
	Message     string `json:"message"`
	Status      string `json:"status"`
	CreatedAt   string `json:"createdAt"`
	AckedAt     string `json:"ackedAt,omitempty"`
	AckedBy     string `json:"ackedBy,omitempty"`
}

// InsertBudgetAlert inserts an alert and reports whether it was new. A duplicate
// (same dedupe tuple) is not an error, it is the common steady state.
func (s *Store) InsertBudgetAlert(ctx context.Context, a BudgetAlert) (bool, error) {
	if a.CreatedAt == "" {
		a.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if a.Status == "" {
		a.Status = "open"
	}
	q := `INSERT INTO budget_alerts(kind, scope, target, label, level, threshold, period_key, used, limit_tokens, message, status, created_at)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	_, err := s.DB.ExecContext(ctx, s.rebind(q), a.Kind, a.Scope, a.Target, a.Label, a.Level, a.Threshold, a.PeriodKey, a.Used, a.LimitTokens, a.Message, a.Status, a.CreatedAt)
	if err == nil {
		return true, nil
	}
	// Unique violations differ per engine; a duplicate alert is expected.
	msg := err.Error()
	if strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "duplicate key") || strings.Contains(msg, "Duplicate entry") {
		return false, nil
	}
	return false, err
}

// ListBudgetAlerts returns newest alerts first. status filters open/acked; empty
// returns all.
func (s *Store) ListBudgetAlerts(ctx context.Context, limit int, status string) ([]BudgetAlert, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT id, kind, scope, target, COALESCE(label,''), level, COALESCE(threshold,0), period_key,
COALESCE(used,0), COALESCE(limit_tokens,0), message, status, created_at, COALESCE(acked_at,''), COALESCE(acked_by,'')
FROM budget_alerts`
	args := []any{}
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BudgetAlert{}
	for rows.Next() {
		var a BudgetAlert
		if err := rows.Scan(&a.ID, &a.Kind, &a.Scope, &a.Target, &a.Label, &a.Level, &a.Threshold, &a.PeriodKey,
			&a.Used, &a.LimitTokens, &a.Message, &a.Status, &a.CreatedAt, &a.AckedAt, &a.AckedBy); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// AckBudgetAlert marks one alert acknowledged.
func (s *Store) AckBudgetAlert(ctx context.Context, id int64, actor string) (bool, error) {
	res, err := s.DB.ExecContext(ctx, s.rebind(`UPDATE budget_alerts SET status = 'acked', acked_at = ?, acked_by = ? WHERE id = ?`),
		time.Now().UTC().Format(time.RFC3339), actor, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DailyBillingSeries returns billing-weighted token totals per Beijing date for
// one member/profile window. Target column is selected by scope.
func (s *Store) DailyBillingSeries(ctx context.Context, scope, target, from, to string) (map[string]int64, error) {
	col := "user_key"
	if scope == "profile" {
		col = "profile"
	}
	q := `SELECT date, COALESCE(SUM(COALESCE(billing_weighted_tokens, weighted_tokens)),0)
FROM usage_daily WHERE ` + col + ` = ? AND date >= ? AND date <= ? GROUP BY date ORDER BY date`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), target, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var day string
		var v int64
		if err := rows.Scan(&day, &v); err != nil {
			return nil, err
		}
		out[day] = v
	}
	return out, rows.Err()
}
