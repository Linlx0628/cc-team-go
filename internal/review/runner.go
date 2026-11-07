package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Runner: one claimed run goes through the exact old state machine
// syncing -> running -> parsing -> terminal. The OCR resume loop, token
// accounting, review note and cursor rule are ports of lib/code-review.mjs.

var (
	errRunCanceled = errors.New("已按请求取消")
	errLeaseLost   = errors.New("任务租约丢失")
	errShutdown    = errors.New("服务停止")
)

// tokenTotals sums token usage over all resume rounds (budget accounting must
// see every round, not just the last one).
type tokenTotals struct {
	Input, Output, CacheRead, CacheWrite, Total int64
}

// counters is the users-table snapshot used for per-run attribution.
type counters struct {
	Requests, Input, Output int64
}

// runSession carries one in-flight execution.
type runSession struct {
	run    *Run
	owner  string
	cfg    Config
	repo   *Repo
	branch string
	manual bool
	auth   gitAuth
	dir    string
	// outPath/inputs are filled after the range is resolved.
	outPath string
	inputs  ReviewInputs

	startedAt time.Time

	procMu sync.Mutex
	proc   *os.Process

	mu       sync.Mutex
	canceled bool
	lost     bool
}

func (s *runSession) setProc(p *os.Process) {
	s.procMu.Lock()
	s.proc = p
	s.procMu.Unlock()
}

func (s *runSession) killProc() {
	s.procMu.Lock()
	p := s.proc
	s.procMu.Unlock()
	if p != nil {
		killProcessGroup(p, syscall.SIGTERM)
	}
}

func (s *runSession) markCanceled() {
	s.mu.Lock()
	s.canceled = true
	s.mu.Unlock()
}

func (s *runSession) markLost() {
	s.mu.Lock()
	s.lost = true
	s.mu.Unlock()
}

func (s *runSession) flags() (canceled, lost bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.canceled, s.lost
}

// executeRun drives one claimed run to a terminal state. The returned error is
// for logging only; terminal failures are already persisted.
func (s *Service) executeRun(ctx context.Context, run *Run, owner string) error {
	cfg := s.Config()
	repo := cfg.FindRepo(run.RepoID)
	if repo == nil || !repo.RepoEnabled() {
		return s.handleRunError(ctx, &runSession{run: run, cfg: cfg}, &terminalError{status: StatusFailed, msg: "仓库不存在或已停用", class: "config"})
	}
	branch := run.Branch
	if !IsValidBranch(branch) {
		branch = repo.RepoEffectiveBranch()
	}
	dir, err := s.workspace.RepoDir(repo.ID)
	if err != nil {
		return s.handleRunError(ctx, &runSession{run: run, cfg: cfg, repo: repo}, err)
	}
	execCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sess := &runSession{
		run: run, owner: owner, cfg: cfg, repo: repo, branch: branch,
		auth: authForRepo(*repo), dir: dir, startedAt: s.nowTime(),
	}
	stop := s.startRunWatchers(execCtx, sess, cancel)
	defer stop()
	if err := s.pipeline(execCtx, sess); err != nil {
		return s.handleRunError(ctx, sess, err)
	}
	return nil
}

// startRunWatchers runs the heartbeat and cancellation poller. A lost lease or
// a cancellation request kills the current OCR process group immediately.
func (s *Service) startRunWatchers(ctx context.Context, sess *runSession, cancel context.CancelFunc) func() {
	done := make(chan struct{})
	var once sync.Once
	hb := time.NewTicker(s.lease / 3)
	poll := time.NewTicker(2 * time.Second)
	go func() {
		defer hb.Stop()
		defer poll.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-hb.C:
				ok, err := s.heartbeatRun(context.WithoutCancel(ctx), sess.run.ID, sess.owner)
				if err != nil || !ok {
					sess.markLost()
					sess.killProc()
					cancel()
					return
				}
			case <-poll.C:
				canceled, lost, err := s.pollRunLease(context.WithoutCancel(ctx), sess.run.ID, sess.owner)
				if err != nil || lost {
					sess.markLost()
					sess.killProc()
					cancel()
					return
				}
				if canceled {
					sess.markCanceled()
					sess.killProc()
					cancel()
					return
				}
			}
		}
	}()
	return func() { once.Do(func() { close(done) }) }
}

