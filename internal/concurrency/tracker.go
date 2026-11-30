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
	"sort"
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

	// 秒级环：最近 6 小时，仅内存（与旧版一致，多实例各自观测，不落库）。
	sec     map[int64]*secBucket
	secLast time.Time
}

type secBucket struct {
	requests int64
	activeMS int64
	peak     int64
}

// SecondPoint 是秒级并发的单桶数据。
type SecondPoint struct {
	Second   int64
	Requests int64
	ActiveMS int64
	Peak     int64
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
	t.rollSecondsLocked(now)
	b := t.secBucketLocked(now.UnixMilli() / 1000)
	b.requests++
	t.inflight++
	t.requests++
	if t.inflight > t.peak {
		t.peak = t.inflight
	}
	if t.inflight > b.peak {
		b.peak = t.inflight
	}
}

// Exit marks one request as finished.
func (t *Tracker) Exit() {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rollSecondsLocked(now)
	if t.inflight > 0 {
		t.inflight--
	}
}

// rollSecondsLocked 把自上次滚动以来的在途时长记到起始秒桶，并修剪 6 小时前的桶。
func (t *Tracker) rollSecondsLocked(now time.Time) {
	if t.sec == nil {
		t.sec = make(map[int64]*secBucket)
		t.secLast = now
		return
	}
	lastSec := t.secLast.UnixMilli() / 1000
	curSec := now.UnixMilli() / 1000
	if curSec == lastSec {
		return
	}
	if elapsed := now.Sub(t.secLast); elapsed > 0 && t.inflight > 0 {
		b := t.secBucketLocked(lastSec)
		b.activeMS += t.inflight * elapsed.Milliseconds()
		if t.inflight > b.peak {
			b.peak = t.inflight
		}
	}
	t.secLast = now
	cutoff := curSec - 6*3600
	for k := range t.sec {
		if k < cutoff {
			delete(t.sec, k)
		}
	}
}

func (t *Tracker) secBucketLocked(sec int64) *secBucket {
	b := t.sec[sec]
	if b == nil {
		b = &secBucket{}
		t.sec[sec] = b
	}
	return b
}

// Seconds 返回 [fromMs,toMs] 内的秒级桶（按秒升序）。缺失的秒不补零。
func (t *Tracker) Seconds(fromMs, toMs int64) []SecondPoint {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rollSecondsLocked(t.now())
	fromSec := fromMs / 1000
	toSec := toMs / 1000
	out := make([]SecondPoint, 0, 64)
	for sec, b := range t.sec {
		if sec < fromSec || sec > toSec {
			continue
		}
		out = append(out, SecondPoint{Second: sec, Requests: b.requests, ActiveMS: b.activeMS, Peak: b.peak})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Second < out[j].Second })
	return out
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
	t.rollSecondsLocked(now)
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
