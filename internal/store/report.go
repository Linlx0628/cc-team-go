package store

import (
	"context"
	"database/sql"
	"fmt"
)

// NamedValue is a simple label/total pair used by report cards.
type NamedValue struct {
	Name  string
	Value int64
}

// UsageRangeTotals aggregates pre-aggregated daily usage over an inclusive date
// range (Beijing calendar dates, YYYY-MM-DD).
type UsageRangeTotals struct {
	Requests      int64
	Weighted      int64
	Input         int64
	Output        int64
	CacheRead     int64
	CacheCreation int64
}

func (s *Store) UsageRangeTotals(ctx context.Context, from, to string) (UsageRangeTotals, error) {
	var t UsageRangeTotals
	q := `SELECT COALESCE(SUM(requests),0), COALESCE(SUM(weighted_tokens),0), COALESCE(SUM(input_tokens),0),
		COALESCE(SUM(output_tokens),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(cache_creation),0)
		FROM usage_daily WHERE date >= ? AND date <= ?`
	err := s.DB.QueryRowContext(ctx, s.D.Rebind(q), from, to).
		Scan(&t.Requests, &t.Weighted, &t.Input, &t.Output, &t.CacheRead, &t.CacheCreation)
	if err != nil {
		return t, fmt.Errorf("usage range totals: %w", err)
	}
	return t, nil
}

func (s *Store) TopMembersWeighted(ctx context.Context, from, to string, limit int) ([]NamedValue, error) {
	if limit <= 0 {
		limit = 5
	}
	q := `SELECT COALESCE(MAX(u.name), m.user_key), SUM(m.weighted_tokens)
		FROM usage_daily_model m LEFT JOIN users u ON u.user_key = m.user_key AND u.profile = m.profile
		WHERE m.date >= ? AND m.date <= ? GROUP BY m.user_key ORDER BY 2 DESC LIMIT ?`
	rows, err := s.DB.QueryContext(ctx, s.D.Rebind(q), from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("top members: %w", err)
	}
	defer rows.Close()
	return scanNamedValues(rows)
}

func (s *Store) TopModelsWeighted(ctx context.Context, from, to string, limit int) ([]NamedValue, error) {
	if limit <= 0 {
		limit = 5
	}
	q := `SELECT model, SUM(weighted_tokens) FROM usage_daily_model
		WHERE date >= ? AND date <= ? GROUP BY model ORDER BY 2 DESC LIMIT ?`
	rows, err := s.DB.QueryContext(ctx, s.D.Rebind(q), from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("top models: %w", err)
	}
	defer rows.Close()
	return scanNamedValues(rows)
}

func scanNamedValues(rows *sql.Rows) ([]NamedValue, error) {
	out := make([]NamedValue, 0, 5)
	for rows.Next() {
		var item NamedValue
		if err := rows.Scan(&item.Name, &item.Value); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Store) CountErrorsBetween(ctx context.Context, from, to string) (int64, error) {
	var n int64
	q := `SELECT COUNT(*) FROM errors WHERE date >= ? AND date <= ?`
	if err := s.DB.QueryRowContext(ctx, s.D.Rebind(q), from, to).Scan(&n); err != nil {
		return 0, fmt.Errorf("count errors: %w", err)
	}
	return n, nil
}

func (s *Store) CountUnresolvedReviewRuns(ctx context.Context) (int64, error) {
	var n int64
	q := `SELECT COUNT(*) FROM code_review_runs WHERE resolved = 0 AND comments_count > 0
		AND status IN ('success','completed','completed_with_errors')`
	if err := s.DB.QueryRowContext(ctx, s.D.Rebind(q)).Scan(&n); err != nil {
		return 0, fmt.Errorf("count unresolved review runs: %w", err)
	}
	return n, nil
}