// pipeline is the old startJob body up to persistReport.
func (s *Service) pipeline(ctx context.Context, sess *runSession) error {
	repo, cfg, run := sess.repo, sess.cfg, sess.run
	if err := s.setRun(ctx, run.ID, map[string]any{
		"status": StatusSyncing, "started_at": isoTime(s.nowTime()),
	}); err != nil {
		return err
	}
	if err := s.EnsureRepo(ctx, *repo, sess.dir, sess.branch); err != nil {
		return err
	}
	head, err := s.RevParseHEAD(ctx, sess.dir, sess.auth)
	if err != nil {
		return &terminalError{status: StatusFailed, msg: "无法解析目标提交", class: "git"}
	}
	manual := run.Trigger == TriggerManual && IsValidCommit(run.FromCommit) && IsValidCommit(run.ToCommit)
	sess.manual = manual
	to := head
	if manual {
		to = run.ToCommit
		// Persist the requested range before validating it: failed runs must
		// still show which commits they were asked to review.
		if err := s.setRun(ctx, run.ID, map[string]any{
			"from_commit": run.FromCommit, "to_commit": to, "range_mode": "range",
			"range_source": "manual",
			"range_note":   "手动补评：管理员显式指定的范围（不推进游标）",
		}); err != nil {
			return err
		}
		for _, sha := range []string{run.FromCommit, to} {
			if !s.CommitExists(ctx, sess.dir, sess.auth, sha) {
				return &terminalError{status: StatusFailed, class: "git", msg: fmt.Sprintf(
					"提交 %s 不在当前克隆里（工作区只拉取分支「%s」）:请先把该仓库分支改成包含它的分支，再按范围补评",
					sha[:8], sess.branch)}
			}
		}
	}
	if canceled, lost := sess.flags(); canceled {
		return errRunCanceled
	} else if lost {
		return errLeaseLost
	}
	author := s.CommitAuthor(ctx, sess.dir, sess.auth, to)
	if author.Email != "" {
		_ = s.setRun(ctx, run.ID, map[string]any{"author_name": author.Name, "author_email": author.Email})
	}
	st, err := s.getState(ctx, repo.ID, sess.branch)
	if err != nil {
		return err
	}
	coldStart := cfg.ColdStartCommits
	if repo.Overrides.ColdStartCommits > 0 {
		coldStart = repo.Overrides.ColdStartCommits
	}
	var rng Range
	if manual {
		rng = s.ManualRange(ctx, sess.dir, sess.auth, run.FromCommit, to)
	} else {
		cursor := ""
		if st != nil {
			cursor = st.LastCommit
		}
		rng = s.ResolveRange(ctx, sess.dir, sess.auth, to, cursor, coldStart)
	}
	commits := s.ListCommits(ctx, sess.dir, sess.auth, rng.From, to)
	if err := s.setRun(ctx, run.ID, map[string]any{
		"status": StatusRunning, "from_commit": nullableString(rng.From), "to_commit": to,
		"range_mode": rng.Mode, "range_source": rng.Source, "range_note": nullableString(rng.Note),
		"commits_json": capCommitsJSON(commits.List), "commits_count": commits.Total,
	}); err != nil {
		return err
	}
	outPath := filepath.Join(s.workspace.RunsDir(), fmt.Sprintf("%d.json", run.ID))
	if err := os.MkdirAll(s.workspace.RunsDir(), 0o700); err != nil {
		return err
	}
	inputs, err := s.std.WriteReviewInputs(s.workspace.InputsDir(), composeBackground(*repo, cfg), s.nowTime())
	if err != nil {
		return &terminalError{status: StatusFailed, msg: err.Error(), class: "config"}
	}
	sess.outPath = outPath
	sess.inputs = inputs
	if err := s.setRun(ctx, run.ID, map[string]any{"standard_version": inputs.StandardVer}); err != nil {
		return err
	}
	bg := "(无业务背景)"
	if inputs.BackgroundPath != "" {
		bg = " + 业务背景"
	}
	s.logger.Info("评审标准已就绪", "run", run.ID, "standard", inputs.StandardVer, "background", bg)
	before := s.counterSnapshot(ctx, cfg.ProviderKey)
	timeoutMinutes := cfg.DefaultTimeoutMinutes
	if repo.Overrides.TimeoutMinutes > 0 {
		timeoutMinutes = repo.Overrides.TimeoutMinutes
	}
	hardCap := time.Duration(timeoutMinutes)*time.Minute + 5*time.Minute
	configuredRounds := cfg.AutoResumeRounds
	if configuredRounds < 0 {
		configuredRounds = 0
	}
	s.logger.Info("开始评审", "run", run.ID, "autoResumeRounds", configuredRounds,
		"llmRequestTimeoutSeconds", cfg.LLMRequestTimeoutSeconds)
	return s.resumeLoop(ctx, sess, rng, before, author, to, hardCap, configuredRounds)
}

