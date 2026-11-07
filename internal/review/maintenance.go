package review

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// writeProbeFile verifies the workspace is writable (self-check).
func writeProbeFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte("ok"), 0o600); err != nil {
		return err
	}
	return os.Remove(path)
}

// ReapExpiredLeases recovers runs whose worker lease expired. It ONLY touches
// rows with an expired lease (never the old full-table reapStale, D-02): queued
// rows have no lease and stay queued for the next poller.
func (s *Service) ReapExpiredLeases(ctx context.Context) (int, error) {
	now := s.nowTime()
	rows, err := s.query(ctx,
		`SELECT id, repo_id, branch, status FROM code_review_runs
		 WHERE status IN ('queued','syncing','running','parsing')
		   AND lease_until_ms IS NOT NULL AND lease_until_ms < ?`, now.UnixMilli())
	if err != nil {
		return 0, err
	}
	type expired struct {
		id     int64
		repoID string
		branch string
		status Status
	}
	var list []expired
	for rows.Next() {
		var e expired
		var st string
		var repoID, branch sql.NullString
		if err := rows.Scan(&e.id, &repoID, &branch, &st); err != nil {
			rows.Close()
			return 0, err
		}
		e.repoID, e.branch, e.status = repoID.String, branch.String, Status(st)
		list = append(list, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	nowISO := isoTime(now)
	for _, e := range list {
		fields := finishRunLeaseFields(map[string]any{
			"status":      StatusFailed,
			"error":       "任务租约过期(工作进程可能已崩溃),未完成",
			"error_class": "lease_expired",
			"finished_at": nowISO,
		})
		if err := s.setRun(ctx, e.id, fields); err != nil {
			return 0, err
		}
		if e.branch != "" && e.repoID != "" {
			if err := s.RecordFailure(ctx, e.repoID, e.branch, e.id, StatusFailed); err != nil {
				s.logger.Warn("记录租约过期失败计数失败", "run", e.id, "err", err)
			}
		}
		// Release a stale repo-busy lease only when it is already expired.
		if e.repoID != "" {
			if _, err := s.exec(ctx, `UPDATE code_review_repo_state SET queued_at = NULL WHERE repo_id = ? AND branch = '' AND queued_at IS NOT NULL AND queued_at < ?`, e.repoID, nowISO); err != nil {
				s.logger.Warn("清理过期仓库租约失败", "repo", e.repoID, "err", err)
			}
		}
		s.emit(ctx, Event{Kind: EventFailure, RunID: e.id, Status: StatusFailed, Message: "任务租约过期", AtMs: now.UnixMilli()})
		s.logger.Warn("回收过期租约", "run", e.id, "repo", e.repoID, "status", e.status)
	}
	return len(list), nil
}

// PruneIfNewDay prunes old runs at most once per Beijing day.
func (s *Service) PruneIfNewDay(ctx context.Context, now time.Time) (bool, error) {
	day, _ := beijingParts(now)
	s.maintMu.Lock()
	if s.lastPruneDay == day {
		s.maintMu.Unlock()
		return false, nil
	}
	s.maintMu.Unlock()
	n, err := s.Prune(ctx, now)
	if err != nil {
		return false, err
	}
	s.maintMu.Lock()
	s.lastPruneDay = day
	s.maintMu.Unlock()
	if n > 0 {
		s.logger.Info("清理历史运行", "runs", n)
	}
	return n > 0, nil
}

// Prune deletes runs older than runRetentionDays and keeps at most
// keepRunsPerRepo runs per repository (old prune contract).
func (s *Service) Prune(ctx context.Context, now time.Time) (int, error) {
	cfg := s.Config()
	retention := time.Duration(cfg.RunRetentionDays) * 24 * time.Hour
	if cfg.RunRetentionDays <= 0 {
		retention = 90 * 24 * time.Hour
	}
	cutoff := isoTime(now.Add(-retention))
	keep := cfg.KeepRunsPerRepo
	if keep <= 0 {
		keep = 50
	}
	type victim struct {
		id      int64
		rawPath string
	}
	seen := map[int64]bool{}
	var victims []victim
	collect := func(rows *sql.Rows) error {
		defer rows.Close()
		for rows.Next() {
			var v victim
			var raw sql.NullString
			if err := rows.Scan(&v.id, &raw); err != nil {
				return err
			}
			v.rawPath = raw.String
			if !seen[v.id] {
				seen[v.id] = true
				victims = append(victims, v)
			}
			if len(victims) >= 5000 {
				return nil
			}
		}
		return rows.Err()
	}
	rows, err := s.query(ctx, `SELECT id, raw_path FROM code_review_runs WHERE created_at < ? ORDER BY id LIMIT 5000`, cutoff)
	if err != nil {
		return 0, err
	}
	if err := collect(rows); err != nil {
		return 0, err
	}
	for _, repo := range cfg.Repos {
		var keepID int64
		err := s.queryRow(ctx, `SELECT id FROM code_review_runs WHERE repo_id = ? ORDER BY id DESC LIMIT 1 OFFSET ?`, repo.ID, keep-1).Scan(&keepID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return 0, err
		}
		rows, err := s.query(ctx, `SELECT id, raw_path FROM code_review_runs WHERE repo_id = ? AND id < ? ORDER BY id LIMIT 5000`, repo.ID, keepID)
		if err != nil {
			return 0, err
		}
		if err := collect(rows); err != nil {
			return 0, err
		}
	}
	if len(victims) == 0 {
		return 0, nil
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	for start := 0; start < len(victims); start += 500 {
		end := start + 500
		if end > len(victims) {
			end = len(victims)
		}
		chunk := victims[start:end]
		ids := make([]any, len(chunk))
		for i, v := range chunk {
			ids[i] = v.id
		}
		if _, err := tx.ExecContext(ctx, s.dialect.Rebind(`DELETE FROM code_review_comments WHERE run_id IN (`+placeholders(len(chunk))+`)`), ids...); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, s.dialect.Rebind(`DELETE FROM code_review_runs WHERE id IN (`+placeholders(len(chunk))+`)`), ids...); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	for _, v := range victims {
		s.unlinkReport(v.rawPath)
	}
	return len(victims), nil
}

// unlinkReport deletes a report artifact, guarded to the runs directory.
func (s *Service) unlinkReport(rawPath string) {
	if strings.TrimSpace(rawPath) == "" {
		return
	}
	runsDir := s.workspace.RunsDir()
	resolved, err := filepath.Abs(rawPath)
	if err != nil {
		return
	}
	root, err := filepath.Abs(runsDir)
	if err != nil || !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
		return
	}
	if err := os.Remove(resolved); err == nil {
		s.logger.Info("删除评审报告文件", "path", resolved)
	}
}

// DeleteRunResult reports whether a delete was refused because the run is live.
type DeleteRunResult struct {
	InFlight bool `json:"inFlight"`
	Run      *Run `json:"run,omitempty"`
}

// DeleteRun deletes one finished run (comments + report + run row) and refreshes
// the repo state summary.
func (s *Service) DeleteRun(ctx context.Context, runID int64) (*DeleteRunResult, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, nil
	}
	if IsActive(run.Status) {
		return &DeleteRunResult{InFlight: true, Run: run}, nil
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, s.dialect.Rebind(`DELETE FROM code_review_comments WHERE run_id = ?`), runID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, s.dialect.Rebind(`DELETE FROM code_review_runs WHERE id = ?`), runID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.unlinkReport(run.RawPath)
	if err := s.RefreshRepoState(ctx, run.RepoID, run.Branch); err != nil {
		s.logger.Warn("刷新仓库状态失败", "repo", run.RepoID, "err", err)
	}
	return &DeleteRunResult{Run: run}, nil
}

// RefreshRepoState recomputes last_run_* and consecutive_failures from the most
// recent runs (old refreshRepoState; never touches last_commit/queued_at).
func (s *Service) RefreshRepoState(ctx context.Context, repoID, branch string) error {
	rows, err := s.query(ctx,
		`SELECT status, COALESCE(finished_at, created_at) FROM code_review_runs
		 WHERE repo_id = ? AND COALESCE(branch, '') = ? ORDER BY id DESC LIMIT 50`, repoID, branch)
	if err != nil {
		return err
	}
	defer rows.Close()
	var (
		lastStatus string
		lastRunAt  string
		picked     bool
		failures   int
		stop       bool
	)
	for rows.Next() {
		var st string
		var at sql.NullString
		if err := rows.Scan(&st, &at); err != nil {
			return err
		}
		if !picked {
			picked = true
			lastStatus, lastRunAt = st, at.String
		}
		if stop {
			continue
		}
		if IsTerminalOK(Status(st)) {
			stop = true
			continue
		}
		failures++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !picked {
		return s.upsertState(ctx, repoID, branch, map[string]any{
			"last_run_id": nil, "last_status": nil, "last_run_at": nil,
			"consecutive_failures": 0, "updated_at": isoTime(s.nowTime()),
		})
	}
	return s.upsertState(ctx, repoID, branch, map[string]any{
		"last_status":          lastStatus,
		"last_run_at":          lastRunAt,
		"consecutive_failures": failures,
		"updated_at":           isoTime(s.nowTime()),
	})
}

// ClearData wipes review runs/comments/state (old clearData), optionally the
// repository clones too.
func (s *Service) ClearData(ctx context.Context, includeWorkspace bool) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, table := range []string{"code_review_comments", "code_review_runs", "code_review_repo_state"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+s.quoteIdent(table)); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if entries, err := os.ReadDir(s.workspace.RunsDir()); err == nil {
		for _, en := range entries {
			_ = os.RemoveAll(filepath.Join(s.workspace.RunsDir(), en.Name()))
		}
	}
	if includeWorkspace {
		root, err := filepath.Abs(s.workspace.Root)
		if err == nil {
			if repos, err := filepath.Abs(s.workspace.ReposDir()); err == nil && strings.HasPrefix(repos, root+string(filepath.Separator)) {
				if err := os.RemoveAll(repos); err != nil {
					return fmt.Errorf("review: 清理仓库工作区: %w", err)
				}
				if err := os.MkdirAll(repos, 0o700); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
