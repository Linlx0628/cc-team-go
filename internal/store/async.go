package store

import (
	"context"
	"time"
)

// batchItem is one queued unit of work for the asynchronous writer. Exactly one
// of the two pointers is set.
type batchItem struct {
	usage *UsageEvent
	point *PointRecord
}

// AsyncStats is a snapshot of the background writer counters (useful for
// /health and /metrics exposure).
type AsyncStats struct {
	Queued        int64
	Written       int64
	PointsWritten int64
	Failed        int64
	SyncFallbacks int64
	Flushes       int64
	Pending       int
}

// WriteRetries bounds how often a failed batch is retried before its items are
// dropped and counted as failed.
const WriteRetries = 3

func (s *Store) batchSize() int {
	if s.BatchSize <= 0 {
		return DefaultBatchSize
	}
	return s.BatchSize
}

func (s *Store) flushInterval() time.Duration {
	if s.FlushInterval <= 0 {
		return DefaultFlushInterval
	}
	return s.FlushInterval
}

func (s *Store) writeTimeout() time.Duration {
	if s.WriteTimeout <= 0 {
		return DefaultWriteTimeout
	}
	return s.WriteTimeout
}

// AsyncStats returns the current writer counters.
func (s *Store) AsyncStats() AsyncStats {
	return AsyncStats{
		Queued:        s.queued.Load(),
		Written:       s.written.Load(),
		PointsWritten: s.pointsWritten.Load(),
		Failed:        s.failed.Load(),
		SyncFallbacks: s.syncFallbacks.Load(),
		Flushes:       s.flushes.Load(),
		Pending:       s.pendingLen(),
	}
}

// Start launches the background writer. It is idempotent. The writer stops
// when ctx is cancelled or Shutdown is called, flushing what remains first.
func (s *Store) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		s.started.Store(true)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer close(s.done)
			defer s.started.Store(false)
			s.loop(ctx)
		}()
	})
}

// Wait blocks until the background writer has stopped.
func (s *Store) Wait() { s.wg.Wait() }

// Shutdown stops the background writer after flushing pending events. When the
// writer was never started it simply flushes the channels synchronously.
func (s *Store) Shutdown(ctx context.Context) error {
	if !s.started.Load() {
		return s.Flush(ctx)
	}
	s.stopOnce.Do(func() { close(s.stop) })
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RecordAsync enqueues one usage event for the background writer. It returns
// false when the queue is full and the event had to be written synchronously
// (the write may then be slower than usual for the caller).
func (s *Store) RecordAsync(ctx context.Context, ev UsageEvent) bool {
	prepared, _ := prepareUsage([]UsageEvent{ev}, time.Now())
	if len(prepared) == 0 {
		return true
	}
	select {
	case s.queue <- prepared[0]:
		s.queued.Add(1)
		return true
	default:
		s.syncFallbacks.Add(1)
		if err := s.writeBatch(ctx, prepared, nil); err != nil {
			s.failed.Add(1)
			s.logf("store: synchronous fallback write failed: %v", err)
			return false
		}
		return false
	}
}

// RecordPointAsync enqueues one points record for the background writer.
func (s *Store) RecordPointAsync(ctx context.Context, rec PointRecord) bool {
	prepared := preparePoints([]PointRecord{rec}, time.Now())
	if len(prepared) == 0 {
		return true
	}
	select {
	case s.pointQueue <- prepared[0]:
		s.queued.Add(1)
		return true
	default:
		s.syncFallbacks.Add(1)
		if err := s.writeBatch(ctx, nil, prepared); err != nil {
			s.failed.Add(1)
			s.logf("store: synchronous points fallback write failed: %v", err)
			return false
		}
		return false
	}
}

// Flush drains the queues and writes everything currently buffered.
func (s *Store) Flush(ctx context.Context) error {
	s.drainQueues()
	if err := s.flushPending(ctx); err != nil {
		s.logf("store: flush failed: %v", err)
		return err
	}
	return nil
}

func (s *Store) loop(ctx context.Context) {
	ticker := time.NewTicker(s.flushInterval())
	defer ticker.Stop()
	for {
		select {
		case ev := <-s.queue:
			s.appendPending(batchItem{usage: &ev})
			if s.pendingLen() >= s.batchSize() {
				s.flushLogged(ctx)
			}
		case pr := <-s.pointQueue:
			s.appendPending(batchItem{point: &pr})
			if s.pendingLen() >= s.batchSize() {
				s.flushLogged(ctx)
			}
		case <-ticker.C:
			s.flushLogged(ctx)
		case <-s.stop:
			s.drainQueues()
			s.flushLogged(context.Background())
			return
		case <-ctx.Done():
			s.drainQueues()
			s.flushLogged(context.Background())
			return
		}
	}
}

func (s *Store) flushLogged(ctx context.Context) {
	if err := s.flushPending(ctx); err != nil {
		s.logf("store: background flush failed: %v", err)
	}
}

func (s *Store) appendPending(item batchItem) {
	s.pendingMu.Lock()
	s.pending = append(s.pending, item)
	s.pendingMu.Unlock()
}

func (s *Store) pendingLen() int {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	return len(s.pending) + len(s.queue) + len(s.pointQueue)
}

// drainQueues moves everything currently in the channels into the pending
// buffer without blocking on a closed/empty channel.
func (s *Store) drainQueues() {
	for {
		select {
		case ev := <-s.queue:
			s.appendPending(batchItem{usage: &ev})
		case pr := <-s.pointQueue:
			s.appendPending(batchItem{point: &pr})
		default:
			return
		}
	}
}

// takePending removes up to batchSize items from the pending buffer.
func (s *Store) takePending() []batchItem {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	n := s.batchSize()
	if n > len(s.pending) {
		n = len(s.pending)
	}
	out := make([]batchItem, n)
	copy(out, s.pending[:n])
	s.pending = append(s.pending[:0], s.pending[n:]...)
	return out
}

// flushPending writes all buffered items in batches until the buffer is empty.
func (s *Store) flushPending(ctx context.Context) error {
	for {
		items := s.takePending()
		if len(items) == 0 {
			return nil
		}
		usage := make([]UsageEvent, 0, len(items))
		points := make([]PointRecord, 0)
		for _, it := range items {
			if it.usage != nil {
				usage = append(usage, *it.usage)
			}
			if it.point != nil {
				points = append(points, *it.point)
			}
		}
		s.flushes.Add(1)
		if err := s.writeWithRetry(ctx, usage, points); err != nil {
			s.failed.Add(int64(len(items)))
			return err
		}
		s.written.Add(int64(len(usage)))
		s.pointsWritten.Add(int64(len(points)))
	}
}

// writeWithRetry retries a batch write with exponential backoff before giving
// up (the caller counts the whole batch as failed).
func (s *Store) writeWithRetry(ctx context.Context, usage []UsageEvent, points []PointRecord) error {
	var err error
	backoff := 50 * time.Millisecond
	for attempt := 0; attempt < WriteRetries; attempt++ {
		err = s.writeBatch(ctx, usage, points)
		if err == nil {
			return nil
		}
		if attempt == WriteRetries-1 {
			break
		}
		select {
		case <-time.After(backoff):
			backoff *= 2
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}