// resumeLoop ports the old auto-resume loop exactly: resume only makes sense
// when the engine reported unreviewed items and can reuse the session.
func (s *Service) resumeLoop(ctx context.Context, sess *runSession, rng Range, before counters, author Author, to string, hardCap time.Duration, configuredRounds int) error {
	repo, cfg, run := sess.repo, sess.cfg, sess.run
	maxRounds := 1 + configuredRounds
	loop := AutoResume{Rounds: 0, Configured: configuredRounds, Max: maxRounds}
	var (
		report   *Report
		keptRaw  []byte
		resumeID string
		prevSeen = -1
		lastRes  CmdResult
		tokenSum tokenTotals
	)
	for round := 1; round <= maxRounds; round++ {
		args, err := BuildReviewArgs(cfg, *repo, rng, sess.dir, sess.outPath, sess.inputs, resumeID)
		if err != nil {
			return &terminalError{status: StatusFailed, msg: err.Error(), class: "config"}
		}
		res := s.RunReview(ctx, cfg, *repo, sess.dir, args, hardCap, func(p *os.Process) {
			sess.setProc(p)
		})
		sess.setProc(nil)
		lastRes = res
		if err := s.setRun(ctx, run.ID, map[string]any{"status": StatusParsing, "exit_code": res.Code}); err != nil {
			return err
		}
		if canceled, lost := sess.flags(); canceled {
			return errRunCanceled
		} else if lost {
			return errLeaseLost
		}
		next, rerr := ReadReport(s.workspace.Root, sess.outPath)
		if rerr != nil {
			if report != nil {
				// A resume round produced no readable report: the previous round
				// is still valid and already paid for — keep it.
				loop.Stopped = "unreadable"
				s.logger.Warn("续评输出不可用,保留上一轮结果", "run", run.ID, "err", rerr)
				break
			}
			status := StatusFailed
			msg := "评审输出不可用: " + rerr.Error()
			if res.TimedOut {
				status = StatusTimeout
				msg = "评审超时被终止(未产出报告)"
			}
			_ = s.setRun(context.WithoutCancel(ctx), run.ID, finishRunLeaseFields(map[string]any{
				"status": status, "error": sliceChars(msg, 500), "finished_at": isoTime(s.nowTime()),
			}))
			s.emit(context.WithoutCancel(ctx), Event{
				Kind: EventFailure, Repo: *repo, RunID: run.ID, Status: status,
				Branch: sess.branch, Mode: rng.Mode, To: to, Message: msg, AtMs: s.nowTime().UnixMilli(),
			})
			if len(res.Stderr) > 0 {
				s.logger.Warn("评审引擎 stderr", "run", run.ID, "stderr", sliceChars(string(res.Stderr), 300))
			}
			return nil
		}
		sm := next.Summary
		tokenSum.Input += sm.InputTokens
		tokenSum.Output += sm.OutputTokens
		tokenSum.CacheRead += sm.CacheReadTokens
		tokenSum.CacheWrite += sm.CacheWriteTokens
		tokenSum.Total += sm.TotalTokens
		seen := sm.FilesReviewed
		if next.Coverage != nil {
			seen = next.Coverage.Completed + next.Coverage.Reused
		}
		if report != nil && seen < prevSeen {
			// Progress regression: keep the previous, more complete report and
			// make the on-disk raw artifact match the persisted coverage again.
			loop.Stopped = "regressed"
			s.logger.Warn("续评结果反而更少,保留上一轮结果", "run", run.ID, "seen", seen, "prevSeen", prevSeen)
			if len(keptRaw) > 0 {
				if err := os.WriteFile(sess.outPath, keptRaw, 0o600); err != nil {
					s.logger.Warn("写回上一轮报告失败", "err", err)
				}
			}
			break
		}
		report = next
		if pretty, err := json.MarshalIndent(json.RawMessage(next.Raw), "", "  "); err == nil {
			keptRaw = pretty
		} else {
			keptRaw = next.Raw
		}
		gained := seen
		if prevSeen >= 0 {
			gained = seen - prevSeen
		}
		prevSeen = seen
		loop.Reused = 0
		loop.Pending = 0
		if next.Coverage != nil {
			loop.Reused = next.Coverage.Reused
			if next.Coverage.Failed > 0 {
				loop.Pending = next.Coverage.Failed
			}
		}
		if loop.Pending == 0 {
			break // fully reviewed: this is the terminal round
		}
		if round >= maxRounds {
			// Only an explicit cap hit gets a reason; auto-resume disabled (0)
			// must keep the old wording exactly.
			if maxRounds > 1 {
				loop.Stopped = "cap"
			}
			break
		}
		if next.SessionID == "" {
			loop.Stopped = "nosession"
			break
		}
		if s.BudgetExhausted(ctx) {
			loop.Stopped = "dailybudget"
			break
		}
		budgetStop := false
		if next.Coverage != nil {
			budgetStop = next.Coverage.BudgetExceeded
			for k := range next.Coverage.ByClass {
				if strings.Contains(strings.ToLower(k), "budget") {
					budgetStop = true
					break
				}
			}
		}
		if !budgetStop && gained <= 0 {
			loop.Stopped = "noprogress"
			break
		}
		resumeID = next.SessionID
		loop.Rounds++
		s.logger.Info("评审未评完,自动续评", "run", run.ID, "round", round,
			"pending", loop.Pending, "session", next.SessionID)
	}
	if report == nil {
		return &terminalError{status: StatusFailed, msg: "评审输出不可用: 引擎未产出报告", class: "ocr"}
	}
	// Whole-run totals replace the engine's per-round summary values.
	sm := &report.Summary
	sm.InputTokens = tokenSum.Input
	sm.OutputTokens = tokenSum.Output
	sm.CacheReadTokens = tokenSum.CacheRead
	sm.CacheWriteTokens = tokenSum.CacheWrite
	sm.TotalTokens = tokenSum.Total
	if sm.TotalTokens == 0 {
		sm.TotalTokens = tokenSum.Input + tokenSum.Output
	}
	sm.Elapsed = fmtElapsed(s.nowTime().Sub(sess.startedAt))
	if report.Coverage != nil {
		loop.Pending = 0
		if report.Coverage.Failed > 0 {
			loop.Pending = report.Coverage.Failed
		}
	} else {
		loop.Pending = 0
	}
	report.AutoResume = &loop
	after := s.counterSnapshot(ctx, cfg.ProviderKey)
	if err := s.persistReport(ctx, sess, report, before, after, lastRes, rng, author, to); err != nil {
		return err
	}
	// Manual back-fills never advance the cursor (nor the state row).
	if shouldAdvanceCursor(sess.manual, report.Status) {
		if err := s.AdvanceCursor(ctx, repo.ID, sess.branch, to, run.ID, report.Status); err != nil {
			return err
		}
	}
	return nil
}

