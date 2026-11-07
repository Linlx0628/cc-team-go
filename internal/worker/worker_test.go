package worker

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"cc-team-go/internal/state"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func cancelAfter(t *testing.T, d time.Duration) (context.Context, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(d, cancel)
	t.Cleanup(func() {
		timer.Stop()
		cancel()
	})
	return ctx, cancel
}

func TestSchedulerRunsJobs(t *testing.T) {
	st := state.NewMemory("test:")
	var runs atomic.Int64
	s := New(st, testLogger(), Job{
		Name:     "tick",
		Interval: 20 * time.Millisecond,
		Timeout:  time.Second,
		Run: func(ctx context.Context) error {
			runs.Add(1)
			return nil
		},
	})
	s.SetLeaderTiming(500*time.Millisecond, 20*time.Millisecond)
	ctx, cancel := cancelAfter(t, 300*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := runs.Load(); got < 3 {
		t.Fatalf("runs = %d, want >= 3", got)
	}
}

func TestSchedulerRunsWithoutStore(t *testing.T) {
	var runs atomic.Int64
	s := New(nil, testLogger(), Job{
		Name:     "local",
		Interval: 20 * time.Millisecond,
		Run: func(ctx context.Context) error {
			runs.Add(1)
			return nil
		},
	})
	ctx, cancel := cancelAfter(t, 200*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := runs.Load(); got < 2 {
		t.Fatalf("runs = %d, want >= 2", got)
	}
}

func TestJobPanicIsRecovered(t *testing.T) {
	st := state.NewMemory("test:")
	var runs atomic.Int64
	s := New(st, testLogger(), Job{
		Name:     "panics",
		Interval: 20 * time.Millisecond,
		Run: func(ctx context.Context) error {
			runs.Add(1)
			panic("boom")
		},
	})
	s.SetLeaderTiming(500*time.Millisecond, 20*time.Millisecond)
	ctx, cancel := cancelAfter(t, 250*time.Millisecond)
	defer cancel()
	if err := s.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := runs.Load(); got < 3 {
		t.Fatalf("runs after panic = %d, want >= 3", got)
	}
}

func TestLeaderElectionRunsOnOneScheduler(t *testing.T) {
	st := state.NewMemory("test:")
	var a, b atomic.Int64
	mk := func(counter *atomic.Int64) *Scheduler {
		s := New(st, testLogger(), Job{
			Name:     "elected",
			Interval: 20 * time.Millisecond,
			Run: func(ctx context.Context) error {
				counter.Add(1)
				return nil
			},
		})
		s.SetLeaderTiming(300*time.Millisecond, 20*time.Millisecond)
		return s
	}
	s1, s2 := mk(&a), mk(&b)
	ctx, cancel := cancelAfter(t, 400*time.Millisecond)
	defer cancel()
	done := make(chan struct{}, 2)
	go func() { _ = s1.Run(ctx); done <- struct{}{} }()
	go func() { _ = s2.Run(ctx); done <- struct{}{} }()
	<-done
	<-done
	if a.Load() == 0 && b.Load() == 0 {
		t.Fatal("neither scheduler ran the job")
	}
	if a.Load() > 0 && b.Load() > 0 {
		t.Fatalf("both schedulers ran the job (a=%d b=%d), leader election failed", a.Load(), b.Load())
	}
}

func TestLeaderFailover(t *testing.T) {
	st := state.NewMemory("test:")
	var runs atomic.Int64
	job := func() Job {
		return Job{
			Name:     "failover",
			Interval: 20 * time.Millisecond,
			Run: func(ctx context.Context) error {
				runs.Add(1)
				return nil
			},
		}
	}
	s1 := New(st, testLogger(), job())
	s1.SetLeaderTiming(120*time.Millisecond, 20*time.Millisecond)
	s2 := New(st, testLogger(), job())
	s2.SetLeaderTiming(120*time.Millisecond, 20*time.Millisecond)

	ctx1, cancel1 := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = s1.Run(ctx1); close(done) }()
	time.Sleep(100 * time.Millisecond)
	cancel1()
	<-done

	ctx2, cancel2 := cancelAfter(t, 300*time.Millisecond)
	defer cancel2()
	before := runs.Load()
	if err := s2.Run(ctx2); err != nil {
		t.Fatalf("second scheduler: %v", err)
	}
	if runs.Load() <= before {
		t.Fatalf("second scheduler did not take over (runs=%d before=%d)", runs.Load(), before)
	}
}
