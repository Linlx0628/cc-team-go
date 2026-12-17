package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

func (s *Store) pointUsageTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "point_usage",
		cols: []string{"user_key", "granularity", "bucket_start", "billing_weighted_tokens", "requests", "updated_at"},
		pk:   []string{"user_key", "granularity", "bucket_start"},
		updates: []string{
			sums("billing_weighted_tokens"),
			sums("requests"),
			"updated_at = " + s.greatest("{t}updated_at", "{x}updated_at"),
		},
	}
}

// Point granularities stored in point_usage.granularity.
const (
	PointGranularityDay   = "day"
	PointGranularityWeek  = "week"
	PointGranularityMonth = "month"
)

// PointRecord is one points-billed request. It is persisted both as a raw row
// (point_requests, one per request) and as aggregated buckets
// (point_usage day/week/month).
type PointRecord struct {
	UserKey string
	At      time.Time
	// Day is the Beijing date; empty derives it from At.
	Day      string
	Profile  string
	Model    string
	Protocol string
	Client   string

	InputTokens           int64
	OutputTokens          int64
	CacheReadTokens       int64
	CacheCreationTokens   int64
	WeightedTokens        int64
	BillingWeightedTokens int64
	// PointRate is the points multiplier applied to this request.
	PointRate float64
	// TurnKind is the classified turn type ("" when unknown).
	TurnKind string
	// DurationMs is the end-to-end gateway request latency in milliseconds.
	DurationMs int64
	// ReasoningEffort is the requested effort level (e.g. high/max/budget:8000).
	ReasoningEffort string
}

func preparePoints(records []PointRecord, now time.Time) []PointRecord {
	out := make([]PointRecord, 0, len(records))
	for _, r := range records {
		if r.UserKey == "" {
			continue
		}
		if r.At.IsZero() {
			r.At = now
		}
		if r.Day == "" {
			r.Day = beijingDate(r.At)
		}
		out = append(out, r)
	}
	return out
}

// RecordPointsBatch persists points-billed requests in one transaction.
func (s *Store) RecordPointsBatch(ctx context.Context, records []PointRecord) error {
	if len(records) == 0 {
		return nil
	}
	prepared := preparePoints(records, time.Now())
	if len(prepared) == 0 {
		return nil
	}
	return s.writeBatch(ctx, nil, prepared)
}

// RecordUsageAndPoints persists usage accounting and points billing for the
// same batch in a single transaction (the legacy server wrote both together).
func (s *Store) RecordUsageAndPoints(ctx context.Context, usage []UsageEvent, points []PointRecord) error {
	if len(usage) == 0 && len(points) == 0 {
		return nil
	}
	now := time.Now()
	preparedUsage, _ := prepareUsage(usage, now)
	preparedPoints := preparePoints(points, now)
	if len(preparedUsage) == 0 && len(preparedPoints) == 0 {
		return nil
	}
	return s.writeBatch(ctx, preparedUsage, preparedPoints)
}

type pointUsageKey struct {
	userKey     string
	granularity string
	bucketStart string
}

type pointUsageAgg struct {
	billing  int64
	requests int64
	updated  int64
}

// writePoints aggregates the records into the three point_usage buckets and
// appends the raw point_requests rows, inside the caller's transaction.
func (s *Store) writePoints(ctx context.Context, tx *sql.Tx, records []PointRecord) error {
	buckets := make(map[pointUsageKey]*pointUsageAgg, len(records)*3)
	addBucket := func(userKey, granularity, bucket string, r PointRecord) {
		k := pointUsageKey{userKey, granularity, bucket}
		agg := buckets[k]
		if agg == nil {
			agg = &pointUsageAgg{}
			buckets[k] = agg
		}
		agg.billing += r.BillingWeightedTokens
		agg.requests++
		if ms := r.At.UnixMilli(); ms > agg.updated {
			agg.updated = ms
		}
	}
	for _, r := range records {
		addBucket(r.UserKey, PointGranularityDay, r.Day, r)
		addBucket(r.UserKey, PointGranularityWeek, weekStartDate(r.Day), r)
		addBucket(r.UserKey, PointGranularityMonth, monthStartDate(r.Day), r)
	}

	// point_usage: three rows per record, aggregated per bucket.
	rows := make([][]any, 0, len(buckets))
	for k, v := range buckets {
		rows = append(rows, []any{k.userKey, k.granularity, k.bucketStart, v.billing, v.requests, v.updated})
	}
	if err := s.execUpsert(ctx, tx, s.pointUsageTable(), rows); err != nil {
		return err
	}

	// point_requests: one raw row per request.
	raw := make([][]any, 0, len(records))
	for _, r := range records {
		raw = append(raw, []any{
			r.UserKey, r.Day, r.At.UnixMilli(), r.Profile, r.Model, r.Protocol, r.Client,
			r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheCreationTokens,
			r.WeightedTokens, r.BillingWeightedTokens, r.PointRate, r.TurnKind, r.DurationMs, r.ReasoningEffort,
		})
	}
	pointRequests := upsertTable{
		name: "point_requests",
		cols: []string{
			"user_key", "day", "created_at", "profile", "model", "protocol", "client",
			"input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens",
			"weighted_tokens", "billing_weighted_tokens", "point_rate", "turn_kind", "duration_ms", "reasoning_effort",
		},
	}
	if err := s.execInsert(ctx, tx, pointRequests, raw); err != nil {
		return err
	}
	return nil
}

// execInsert writes plain (non-upsert) inserted rows, one multi-row statement.
func (s *Store) execInsert(ctx context.Context, tx *sql.Tx, t upsertTable, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(t.name)
	b.WriteString(" (")
	b.WriteString(strings.Join(t.cols, ", "))
	b.WriteString(") VALUES ")
	placeholder := "(" + strings.TrimSuffix(strings.Repeat("?, ", len(t.cols)), ", ") + ")"
	for i := range rows {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(placeholder)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(b.String()), flattenRows(rows)...); err != nil {
		return fmt.Errorf("insert %s: %w", t.name, err)
	}
	return nil
}

// weekStartDate returns the Monday of the week containing a Beijing date.
func weekStartDate(day string) string {
	t, err := time.ParseInLocation("2006-01-02", day, cst)
	if err != nil {
		return day
	}
	wd := int(t.Weekday())
	if wd == 0 {
		wd = 7
	}
	return t.AddDate(0, 0, -(wd - 1)).Format("2006-01-02")
}

// monthStartDate returns the first day of the month containing a Beijing date.
func monthStartDate(day string) string {
	t, err := time.ParseInLocation("2006-01-02", day, cst)
	if err != nil {
		return day
	}
	return t.Format("2006-01") + "-01"
}