// persistReport writes the terminal run fields, comments, notification and the
// human-readable note (old persistReport).
func (s *Service) persistReport(ctx context.Context, sess *runSession, report *Report, before, after counters, res CmdResult, rng Range, author Author, to string) error {
	run := sess.run
	repo := sess.repo
	cfg := sess.cfg
	sm := report.Summary
	fields := map[string]any{
		"status":              report.Status,
		"files_reviewed":      sm.FilesReviewed,
		"comments_count":      len(report.Comments),
		"dropped_comments":    report.DroppedComments,
		"input_tokens":        sm.InputTokens,
		"output_tokens":       sm.OutputTokens,
		"cache_read_tokens":   sm.CacheReadTokens,
		"cache_write_tokens":  sm.CacheWriteTokens,
		"elapsed_ms":          parseElapsed(sm.Elapsed),
		"attributed_requests": after.Requests - before.Requests,
		"attributed_input":    after.Input - before.Input,
		"attributed_output":   after.Output - before.Output,
		"ocr_model":           nullableString(report.LLM.Model),
		"ocr_provider":        nullableString(report.LLM.Provider),
		"session_id":          nullableString(report.SessionID),
		"warnings_json":       nullableString(capJSONList(report.Warnings, 200, 32768)),
		"files_json":          nullableString(capJSONList(report.Files, 500, 32768)),
		"tool_calls_json":     toolCallsJSON(report.ToolCalls),
		"unreviewed_count":    countUnreviewed(report),
		"raw_path":            sess.outPath,
		"finished_at":         isoTime(s.nowTime()),
	}
	if report.Status == StatusFailed {
		msg := report.Message
		if msg == "" {
			msg = strings.TrimSpace(string(res.Stderr))
		}
		if msg == "" {
			msg = "评审失败"
		}
		fields["error"] = sliceChars(msg, 500)
		fields["error_class"] = "ocr"
	}
	if report.Coverage != nil {
		if b, err := json.Marshal(report.Coverage); err == nil {
			fields["coverage_json"] = string(b)
		}
	}
	if report.AutoResume != nil {
		if b, err := json.Marshal(report.AutoResume); err == nil {
			fields["auto_resume_json"] = string(b)
		}
	}
	fields["note"] = reviewNote(report, rng.From, to, rng.Mode, sess.manual)
	clearLease := finishRunLeaseFields(map[string]any{})
	for k, v := range clearLease {
		fields[k] = v
	}
	if err := s.setRun(ctx, run.ID, fields); err != nil {
		return err
	}
	if cfg.StoreCommentsOn() {
		if err := s.saveComments(ctx, run.ID, repo.ID, report.Comments); err != nil {
			return err
		}
	}
	total := sm.TotalTokens
	if total == 0 {
		total = sm.InputTokens + sm.OutputTokens
	}
	s.logger.Info("代码评审完成", "run", run.ID, "repo", repo.Name, "status", report.Status,
		"comments", len(report.Comments), "tokens", total)
	s.logCoverage(run.ID, report.Coverage)
	if s.notify != nil {
		s.emit(ctx, Event{
			Kind: EventRun, Repo: *repo, RunID: run.ID, Status: report.Status, Report: report,
			Author: author, Branch: sess.branch, Mode: rng.Mode, To: to, AtMs: s.nowTime().UnixMilli(),
		})
		if err := s.setRun(context.WithoutCancel(ctx), run.ID, map[string]any{"notified": 1}); err != nil {
			s.logger.Warn("标记通知已发送失败", "run", run.ID, "err", err)
		}
	}
	return nil
}

