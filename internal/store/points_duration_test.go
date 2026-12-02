package store

import (
	"context"
	"testing"
	"time"
)

// TestPointRequestDuration ensures the duration_ms column round-trips through
// the async point writer used by the gateway.
func TestPointRequestDuration(t *testing.T) {
	st, sqlDB := newTestStore(t)
	now := time.Now()
	if err := st.RecordPointsBatch(context.Background(), []PointRecord{{
		UserKey:               "jx-duration-test",
		At:                    now,
		Day:                   now.Format("2006-01-02"),
		Profile:               "glm",
		Model:                 "glm-5.3",
		Protocol:              "anthropic",
		Client:                "unit-test",
		InputTokens:           10,
		OutputTokens:          20,
		BillingWeightedTokens: 100,
		PointRate:             1,
		DurationMs:            1234,
	}}); err != nil {
		t.Fatalf("RecordPointsBatch: %v", err)
	}
	var got int64
	if err := sqlDB.QueryRow(`SELECT duration_ms FROM point_requests WHERE user_key = ?`, "jx-duration-test").Scan(&got); err != nil {
		t.Fatalf("query duration_ms: %v", err)
	}
	if got != 1234 {
		t.Fatalf("duration_ms = %d, want 1234", got)
	}
}
