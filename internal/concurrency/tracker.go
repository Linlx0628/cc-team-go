// Package concurrency samples in-flight gateway requests into the
// concurrency_minute table used by the admin concurrency workspace.
//
// The legacy implementation kept a per-minute accumulator in memory and
// flushed it every 30 seconds; this tracker does the same (with a 10s flush to
// bound loss on crash) and is safe to call from every gateway request.
package concurrency

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"cc-team-go/internal/db"
)

// Tracker samples concurrent requests per minute.
type Tracker struct {
	db  *sql.DB
	d   *db.Dialect
	log *slog.Logger
	now func() time.Time

	mu       sync.Mutex
	inflight int64
	peak     int64
	minute   int64
	activeMS int64
	requests int64
	last     time.Time
}

// New creates a tracker bound to the given database handle.
func New(sqlDB *sql.DB, d *db.Dialect, log *slog.Logger) *Tracker {
	if log == nil {
		log = slog.Default()
	}
	return &Tracker{db: sqlDB, d: d, log: log, now: time.Now}
}

// SetClock overrides the clock (tests).
func (t *Tracker) SetClock(fn func() time.Time) {
	if fn != nil {
		t.now = fn
	}
}

// Enter marks one request as started.
func (t *Tracker) Enter() {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.roll(now)
	t.inflight++
	t.requests++
	if t.inflight > t.peak {
		t.peak = t.inflight
	}
}

// Exit marks one request as finished.
func (t *Tracker) Exit() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.inflight > 0 {
		t.inflight--
	}
}

// Snapshot returns the current in-flight count (diagnostics/tests).
func (t *Tracker) Snapshot() (inflight, peak int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inflight, t.peak
}

// Run flushes the current minute bucket every 10 seconds until ctx is done,
// then performs a final flush.
func (t *Tracker) Run(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	defer t.flush(context.Background())
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			t.flush(ctx)
		}
	}
}

// roll advances the accumulated active-ms to the current minute, flushing the
// previous minute bucket when the clock crossed a boundary.
func (t *Tracker) roll(now time.Time) {
	cur := now.UnixMilli() / 60000
	if t.minute == 0 {
		t.minute = cur
		t.last = now
		return
	}
	if cur != t.minute {
		t.writeLocked(t.minute, t.activeMS, t.peak, t.requests)
		t.minute = cur
		t.activeMS = 0
		t.peak = t.inflight
		t.requests = 0
		t.last = now
		return
	}
	if !t.last.IsZero() {
		elapsed := now.Sub(t.last)
		if elapsed > 0 {
			t.activeMS += t.inflight * elapsed.Milliseconds()
			t.last = now
		}
	}
}

// flush persists the current bucket without resetting it, so a crash loses at
// most the last interval. The minute row is upserted with cumulative values.
func (t *Tracker) flush(ctx context.Context) {
	if t.db == nil || t.d == nil {
		return
	}
	t.mu.Lock()
	now := t.now()
	t.roll(now)
	minute, activeMS, peak, requests := t.minute, t.activeMS, t.peak, t.requests
	t.mu.Unlock()
	if minute == 0 {
		return
	}
	if err := t.write(ctx, minute, activeMS, peak, requests); err != nil {
		t.log.Warn("concurrency flush", "error", err)
	}
}

func (t *Tracker) writeLocked(minute, activeMS, peak, requests int64) {
	if t.db == nil || t.d == nil {
		return
	}
	if err := t.write(context.Background(), minute, activeMS, peak, requests); err != nil {
		t.log.Warn("concurrency flush", "error", err)
	}
}

func (t *Tracker) write(ctx context.Context, minute, activeMS, peak, requests int64) error {
	stmt := "INSERT INTO concurrency_minute (minute, active_ms, peak, requests) VALUES (?, ?, ?, ?) ON CONFLICT(minute) DO UPDATE SET active_ms=excluded.active_ms, peak=excluded.peak, requests=excluded.requests"
	if t.d.Name() == "mysql" {
		stmt = "INSERT INTO concurrency_minute (minute, active_ms, peak, requests) VALUES (?, ?, ?, ?) ON DUPLICATE KEY UPDATE active_ms=VALUES(active_ms), peak=VALUES(peak), requests=VALUES(requests)"
	}
	_, err := t.db.ExecContext(ctx, t.d.Rebind(stmt), minute, activeMS, peak, requests)
	return err
}