// logCoverage emits the coverage summary line (counts, unreviewed reasons, OCR
// version) so "partially reviewed" is attributable from logs alone.
func (s *Service) logCoverage(runID int64, cov *Coverage) {
	if cov == nil {
		return
	}
	line := fmt.Sprintf("覆盖 %d/%d", cov.Completed, cov.Selected)
	if cov.Failed > 0 {
		reasons := "未知原因"
		if len(cov.ByClass) > 0 {
			keys := make([]string, 0, len(cov.ByClass))
			for k := range cov.ByClass {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			reasons = strings.Join(keys, "/")
		}
		line += fmt.Sprintf(" (%d 未评审: %s) 覆盖不全", cov.Failed, reasons)
	}
	if cov.OCRVersion != "" {
		line += ", ocr " + cov.OCRVersion
	}
	s.logger.Info("评审覆盖", "run", runID, "coverage", line)
}

// handleRunError applies the old catch block plus the distributed failure
// classes (canceled/shutdown/lease lost). It always persists a terminal state.
func (s *Service) handleRunError(ctx context.Context, sess *runSession, err error) error {
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	run := sess.run
	status := StatusFailed
	class := "failed"
	msg := err.Error()
	var termErr *terminalError
	switch {
	case errors.Is(err, errRunCanceled):
		status = StatusCanceled
	case errors.Is(err, errShutdown), errors.Is(ctx.Err(), context.Canceled):
		msg = "服务停止,任务中断（可手动重跑）"
		class = "shutdown"
	case errors.Is(err, errLeaseLost):
		msg = "任务租约丢失(可能已有其它工作进程接管),未完成"
		class = "lease_expired"
	case errors.As(err, &termErr):
		status = termErr.status
		msg = termErr.msg
		class = termErr.class
	case errors.Is(err, context.DeadlineExceeded):
		status = StatusTimeout
		class = "timeout"
	}
	if status == StatusFailed && class == "failed" {
		class = classifyError(msg)
	}
	if status == StatusTimeout {
		class = "timeout"
	}
	fields := finishRunLeaseFields(map[string]any{
		"status":      status,
		"error":       sliceChars(msg, 500),
		"error_class": class,
		"finished_at": isoTime(s.nowTime()),
	})
	if err := s.setRun(dbCtx, run.ID, fields); err != nil {
		s.logger.Error("写入终态失败", "run", run.ID, "err", err)
	}
	if status == StatusCanceled {
		s.logger.Info("评审已取消", "run", run.ID)
		return nil
	}
	// Canceled and interrupted runs are not maintenance failures: they must not
	// bump the repo's consecutive failure counter (old behavior too).
	if status != StatusCanceled && class != "shutdown" && class != "lease_expired" && sess.repo != nil && sess.branch != "" && !sess.manual {
		if err := s.RecordFailure(dbCtx, sess.repo.ID, sess.branch, run.ID, status); err != nil {
			s.logger.Warn("记录失败计数失败", "run", run.ID, "err", err)
		}
	}
	s.logger.Warn("评审失败", "run", run.ID, "status", status, "class", class, "err", msg)
	if sess.repo != nil {
		s.emit(dbCtx, Event{
			Kind: EventFailure, Repo: *sess.repo, RunID: run.ID, Status: status,
			Branch: sess.branch, Message: sliceChars(msg, 500), AtMs: s.nowTime().UnixMilli(),
		})
	}
	return nil
}

// terminalError carries an explicit user-facing failure classification.
type terminalError struct {
	status Status
	msg    string
	class  string
}

func (e *terminalError) Error() string { return e.msg }

func classifyError(msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(msg, "评审标准"), strings.Contains(lower, "config"):
		return "config"
	case strings.Contains(msg, "评审输出"), strings.Contains(lower, "ocr"):
		return "ocr"
	case strings.Contains(msg, "clone"), strings.Contains(msg, "fetch"), strings.Contains(msg, "reset"),
		strings.Contains(msg, "提交"), strings.Contains(msg, "分支"):
		return "git"
	}
	return "failed"
}

