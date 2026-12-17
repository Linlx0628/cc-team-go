package store

import (
	"context"
	"database/sql"
)

// writeRequestLogs appends one raw request_logs row per real gateway request
// (both points and quota-pool billing) inside the caller's transaction. Events
// without LogRequest (usage tests, ETL/import fixtures) are intentionally
// skipped so aggregate imports never invent per-request history.
func (s *Store) writeRequestLogs(ctx context.Context, tx *sql.Tx, events []UsageEvent) error {
	rows := make([][]any, 0)
	for _, ev := range events {
		if !ev.LogRequest {
			continue
		}
		pointsMode := 0
		if ev.PointsMode {
			pointsMode = 1
		}
		rows = append(rows, []any{
			ev.UserKey, ev.Date, ev.At.UnixMilli(), ev.Profile, ev.Model, ev.Protocol,
			ev.Client, ev.TurnKind, pointsMode, ev.ReasoningEffort, ev.InputTokens,
			ev.OutputTokens, ev.CacheRead, ev.CacheCreation, ev.WeightedTokens,
			ev.BillingWeightedTokens, ev.PointRate, ev.DurationMs,
		})
	}
	table := upsertTable{
		name: "request_logs",
		cols: []string{
			"user_key", "day", "created_at", "profile", "model", "protocol", "client",
			"turn_kind", "points_mode", "reasoning_effort", "input_tokens", "output_tokens",
			"cache_read_tokens", "cache_creation_tokens", "weighted_tokens",
			"billing_weighted_tokens", "point_rate", "duration_ms",
		},
	}
	return s.execInsert(ctx, tx, table, rows)
}
