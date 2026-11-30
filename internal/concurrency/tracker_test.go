package concurrency

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/migrations"
)

func TestTrackerFlushesMinute(t *testing.T) {
	sqlDB, d, err := db.Open(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "c.db")})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	ctx := context.Background()
	if err := db.Migrate(ctx, sqlDB, d, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	clock := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	tr := New(sqlDB, d, nil)
	tr.SetClock(func() time.Time { return clock })

	tr.Enter()
	tr.Enter()
	clock = clock.Add(2 * time.Second)
	tr.Exit()
	clock = clock.Add(1 * time.Second)
	tr.flush(ctx)

	var minute, activeMS, peak, requests int64
	row := sqlDB.QueryRowContext(ctx, d.Rebind("SELECT minute, active_ms, peak, requests FROM concurrency_minute"))
	if err := row.Scan(&minute, &activeMS, &peak, &requests); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if requests != 2 || peak != 2 {
		t.Fatalf("requests=%d peak=%d", requests, peak)
	}
	if activeMS < 3000 {
		t.Fatalf("active_ms = %d, want >= 3000", activeMS)
	}

	// Second flush within the same minute upserts instead of duplicating.
	clock = clock.Add(1 * time.Second)
	tr.flush(ctx)
	var rows int
	if err := sqlDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM concurrency_minute").Scan(&rows); err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 1 {
		t.Fatalf("rows = %d, want 1", rows)
	}
}

func TestSecondsRing(t *testing.T) {
	tr := New(nil, nil, nil)
	base := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	now := base
	tr.SetClock(func() time.Time { return now })

	tr.Enter()
	tr.Enter()
	now = base.Add(2 * time.Second)
	tr.Exit()
	now = base.Add(3 * time.Second)
	tr.Exit()

	pts := tr.Seconds(base.Add(-time.Second).UnixMilli(), base.Add(5*time.Second).UnixMilli())
	if len(pts) == 0 {
		t.Fatal("no second buckets")
	}
	var requests, active, peak int64
	for _, p := range pts {
		requests += p.Requests
		active += p.ActiveMS
		if p.Peak > peak {
			peak = p.Peak
		}
	}
	if requests != 2 {
		t.Fatalf("requests=%d want 2", requests)
	}
	if peak != 2 {
		t.Fatalf("peak=%d want 2", peak)
	}
	if active < 5000 {
		t.Fatalf("active=%d want >=5000", active)
	}
}