// counterSnapshot reads the users token counters for attribution (errors
// degrade to zero: attribution is best-effort, never a reason to fail a run).
func (s *Service) counterSnapshot(ctx context.Context, providerKey string) counters {
	q := `SELECT COALESCE(SUM(total_requests), 0), COALESCE(SUM(total_input), 0), COALESCE(SUM(total_output), 0) FROM users`
	args := []any{}
	if strings.TrimSpace(providerKey) != "" {
		q += ` WHERE user_key = ?`
		args = append(args, providerKey)
	}
	var c counters
	if err := s.queryRow(ctx, q, args...).Scan(&c.Requests, &c.Input, &c.Output); err != nil {
		return counters{}
	}
	return c
}

// reviewNote is the user-visible run conclusion (old reviewNote, exact strings).
// shouldAdvanceCursor applies the old cursor rule: only TERMINAL_OK statuses
// move the cursor and a manual backfill run never moves it.
func shouldAdvanceCursor(manual bool, status Status) bool {
	if manual {
		return false
	}
	return IsTerminalOK(status)
}

func reviewNote(report *Report, from, to, mode string, manual bool) string {
	if report == nil {
		return ""
	}
	files := report.Summary.FilesReviewed
	comments := len(report.Comments)
	dropped := report.DroppedComments
	emptyRange := mode == "range" && from != "" && to != "" && from == to
	switch report.Status {
	case StatusSkipped:
		if emptyRange {
			return "自上次评审以来没有新提交(范围为空),本次无需评审"
		}
		return "没有可评审的改动(引擎未选中任何条目)"
	case StatusFailed:
		msg := report.Message
		if msg == "" {
			msg = "评审失败"
		}
		return sliceChars(msg, 500)
	}
	scope := "增量"
	if manual {
		scope = "补评"
	} else if mode == "single" {
		scope = "单提交"
	}
	tail := "未发现问题"
	if comments > 0 {
		tail = fmt.Sprintf("提出 %d 条意见", comments)
	}
	dropNote := ""
	if dropped > 0 {
		dropNote = fmt.Sprintf("(另有 %d 条因缺少取证推理被丢弃)", dropped)
	}
	valveNote := ""
	if report.FilterSkipped {
		valveNote = "(本轮意见均缺少推理字段,已跳过该过滤)"
	}
	resumeNote := autoResumeNote(report.AutoResume)
	cov := report.Coverage
	unreviewed := 0
	done := 0
	if cov != nil {
		if cov.Failed > 0 {
			unreviewed = cov.Failed
		}
		if cov.Completed > 0 {
			done = cov.Completed
		}
	}
	if unreviewed > 0 {
		return fmt.Sprintf("%s评审只完成了一部分:选取 %d 个文件,评了 %d 个,%d 个未评审%s;已评的 %d 个%s%s%s%s",
			scope, files, done, unreviewed, coverWhyText(cov), done, tail, dropNote, valveNote, resumeNote)
	}
	return fmt.Sprintf("%s评审完成:选取 %d 个文件,%s%s%s%s", scope, files, tail, dropNote, valveNote, resumeNote)
}

