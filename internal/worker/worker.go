// Package worker runs periodic background jobs. It is the Go replacement for
// the Node project's setInterval tasks (quota adjustment, pruning, upstream
// quota refresh, production alerts, export cleanup, ...).
//
// In multi-instance deployments only one instance may run the jobs at a time.
// The scheduler therefore elects a leader through the shared state store
// (SetNX + TTL renewal) and hands leadership over automatically when the
// current leader stops renewing its lease.
package worker

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"cc-team-go/internal/state"
)

// Job is one periodic background task.
type Job struct {
	// Name is used in logs and must be unique.
	Name string
	// Interval is the period between the end of one run and the start of the
	// next. Zero means one minute.
	Interval time.Duration
	// Timeout bounds one run. Zero means 80% of Interval (at least 5s).
	Timeout time.Duration
	// Run performs the work. An error is logged; the loop keeps running.
	Run func(ctx context.Context) error
}

// Scheduler owns the job goroutines and the leader lease.
type Scheduler struct {
	store     state.Store
	log       *slog.Logger
	jobs      []Job
	leaderKey string
	leaderTTL time.Duration
	renew     time.Duration
	now       func() time.Time
}

// New builds a scheduler. A nil store runs every job on every instance (lite
// deployments); a non-nil store enables leader election.
func New(st state.Store, log *slog.Logger, jobs ...Job) *Scheduler {
	if log == nil {
		log = slog.Default()
	}
	return &Scheduler{
		store:     st,
		log:       log,
		jobs:      jobs,
		leaderKey: "worker:leader",
		leaderTTL: 30 * time.Second,
		renew:     10 * time.Second,
		now:       time.Now,
	}
}

// SetLeaderTiming overrides the default lease timing (used by tests and by
// operators tuning failover speed).
func (s *Scheduler) SetLeaderTiming(ttl, renew time.Duration) {
	if ttl > 0 {
		s.leaderTTL = ttl
	}
	if renew > 0 {
		s.renew = renew
	}
}

// Names returns the configured job names in order.
func (s *Scheduler) Names() []string {
	out := make([]string, 0, len(s.jobs))
	for _, j := range s.jobs {
		out = append(out, j.Name)
	}
	return out
}

// Run blocks until ctx is cancelled. It never returns a non-nil error: job
// failures are logged, not propagated (the worker process should stay up).
func (s *Scheduler) Run(ctx context.Context) error {
	if len(s.jobs) == 0 {
		<-ctx.Done()
		return nil
	}
	if s.store == nil {
		s.runAll(ctx)
		return nil
	}

	token := newToken()
	var (
		leaderCancel context.CancelFunc
		wg           sync.WaitGroup
	)
	ticker := time.NewTicker(s.renew)
	defer ticker.Stop()

	stopLeader := func() {
		if leaderCancel != nil {
			leaderCancel()
			leaderCancel = nil
			wg.Wait()
		}
	}
	defer stopLeader()

	for {
		if leaderCancel == nil {
			if s.acquire(ctx, token) {
				leaderCtx, cancel := context.WithCancel(ctx)
				leaderCancel = cancel
				wg.Add(1)
				go func() {
					defer wg.Done()
					s.runAll(leaderCtx)
				}()
				s.log.Info("worker: became leader", "jobs", s.Names())
			}
		} else if !s.renewLease(ctx, token) {
			s.log.Warn("worker: lost leadership")
			stopLeader()
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (s *Scheduler) acquire(ctx context.Context, token string) bool {
	ok := s.store.SetNX(ctx, s.leaderKey, token, s.leaderTTL)
	return ok
}

func (s *Scheduler) renewLease(ctx context.Context, token string) bool {
	current, ok := s.store.Get(ctx, s.leaderKey)
	if !ok || current != token {
		return false
	}
	s.store.Set(ctx, s.leaderKey, token, s.leaderTTL)
	return true
}

// runAll starts one goroutine per job and waits for all of them to return
// (which happens when ctx is cancelled).
func (s *Scheduler) runAll(ctx context.Context) {
	var wg sync.WaitGroup
	for _, job := range s.jobs {
		job := job
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.loop(ctx, job)
		}()
	}
	wg.Wait()
}

func (s *Scheduler) loop(ctx context.Context, job Job) {
	interval := job.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	// Spread replicas that restart at the same moment.
	if delay := jitter(interval / 10); delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.runOnce(ctx, job); err != nil && ctx.Err() == nil {
				s.log.Warn("worker: job failed", "job", job.Name, "error", err)
			}
		}
	}
}

func (s *Scheduler) runOnce(ctx context.Context, job Job) (err error) {
	timeout := job.Timeout
	if timeout <= 0 {
		timeout = job.Interval * 4 / 5
		if timeout < 5*time.Second {
			timeout = 5 * time.Second
		}
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := s.now()
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
			s.log.Error("worker: job panicked", "job", job.Name, "panic", r)
		}
		if err == nil {
			s.log.Debug("worker: job finished", "job", job.Name, "elapsed", s.now().Sub(start).String())
		}
	}()
	err = job.Run(runCtx)
	if errors.Is(err, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return err
}

func jitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(max)))
}

func newToken() string {
	var b [12]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		return fmt.Sprintf("worker-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
