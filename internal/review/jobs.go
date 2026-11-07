package review

import (
	"context"
	"sync"
	"time"
)

// Run is the review-worker main loop (used as platform.Hooks.Background).
//
// Each pass drains expired leases and runs the scheduler tick, then claims as
// many queued runs as the worker pool allows. Claiming is atomic in the DB, so
// several review-worker processes can share the same queue.
func (s *Service) Run(ctx context.Context) error {
	parallel := s.maxParallel()
	s.logger.Info("review worker 启动", "tick", s.tick.String(), "lease", s.lease.String(), "workers", parallel)
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	pass := func() { s.runPass(ctx, sem, &wg) }
	pass()
	ticker := time.NewTicker(s.tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.logger.Info("review worker 停止:等待进行中的任务结束")
			wg.Wait()
			return nil
		case <-ticker.C:
			pass()
		}
	}
}

func (s *Service) maxParallel() int {
	n := s.Config().MaxParallelJobs
	if n < 1 {
		n = 2
	}
	if n > 4 {
		n = 4
	}
	return n
}

// runPass does one scheduling pass and starts claimed runs.
func (s *Service) runPass(ctx context.Context, sem chan struct{}, wg *sync.WaitGroup) {
	if ctx.Err() != nil {
		return
	}
	if n, err := s.ReapExpiredLeases(ctx); err != nil {
		s.logger.Warn("回收过期租约失败", "err", err)
	} else if n > 0 {
		s.logger.Info("回收过期租约", "runs", n)
	}
	if _, err := s.Tick(ctx); err != nil {
		s.logger.Warn("调度 tick 失败", "err", err)
	}
	for ctx.Err() == nil && len(sem) < cap(sem) {
		claim, err := s.ClaimRun(ctx)
		if err != nil {
			s.logger.Warn("领取任务失败", "err", err)
			return
		}
		if claim == nil {
			return
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(c *Claim) {
			defer wg.Done()
			defer func() { <-sem }()
			defer s.releaseRepoLeaseBestEffort(c.RepoID, c.LeaseUntil)
			defer s.setInProcessBusy(c.RepoID, false)
			defer s.setActive(c.Run.ID, false)
			s.setActive(c.Run.ID, true)
			s.logger.Info("开始执行评审任务", "run", c.Run.ID, "repo", c.RepoID, "attempt", c.Run.Attempt)
			if err := s.executeRun(ctx, c.Run, c.Owner); err != nil {
				s.logger.Error("评审任务异常结束", "run", c.Run.ID, "err", err)
			}
		}(claim)
	}
}

// setActive tracks run ids executing in this process.
func (s *Service) setActive(runID int64, active bool) {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	if active {
		s.active[runID] = true
	} else {
		delete(s.active, runID)
	}
}

// ActiveRuns returns how many runs are executing in this process (metrics).
func (s *Service) ActiveRuns() int {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	return len(s.active)
}