// resumeStopZH maps machine stop reasons to user-facing Chinese.
var resumeStopZH = map[string]string{
	"cap":         "已达续评轮数上限",
	"dailybudget": "当日 token 预算已用尽",
	"noprogress":  "续评没有带来新增进展,已停止",
	"nosession":   "引擎未提供会话标识,无法续评",
	"unreadable":  "续评输出不可用,已保留上一轮结果",
	"regressed":   "续评结果反而更少,已保留上一轮结果",
}

// classZH maps coverage classification machine words to Chinese.
var classZH = map[string]string{"budget": "超出单次 token 预算"}

func autoResumeNote(ar *AutoResume) string {
	if ar == nil {
		return ""
	}
	why := ""
	if ar.Stopped != "" {
		why = resumeStopZH[ar.Stopped]
		if why == "" {
			why = ar.Stopped
		}
	}
	if ar.Rounds <= 0 {
		if why != "" {
			return ";未自动续评(" + why + ")"
		}
		return ""
	}
	note := fmt.Sprintf(";自动续评 %d 轮(复用 %d 项已评结果", ar.Rounds, ar.Reused)
	if why != "" {
		note += "," + why
	}
	return note + ")"
}

func coverWhyText(cov *Coverage) string {
	if cov == nil || len(cov.ByClass) == 0 {
		return ""
	}
	type entry struct {
		key string
		n   int
	}
	list := make([]entry, 0, len(cov.ByClass))
	for k, n := range cov.ByClass {
		if n > 0 {
			list = append(list, entry{k, n})
		}
	}
	if len(list) == 0 {
		return ""
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].n != list[j].n {
			return list[i].n > list[j].n
		}
		return list[i].key < list[j].key
	})
	label := func(k string) string {
		if v, ok := classZH[k]; ok {
			return v
		}
		return k
	}
	if len(list) == 1 {
		return "(" + label(list[0].key) + ")"
	}
	parts := make([]string, len(list))
	for i, e := range list {
		parts[i] = fmt.Sprintf("%d 个%s", e.n, label(e.key))
	}
	return "(" + strings.Join(parts, " / ") + ")"
}

