package review

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Exported errors map onto the HTTP layer's status codes.
var (
	ErrDisabled       = errors.New("代码评审功能未启用")
	ErrRepoNotFound   = errors.New("仓库不存在或已停用")
	ErrRunNotFound    = errors.New("运行不存在")
	ErrInvalidRange   = errors.New("补评范围需要同时给出合法的 from 与 to（7~40 位十六进制提交号）")
	ErrInvalidBranch  = errors.New("分支名不合法")
	ErrNotTriggerable = errors.New("没有该仓库的触发权限")
	ErrDiskFull       = errors.New("工作区磁盘超限")
	ErrRunNotFinished = errors.New("运行尚未结束,不能标记已解决")
	ErrCommentMissing = errors.New("意见不存在")
)

// Enqueue validates and queues one review run. It mirrors the old enqueue
// preflight order: enabled -> repo -> range args -> branch -> disk -> budget.
func (s *Service) Enqueue(ctx context.Context, repoIDOrName string, opts EnqueueOptions) (*EnqueueResult, error) {
	cfg := s.Config()
	if !cfg.Enabled {
		return nil, ErrDisabled
	}
	repo := cfg.FindRepo(repoIDOrName)
	if repo == nil || !repo.RepoEnabled() {
		return nil, ErrRepoNotFound
	}
	trigger := strings.TrimSpace(opts.Trigger)
	if trigger == "" {
		trigger = TriggerManual
	}
	actor := strings.TrimSpace(opts.Actor)
	if actor == "" {
		actor = "admin"
	}
	from := strings.ToLower(strings.TrimSpace(opts.From))
	to := strings.ToLower(strings.TrimSpace(opts.To))
	hasRange := from != "" || to != ""
	if hasRange && !(IsValidCommit(from) && IsValidCommit(to)) {
		return nil, ErrInvalidRange
	}
	manual := hasRange
	branch := strings.TrimSpace(opts.Branch)
	if branch != "" && !IsValidBranch(branch) {
		return nil, fmt.Errorf("%w: %s", ErrInvalidBranch, branch)
	}
	if branch == "" {
		branch = repo.RepoEffectiveBranch()
	}
	// Explicit delivery idempotency (webhook deliveries): one run per delivery.
	if id := strings.TrimSpace(opts.DeliveryID); id != "" {
		var existing int64
		err := s.queryRow(ctx, `SELECT id FROM code_review_runs WHERE delivery_id = ? LIMIT 1`, id).Scan(&existing)
		if err == nil {
			return &EnqueueResult{RunID: existing, Deduped: true}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	// Per-repo disk quota covers the whole repo workspace (D-04).
	repoDir, err := s.workspace.RepoDir(repo.ID)
	if err != nil {
		return nil, err
	}
	limitBytes := int64(cfg.PerRepoDiskLimitMB) * 1024 * 1024
	if size := dirSizeBytes(repoDir); size > limitBytes {
		s.emit(ctx, Event{
			Kind: EventDiskFull, Repo: *repo, Status: StatusFailed, AtMs: s.nowTime().UnixMilli(),
			Message: fmt.Sprintf("工作区磁盘超限(%dMB)", cfg.PerRepoDiskLimitMB),
		})
		return nil, fmt.Errorf("%w(%dMB)", ErrDiskFull, cfg.PerRepoDiskLimitMB)
	}
	if opts.Dedupe && !manual {
		if id, err := s.ActiveRunID(ctx, repo.ID); err == nil && id != 0 {
			return &EnqueueResult{RunID: id, Deduped: true}, nil
		}
	}
	nowISO := isoTime(s.nowTime())
	if s.BudgetExhausted(ctx) {
		runID, err := s.insertRun(ctx, insertRunInput{
			RepoID: repo.ID, RepoName: repo.Name, Trigger: trigger, Actor: actor, Branch: branch,
			Status: StatusSkipped, Note: "超出当日 token 预算", FinishedAt: nowISO,
			DeliveryID: opts.DeliveryID, CreatedAt: nowISO,
		})
		if err != nil {
			return nil, err
		}
		return &EnqueueResult{RunID: runID, Skipped: true, Note: "超出当日 token 预算"}, nil
	}
	in := insertRunInput{
		RepoID: repo.ID, RepoName: repo.Name, Trigger: trigger, Actor: actor, Branch: branch,
		Status: StatusQueued, DeliveryID: opts.DeliveryID, CreatedAt: nowISO,
	}
	if manual {
		in.FromCommit, in.ToCommit = from, to
	}
	runID, err := s.insertRun(ctx, in)
	if err != nil {
		// Delivery id race: the unique index wins, resolve to the winner.
		if id := strings.TrimSpace(opts.DeliveryID); id != "" {
			var existing int64
			if e := s.queryRow(ctx, `SELECT id FROM code_review_runs WHERE delivery_id = ? LIMIT 1`, id).Scan(&existing); e == nil {
				return &EnqueueResult{RunID: existing, Deduped: true}, nil
			}
		}
		return nil, err
	}
	if err := s.upsertState(ctx, repo.ID, branch, map[string]any{
		"queued_at": nowISO, "updated_at": nowISO,
	}); err != nil {
		s.logger.Warn("记录仓库排队时间失败", "repo", repo.ID, "err", err)
	}
	return &EnqueueResult{RunID: runID}, nil
}

// ActiveRunID returns the newest in-flight run id of a repo (0 if none).
func (s *Service) ActiveRunID(ctx context.Context, repoID string) (int64, error) {
	var id int64
	err := s.queryRow(ctx,
		`SELECT id FROM code_review_runs WHERE repo_id = ? AND status IN ('queued','syncing','running','parsing') ORDER BY id DESC LIMIT 1`,
		repoID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// HasActiveRun reports whether a repo has an in-flight run.
func (s *Service) HasActiveRun(ctx context.Context, repoID string) (bool, error) {
	id, err := s.ActiveRunID(ctx, repoID)
	return id != 0, err
}

// CancelResult mirrors the old cancel() return contract.
type CancelResult struct {
	Canceled   bool   `json:"canceled"`
	WasRunning bool   `json:"wasRunning"`
	Note       string `json:"note,omitempty"`
	Run        *Run   `json:"run,omitempty"`
}

// Cancel requests cancellation. Queued runs are canceled immediately; running
// runs get cancel_requested=1 and the executor kills the OCR process group.
func (s *Service) Cancel(ctx context.Context, runID int64) (*CancelResult, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, ErrRunNotFound
	}
	switch run.Status {
	case StatusQueued:
		res, err := s.exec(ctx,
			`UPDATE code_review_runs SET status = 'canceled', finished_at = ?, lease_owner = NULL, lease_until_ms = NULL, heartbeat_at_ms = NULL WHERE id = ? AND status = 'queued'`,
			isoTime(s.nowTime()), runID)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			updated, _ := s.GetRun(ctx, runID)
			return &CancelResult{Canceled: true, Run: updated}, nil
		}
		return &CancelResult{Canceled: false, Note: "已结束的运行不能取消", Run: run}, nil
	case StatusSyncing, StatusRunning, StatusParsing:
		_, err := s.exec(ctx, `UPDATE code_review_runs SET cancel_requested = 1 WHERE id = ?`, runID)
		if err != nil {
			return nil, err
		}
		return &CancelResult{Canceled: true, WasRunning: true}, nil
	default:
		return &CancelResult{Canceled: false, Note: "已结束的运行不能取消", Run: run}, nil
	}
}

// SetResolved marks a finished run resolved/unresolved.
func (s *Service) SetResolved(ctx context.Context, runID int64, resolved bool, by string) (*Run, error) {
	run, err := s.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if run == nil {
		return nil, ErrRunNotFound
	}
	if IsActive(run.Status) {
		return nil, ErrRunNotFinished
	}
	fields := map[string]any{"resolved": resolved}
	if resolved {
		fields["resolved_at"] = isoTime(s.nowTime())
		fields["resolved_by"] = by
	} else {
		fields["resolved_at"] = nil
		fields["resolved_by"] = nil
	}
	if err := s.setRun(ctx, runID, fields); err != nil {
		return nil, err
	}
	return s.GetRun(ctx, runID)
}

// SetCommentDismissed marks a comment dismissed (with a required reason) or
// restores it. Reason rules match the old 400 messages exactly.
func (s *Service) SetCommentDismissed(ctx context.Context, commentID int64, dismissed bool, reason, by string) (*Comment, error) {
	cm, err := s.getComment(ctx, commentID)
	if err != nil {
		return nil, err
	}
	if cm == nil {
		return nil, ErrCommentMissing
	}
	reason = strings.TrimSpace(reason)
	if dismissed {
		if reason == "" {
			return nil, errors.New("请填写不处理的理由")
		}
		if utf16Len(reason) > 500 {
			return nil, errors.New("理由过长（最多 500 字）")
		}
	}
	var fields []string
	args := []any{dismissed}
	fields = append(fields, "dismissed = ?")
	if dismissed {
		fields = append(fields, "dismissed_at = ?", "dismissed_by = ?", "dismiss_reason = ?")
		args = append(args, isoTime(s.nowTime()), by, reason)
	} else {
		fields = append(fields, "dismissed_at = NULL", "dismissed_by = NULL", "dismiss_reason = NULL")
	}
	args = append(args, commentID)
	if _, err := s.exec(ctx, `UPDATE code_review_comments SET `+strings.Join(fields, ", ")+` WHERE id = ?`, args...); err != nil {
		return nil, err
	}
	return s.getComment(ctx, commentID)
}

// GetComment loads one comment (nil when missing).
func (s *Service) getComment(ctx context.Context, id int64) (*Comment, error) {
	rows, err := s.query(ctx, `SELECT id, run_id, repo_id, idx, path, start_line, end_line, content, existing_code, suggestion_code, thinking, truncated, dismissed, dismissed_at, dismissed_by, dismiss_reason FROM code_review_comments WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	m, err := scanRow(rows)
	if err != nil {
		return nil, err
	}
	return &Comment{
		ID: aInt(m["id"]), RunID: aInt(m["run_id"]), RepoID: aStr(m["repo_id"]), Idx: int(aInt(m["idx"])),
		Path: aStr(m["path"]), StartLine: aNullInt(m["start_line"]), EndLine: aNullInt(m["end_line"]),
		Content: aStr(m["content"]), ExistingCode: aStr(m["existing_code"]), SuggestionCode: aStr(m["suggestion_code"]),
		Thinking: aStr(m["thinking"]), Truncated: aBool(m["truncated"]), Dismissed: aBool(m["dismissed"]),
		DismissedAt: aStr(m["dismissed_at"]), DismissedBy: aStr(m["dismissed_by"]), DismissReason: aStr(m["dismiss_reason"]),
	}, nil
}

// ---- status / tick --------------------------------------------------------

// RepoStatus is one repo's cursor state in the admin status payload.
type RepoStatus struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	Branch              string `json:"branch"`
	Enabled             bool   `json:"enabled"`
	LastRunAt           string `json:"lastRunAt"`
	LastStatus          string `json:"lastStatus"`
	LastCommit          string `json:"lastCommit"`
	ConsecutiveFailures int    `json:"consecutiveFailures"`
}

// StatusInfo is the admin /api/code-review/status payload.
type StatusInfo struct {
	Enabled          bool         `json:"enabled"`
	WorkspaceDir     string       `json:"workspaceDir"`
	Queue            int          `json:"queue"`
	Running          int          `json:"running"`
	Repos            []RepoStatus `json:"repos"`
	TodayTokens      int64        `json:"todayTokens"`
	DailyTokenBudget int64        `json:"dailyTokenBudget"`
	BudgetExhausted  bool         `json:"budgetExhausted"`
	ProviderKeySet   bool         `json:"providerKeySet"`
}

// Status aggregates the review subsystem state for the admin UI.
func (s *Service) Status(ctx context.Context) (*StatusInfo, error) {
	cfg := s.Config()
	info := &StatusInfo{
		Enabled:          cfg.Enabled,
		WorkspaceDir:     s.workspace.Root,
		DailyTokenBudget: cfg.DailyTokenBudget,
		ProviderKeySet:   cfg.ProviderKey != "",
	}
	if n, err := s.countRunsByStatus(ctx, StatusQueued); err == nil {
		info.Queue = int(n)
	}
	if n, err := s.countRunsByStatus(ctx, StatusSyncing, StatusRunning, StatusParsing); err == nil {
		info.Running = int(n)
	}
	if total, err := s.TodayTokens(ctx); err == nil {
		info.TodayTokens = total
	}
	info.BudgetExhausted = s.BudgetExhausted(ctx)
	states, err := s.RepoStates(ctx)
	if err != nil {
		return nil, err
	}
	byKey := map[string]*RepoState{}
	for i := range states {
		st := states[i]
		byKey[st.RepoID+"\x00"+st.Branch] = &st
	}
	for _, repo := range cfg.Repos {
		rs := RepoStatus{ID: repo.ID, Name: repo.Name, Branch: repo.RepoEffectiveBranch(), Enabled: repo.RepoEnabled()}
		if st := byKey[repo.ID+"\x00"+rs.Branch]; st != nil {
			rs.LastRunAt = st.LastRunAt
			rs.LastStatus = st.LastStatus
			rs.LastCommit = st.LastCommit
			rs.ConsecutiveFailures = st.ConsecutiveFailures
		}
		info.Repos = append(info.Repos, rs)
	}
	return info, nil
}

func (s *Service) countRunsByStatus(ctx context.Context, statuses ...Status) (int64, error) {
	if len(statuses) == 0 {
		return 0, nil
	}
	q := `SELECT COUNT(*) FROM code_review_runs WHERE status IN (` + placeholders(len(statuses)) + `)`
	args := make([]any, len(statuses))
	for i, st := range statuses {
		args[i] = string(st)
	}
	var n int64
	err := s.queryRow(ctx, q, args...).Scan(&n)
	return n, err
}

// TickEnqueue describes one schedule-triggered run.
type TickEnqueue struct {
	RepoID string `json:"repoId"`
	Name   string `json:"name"`
	RunID  int64  `json:"runId"`
	Mode   string `json:"mode"`
}

// TickResult is the scheduler tick outcome.
type TickResult struct {
	Enqueued        []TickEnqueue `json:"enqueued"`
	BudgetExhausted bool          `json:"budgetExhausted"`
	Pruned          bool          `json:"pruned,omitempty"`
}

// Tick runs one scheduler pass: daily prune, budget gate, schedule evaluation.
func (s *Service) Tick(ctx context.Context) (*TickResult, error) {
	res := &TickResult{Enqueued: []TickEnqueue{}}
	cfg := s.Config()
	if !cfg.Enabled {
		return res, nil
	}
	now := s.nowTime()
	if pruned, err := s.PruneIfNewDay(ctx, now); err != nil {
		s.logger.Warn("清理历史运行失败", "err", err)
	} else if pruned {
		res.Pruned = true
	}
	if s.BudgetExhausted(ctx) {
		res.BudgetExhausted = true
		s.logBudgetOnce(now)
		return res, nil
	}
	for i := range cfg.Repos {
		repo := cfg.Repos[i]
		if !repo.RepoEnabled() {
			continue
		}
		if repo.Schedule.Mode == "" || repo.Schedule.Mode == "off" {
			continue
		}
		if active, err := s.HasActiveRun(ctx, repo.ID); err != nil {
			s.logger.Warn("查询活跃任务失败", "repo", repo.ID, "err", err)
			continue
		} else if active {
			continue
		}
		lastAt, err := s.LastRunAtAnyBranch(ctx, repo.ID)
		if err != nil {
			s.logger.Warn("查询上次运行时间失败", "repo", repo.ID, "err", err)
			continue
		}
		mode := isScheduleDue(repo.Schedule, lastAt, now)
		if mode == "" {
			continue
		}
		out, err := s.Enqueue(ctx, repo.ID, EnqueueOptions{Trigger: TriggerSchedule, Actor: "scheduler", Dedupe: true})
		if err != nil {
			s.logger.Warn("定时入队失败", "repo", repo.ID, "err", err)
			continue
		}
		if out.Skipped || out.Deduped {
			continue
		}
		res.Enqueued = append(res.Enqueued, TickEnqueue{RepoID: repo.ID, Name: repo.Name, RunID: out.RunID, Mode: mode})
		s.logger.Info("定时评审已入队", "repo", repo.Name, "run", out.RunID, "mode", mode)
	}
	return res, nil
}

// logBudgetOnce logs the budget-exhausted condition once per Beijing day.
func (s *Service) logBudgetOnce(now time.Time) {
	day, _ := beijingParts(now)
	s.maintMu.Lock()
	defer s.maintMu.Unlock()
	if s.lastPruneDay == "budget:"+day {
		return
	}
	s.lastPruneDay = "budget:" + day
	s.logger.Warn("当日 token 预算已用尽,暂停定时评审", "day", day)
}

// isScheduleDue mirrors old isScheduleDue: returns "interval" | "daily" | "".
func isScheduleDue(sch Schedule, lastRunAt string, now time.Time) string {
	mode := strings.TrimSpace(sch.Mode)
	if mode == "" || mode == "off" {
		return ""
	}
	var last time.Time
	if strings.TrimSpace(lastRunAt) != "" {
		if t, err := time.Parse(time.RFC3339Nano, lastRunAt); err == nil {
			last = t
		}
	}
	switch mode {
	case "interval":
		hours := sch.IntervalHours
		if hours <= 0 {
			hours = 6
		}
		if last.IsZero() || now.Sub(last) >= time.Duration(hours)*time.Hour {
			return "interval"
		}
		return ""
	case "daily":
		at := sch.At
		if at == "" {
			at = "03:00"
		}
		hhmm := lastRunAt
		if hhmm != "" {
			if t, err := time.Parse(time.RFC3339Nano, hhmm); err == nil {
				day, _ := beijingParts(t)
				bjNow := now.UTC().Add(8 * time.Hour)
				if day == bjNow.Format("2006-01-02") {
					return "" // already reviewed today
				}
			}
		}
		_, wd := beijingParts(now)
		if len(sch.Weekdays) > 0 {
			ok := false
			for _, d := range sch.Weekdays {
				if d == wd {
					ok = true
					break
				}
			}
			if !ok {
				return ""
			}
		}
		bjNow := now.UTC().Add(8 * time.Hour)
		parts := strings.SplitN(at, ":", 2)
		if len(parts) != 2 {
			return ""
		}
		hh, _ := strconv.Atoi(parts[0])
		mm, _ := strconv.Atoi(parts[1])
		due := time.Date(bjNow.Year(), bjNow.Month(), bjNow.Day(), hh, mm, 0, 0, time.UTC).Add(-8 * time.Hour)
		if !now.Before(due) {
			return "daily"
		}
		return ""
	}
	return ""
}

// CheckTriggerRate applies the old 60s per-identity trigger window. TODO(D-15):
// move this to a DB-atomic rate limit row so multiple admin replicas agree.
func (s *Service) CheckTriggerRate(identity string, now time.Time) (allowed bool, retryAfterSeconds int) {
	const minInterval = 60 * time.Second
	key := strings.TrimSpace(identity)
	if key == "" {
		return true, 0
	}
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	last, ok := s.triggerAt[key]
	if ok {
		if remaining := minInterval - now.Sub(last); remaining > 0 {
			return false, int((remaining + time.Second - 1) / time.Second)
		}
	}
	s.triggerAt[key] = now
	return true, 0
}

// emit forwards to the notifier when configured.
func (s *Service) emit(ctx context.Context, ev Event) {
	if s.notify == nil {
		return
	}
	if ev.AtMs == 0 {
		ev.AtMs = s.nowTime().UnixMilli()
	}
	defer func() {
		if r := recover(); r != nil {
			s.logger.Warn("通知发送失败", "err", r)
		}
	}()
	s.notify.Notify(ctx, ev)
}

// SelfCheckResult is a compact self-check (the full 14-item version lives in
// the admin plane; the worker reports the environment-dependent items).
type SelfCheckResult struct {
	OK             bool     `json:"ok"`
	OCR            string   `json:"ocr"`
	Git            string   `json:"git"`
	ProviderKeySet bool     `json:"providerKeySet"`
	WorkspaceOK    bool     `json:"workspaceOk"`
	StandardVer    string   `json:"standardVersion"`
	Problems       []string `json:"problems"`
}

// SelfCheck probes the worker environment.
func (s *Service) SelfCheck(ctx context.Context) SelfCheckResult {
	out := SelfCheckResult{ProviderKeySet: s.Config().ProviderKey != "", StandardVer: s.std.Version}
	pr := s.Probe(ctx)
	if pr.OCRInstalled {
		out.OCR = pr.OCRVersion
	} else {
		out.Problems = append(out.Problems, "OCR CLI 未安装或版本不可识别")
	}
	if pr.GitInstalled && pr.GitOK {
		out.Git = pr.GitVersion
	} else {
		out.Problems = append(out.Problems, fmt.Sprintf("git 版本不满足要求(需 >= 2.41, 当前 %s)", pr.GitVersion))
	}
	if !out.ProviderKeySet {
		out.Problems = append(out.Problems, "未配置模型服务 Key")
	}
	probeFile := s.workspace.TmpDir() + "/.selfcheck"
	if err := writeProbeFile(probeFile); err != nil {
		out.Problems = append(out.Problems, "工作区不可写: "+err.Error())
	} else {
		out.WorkspaceOK = true
	}
	out.OK = len(out.Problems) == 0
	return out
}