// countUnreviewed is max(0, coverage.failed) or 0 when coverage is absent.
func countUnreviewed(report *Report) int {
	if report == nil || report.Coverage == nil {
		return 0
	}
	if report.Coverage.Failed > 0 {
		return report.Coverage.Failed
	}
	return 0
}

// toolCallsJSON caps the tool-call blob at 2000 characters, degrading to a
// summary object with truncated=1 (old persistReport).
func toolCallsJSON(tc *ToolCalls) string {
	if tc == nil {
		return ""
	}
	b, err := json.Marshal(tc)
	if err != nil {
		return ""
	}
	if utf16Len(string(b)) <= 2000 {
		return string(b)
	}
	summary := struct {
		Total     int `json:"total"`
		Failure   int `json:"failure"`
		Truncated int `json:"truncated"`
	}{Total: tc.Total, Failure: tc.Failure, Truncated: 1}
	b, err = json.Marshal(summary)
	if err != nil {
		return ""
	}
	return string(b)
}

// capJSONList caps a JSON list by item count and JSON character size.
func capJSONList[T any](items []T, maxItems, maxBytes int) string {
	if len(items) == 0 {
		return ""
	}
	out := items
	if len(out) > maxItems {
		out = out[:maxItems]
	}
	for len(out) > 0 {
		b, err := json.Marshal(out)
		if err == nil && utf16Len(string(b)) <= maxBytes {
			return string(b)
		}
		out = out[:len(out)-1]
	}
	return ""
}

// capCommitsJSON caps the commit list at 200 entries / 32768 chars.
func capCommitsJSON(list []CommitBrief) string {
	if len(list) == 0 {
		return ""
	}
	out := list
	if len(out) > 200 {
		out = out[:200]
	}
	for len(out) > 0 {
		b, err := json.Marshal(out)
		if err == nil && utf16Len(string(b)) <= 32768 {
			return string(b)
		}
		out = out[:len(out)-1]
	}
	return ""
}

// composeBackground merges global and per-repo background (old composeBackground).
func composeBackground(repo Repo, cfg Config) string {
	parts := make([]string, 0, 2)
	if v := strings.TrimSpace(cfg.Background); v != "" {
		parts = append(parts, v)
	}
	if v := strings.TrimSpace(repo.Overrides.Background); v != "" {
		parts = append(parts, v)
	}
	return strings.Join(parts, "\n\n")
}

var parseElapsedRe = regexp.MustCompile(`^(?:(\d+)m)?(?:(\d+(?:\.\d+)?)s)?$`)

// parseElapsed parses the engine's elapsed value: JSON seconds or "Nm Ss".
func parseElapsed(v string) *int64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil {
		ms := int64(f * 1000)
		return &ms
	}
	m := parseElapsedRe.FindStringSubmatch(v)
	if m == nil || (m[1] == "" && m[2] == "") {
		return nil
	}
	var ms int64
	if m[1] != "" {
		mm, _ := strconv.Atoi(m[1])
		ms += int64(mm) * 60000
	}
	if m[2] != "" {
		ss, _ := strconv.ParseFloat(m[2], 64)
		ms += int64(ss * 1000)
	}
	return &ms
}

// fmtElapsed renders elapsed duration as "Nm Ss" / "Ns".
func fmtElapsed(d time.Duration) string {
	secs := int64(d / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	return fmt.Sprintf("%dm%ds", secs/60, secs%60)
}

// nullableString stores NULL for empty strings (old code stored null).
func nullableString(v string) any {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return v
}
