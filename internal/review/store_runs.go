package review

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// runColumns is the canonical SELECT column list for code_review_runs. Quote
// via Service.selectCols so MySQL reserved words (`trigger`) work.
var runColumns = []string{
	"id", "repo_id", "repo_name", "trigger", "actor", "branch", "from_commit", "to_commit",
	"range_mode", "status", "exit_code", "error", "note", "files_reviewed", "comments_count",
	"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "elapsed_ms",
	"attributed_requests", "attributed_input", "attributed_output", "ocr_model", "ocr_provider",
	"session_id", "warnings_json", "raw_path", "cursor_advanced", "notified", "created_at",
	"started_at", "finished_at", "files_json", "tool_calls_json", "author_name", "author_email",
	"pusher_email", "resolved", "resolved_at", "resolved_by", "commits_json", "range_source",
	"range_note", "commits_count", "standard_version", "dropped_comments", "unreviewed_count",
	"coverage_json", "auto_resume_json", "lease_owner", "lease_until_ms", "heartbeat_at_ms",
	"attempt", "cancel_requested", "delivery_id", "error_class",
}

// runListExtra is appended for list queries: dismissed comment count per run.
const runListExtra = `(SELECT COUNT(*) FROM code_review_comments c WHERE c.run_id = code_review_runs.id AND c.dismissed = 1) AS dismissed_count`

func (s *Service) selectRunCols(extra ...string) string {
	parts := make([]string, 0, len(runColumns)+len(extra))
	for _, c := range runColumns {
		parts = append(parts, s.quoteIdent(c))
	}
	parts = append(parts, extra...)
	return strings.Join(parts, ", ")
}

// setRunAllowed is the column whitelist for dynamic UPDATEs.
var setRunAllowed = func() map[string]bool {
	m := map[string]bool{}
	for _, c := range runColumns {
		m[c] = true
	}
	return m
}()

// scanRow returns one decoded SQL row as column->value pairs.
func scanRow(rows *sql.Rows) (map[string]any, error) {
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}
	out := make(map[string]any, len(cols))
	for i, c := range cols {
		out[c] = vals[i]
	}
	return out, nil
}

// scanRun decodes one row produced by selectRunCols.
func scanRun(rows *sql.Rows) (*Run, error) {
	m, err := scanRow(rows)
	if err != nil {
		return nil, err
	}
	r := &Run{}
	for col, v := range m {
		switch col {
		case "id":
			r.ID = aInt(v)
		case "repo_id":
			r.RepoID = aStr(v)
		case "repo_name":
			r.RepoName = aStr(v)
		case "trigger":
			r.Trigger = aStr(v)
		case "actor":
			r.Actor = aStr(v)
		case "branch":
			r.Branch = aStr(v)
		case "from_commit":
			r.FromCommit = aStr(v)
		case "to_commit":
			r.ToCommit = aStr(v)
		case "range_mode":
			r.RangeMode = aStr(v)
		case "status":
			r.Status = Status(aStr(v))
		case "exit_code":
			r.ExitCode = aNullInt(v)
		case "error":
			r.Error = aStr(v)
		case "note":
			r.Note = aStr(v)
		case "files_reviewed":
			r.FilesReviewed = int(aInt(v))
		case "comments_count":
			r.CommentsCount = int(aInt(v))
		case "input_tokens":
			r.InputTokens = aInt(v)
		case "output_tokens":
			r.OutputTokens = aInt(v)
		case "cache_read_tokens":
			r.CacheReadTokens = aInt(v)
		case "cache_write_tokens":
			r.CacheWriteTokens = aInt(v)
		case "elapsed_ms":
			r.ElapsedMs = aNullInt(v)
		case "attributed_requests":
			r.AttributedRequests = aInt(v)
		case "attributed_input":
			r.AttributedInput = aInt(v)
		case "attributed_output":
			r.AttributedOutput = aInt(v)
		case "ocr_model":
			r.OCRModel = aStr(v)
		case "ocr_provider":
			r.OCRProvider = aStr(v)
		case "session_id":
			r.SessionID = aStr(v)
		case "warnings_json":
			r.WarningsJSON = aStr(v)
		case "files_json":
			r.FilesJSON = aStr(v)
		case "tool_calls_json":
			r.ToolCallsJSON = aStr(v)
		case "commits_json":
			r.CommitsJSON = aStr(v)
		case "coverage_json":
			r.CoverageJSON = aStr(v)
		case "auto_resume_json":
			r.AutoResumeJSON = aStr(v)
		case "raw_path":
			r.RawPath = aStr(v)
		case "cursor_advanced":
			r.CursorAdvanced = aBool(v)
		case "notified":
			r.Notified = aBool(v)
		case "resolved":
			r.Resolved = aBool(v)
		case "resolved_at":
			r.ResolvedAt = aStr(v)
		case "resolved_by":
			r.ResolvedBy = aStr(v)
		case "author_name":
			r.AuthorName = aStr(v)
		case "author_email":
			r.AuthorEmail = aStr(v)
		case "pusher_email":
			r.PusherEmail = aStr(v)
		case "created_at":
			r.CreatedAt = aStr(v)
		case "started_at":
			r.StartedAt = aStr(v)
		case "finished_at":
			r.FinishedAt = aStr(v)
		case "commits_count":
			r.CommitsCount = int(aInt(v))
		case "range_source":
			r.RangeSource = aStr(v)
		case "range_note":
			r.RangeNote = aStr(v)
		case "standard_version":
			r.StandardVer = aStr(v)
		case "dropped_comments":
			r.DroppedCount = int(aInt(v))
		case "unreviewed_count":
			r.Unreviewed = int(aInt(v))
		case "lease_owner":
			r.LeaseOwner = aStr(v)
		case "lease_until_ms":
			r.LeaseUntilMs = aNullInt(v)
		case "heartbeat_at_ms":
			r.HeartbeatAtMs = aNullInt(v)
		case "attempt":
			r.Attempt = int(aInt(v))
		case "cancel_requested":
			r.CancelRequested = aBool(v)
		case "delivery_id":
			r.DeliveryID = aStr(v)
		case "error_class":
			r.ErrorClass = aStr(v)
		case "dismissed_count":
			r.DismissedCount = int(aInt(v))
		}
	}
	if r.AutoResumeJSON != "" {
		var ar AutoResume
		if json.Unmarshal([]byte(r.AutoResumeJSON), &ar) == nil {
			r.AutoResume = &ar
		}
	}
	if r.CoverageJSON != "" {
		var cov Coverage
		if json.Unmarshal([]byte(r.CoverageJSON), &cov) == nil {
			r.Coverage = &cov
		}
	}
	r.CoverageIncomplete = r.Status == StatusPartial || r.Unreviewed > 0 ||
		strings.Contains(strings.ToLower(r.WarningsJSON), "budget")
	return r, nil
}

// GetRun loads one run (nil when missing).
func (s *Service) GetRun(ctx context.Context, id int64) (*Run, error) {
	rows, err := s.query(ctx, `SELECT `+s.selectRunCols(runListExtra)+` FROM code_review_runs WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	run, err := scanRun(rows)
	if err != nil {
		return nil, err
	}
	return run, nil
}

// setRun updates whitelisted columns of one run.
func (s *Service) setRun(ctx context.Context, id int64, fields map[string]any) error {
	if len(fields) == 0 {
		return nil
	}
	cols := make([]string, 0, len(fields))
	args := make([]any, 0, len(fields)+1)
	for c, v := range fields {
		if !setRunAllowed[c] {
			return fmt.Errorf("review: 未知的 code_review_runs 列 %q", c)
		}
		cols = append(cols, s.quoteIdent(c)+" = ?")
		args = append(args, sqlValue(v))
	}
	args = append(args, id)
	_, err := s.exec(ctx, `UPDATE code_review_runs SET `+strings.Join(cols, ", ")+` WHERE id = ?`, args...)
	return err
}

// sqlValue normalizes Go values for cross-dialect binding.
func sqlValue(v any) any {
	switch t := v.(type) {
	case Status:
		return string(t)
	case *int64:
		if t == nil {
			return nil
		}
		return *t
	case *string:
		if t == nil {
			return nil
		}
		return *t
	case *bool:
		if t == nil {
			return nil
		}
		return boolInt(*t)
	case bool:
		return boolInt(t)
	}
	return v
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// insertRunInput is one row for the queue insert.
type insertRunInput struct {
	RepoID     string
	RepoName   string
	Trigger    string
	Actor      string
	Branch     string
	FromCommit string
	ToCommit   string
	Status     Status
	Note       string
	FinishedAt string
	DeliveryID string
	CreatedAt  string
}

// insertRun inserts a run and returns its id. For PostgreSQL a RETURNING clause
// is used because the pgx stdlib driver does not support LastInsertId.
func (s *Service) insertRun(ctx context.Context, in insertRunInput) (int64, error) {
	cols := []string{
		"repo_id", "repo_name", "trigger", "actor", "branch", "from_commit", "to_commit",
		"status", "note", "finished_at", "delivery_id", "created_at",
	}
	nullable := func(v string) any {
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return v
	}
	args := []any{
		in.RepoID, in.RepoName, in.Trigger, nullable(in.Actor), nullable(in.Branch),
		nullable(in.FromCommit), nullable(in.ToCommit), string(in.Status), nullable(in.Note),
		nullable(in.FinishedAt), nullable(in.DeliveryID), in.CreatedAt,
	}
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = s.quoteIdent(c)
	}
	q := `INSERT INTO code_review_runs (` + strings.Join(quoted, ", ") + `) VALUES (` + placeholders(len(cols)) + `)`
	if s.dialect.Name() == "postgres" {
		var id int64
		if err := s.queryRow(ctx, q+" RETURNING id", args...).Scan(&id); err != nil {
			return 0, err
		}
		return id, nil
	}
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// newLeaseToken generates a per-claim unique owner token for the job lease.
func newLeaseToken() string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("w-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// Claim is one successfully claimed run plus the repo-busy lease it holds.
// LeaseUntil is the expiry ISO string written to repo_state.queued_at; it is
// needed afterwards to release exactly our own repo lease (never a newcomer's).
type Claim struct {
	Run        *Run
	RepoID     string
	Owner      string
	LeaseUntil string
}

// ClaimRun atomically claims the oldest queued run whose repo is not busy.
// Serialization per repository uses a repo_busy lease on code_review_repo_state
// (row branch=”, queued_at = lease expiry ISO) — no full-table reap, no
// in-memory-only queue. Candidate rows are locked with SKIP LOCKED on
// PostgreSQL/MySQL; SQLite relies on its single-writer transaction model.
func (s *Service) ClaimRun(ctx context.Context) (*Claim, error) {
	now := s.nowTime()
	leaseUntil := isoTime(now.Add(s.lease))
	nowISO := isoTime(now)
	owner := newLeaseToken()

	tx, err := s.begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	candSQL := `SELECT id, repo_id FROM code_review_runs WHERE status = 'queued' AND cancel_requested = 0 ORDER BY id LIMIT 20`
	if s.dialect.Name() != "sqlite" {
		candSQL += ` FOR UPDATE SKIP LOCKED`
	}
	rows, err := tx.QueryContext(ctx, s.dialect.Rebind(candSQL))
	if err != nil {
		return nil, err
	}
	type cand struct {
		id     int64
		repoID string
	}
	var cands []cand
	for rows.Next() {
		var c cand
		if err := rows.Scan(&c.id, &c.repoID); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, tx.Commit()
	}

	for _, c := range cands {
		if s.inProcessBusy(c.repoID) {
			continue
		}
		acquired, err := s.acquireRepoLease(ctx, tx, c.repoID, leaseUntil, nowISO)
		if err != nil {
			return nil, err
		}
		if !acquired {
			continue
		}
		res, err := tx.ExecContext(ctx, s.dialect.Rebind(
			`UPDATE code_review_runs SET status = 'syncing', lease_owner = ?, lease_until_ms = ?, heartbeat_at_ms = ?, attempt = attempt + 1, started_at = COALESCE(started_at, ?) WHERE id = ? AND status = 'queued'`),
			owner, now.UnixMilli(), now.UnixMilli(), nowISO, c.id)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n == 0 {
			// Lost the atomic claim race; the deferred rollback releases the
			// repo lease taken in this transaction.
			return nil, nil
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		s.setInProcessBusy(c.repoID, true)
		run, err := s.GetRun(ctx, c.id)
		if err != nil {
			s.releaseRepoLeaseBestEffort(c.repoID, leaseUntil)
			return nil, err
		}
		if run == nil {
			s.releaseRepoLeaseBestEffort(c.repoID, leaseUntil)
			return nil, nil
		}
		run.LeaseOwner = owner
		return &Claim{Run: run, RepoID: c.repoID, Owner: owner, LeaseUntil: leaseUntil}, nil
	}
	return nil, tx.Commit()
}

// acquireRepoLease tries to take the repo_busy lease inside tx. queued_at on
// the (repo_id, ”) row holds the lease expiry; expiry timestamps are ISO
// strings so they order lexicographically on every engine.
func (s *Service) acquireRepoLease(ctx context.Context, tx *sql.Tx, repoID, leaseUntil, nowISO string) (bool, error) {
	sqlUpdate := `UPDATE code_review_repo_state SET queued_at = ?, updated_at = ? WHERE repo_id = ? AND branch = '' AND (queued_at IS NULL OR queued_at < ?)`
	doUpdate := func() (bool, error) {
		res, err := tx.ExecContext(ctx, s.dialect.Rebind(sqlUpdate), leaseUntil, nowISO, repoID, nowISO)
		if err != nil {
			return false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		return n > 0, nil
	}
	ok, err := doUpdate()
	if err != nil || ok {
		return ok, err
	}
	// Missing lock row: insert it, then re-check whether we won the insert race.
	insertSQL := `INSERT INTO code_review_repo_state (repo_id, branch, queued_at, updated_at) VALUES (?, '', ?, ?)`
	switch s.dialect.Name() {
	case "mysql":
		insertSQL = `INSERT IGNORE INTO code_review_repo_state (repo_id, branch, queued_at, updated_at) VALUES (?, '', ?, ?)`
	default:
		insertSQL += ` ON CONFLICT (repo_id, branch) DO NOTHING`
	}
	res, err := tx.ExecContext(ctx, s.dialect.Rebind(insertSQL), repoID, leaseUntil, nowISO)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return true, nil
	}
	return doUpdate()
}

func (s *Service) setInProcessBusy(repoID string, busy bool) {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	if busy {
		s.repoBusy[repoID] = true
	} else {
		delete(s.repoBusy, repoID)
	}
}

func (s *Service) inProcessBusy(repoID string) bool {
	s.busyMu.Lock()
	defer s.busyMu.Unlock()
	return s.repoBusy[repoID]
}

// releaseRepoLease clears the repo_busy lease after a job finishes.
func (s *Service) releaseRepoLease(ctx context.Context, repoID, leaseUntil string) error {
	_, err := s.exec(ctx, `UPDATE code_review_repo_state SET queued_at = NULL WHERE repo_id = ? AND branch = '' AND queued_at = ?`, repoID, leaseUntil)
	return err
}

func (s *Service) releaseRepoLeaseBestEffort(repoID, leaseUntil string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.releaseRepoLease(ctx, repoID, leaseUntil); err != nil {
		s.logger.Warn("释放仓库忙租约失败", "repo", repoID, "err", err)
	}
}

// heartbeatRun extends the job lease and reports whether we still own it.
func (s *Service) heartbeatRun(ctx context.Context, id int64, owner string) (bool, error) {
	now := s.nowTime()
	res, err := s.exec(ctx, `UPDATE code_review_runs SET heartbeat_at_ms = ?, lease_until_ms = ? WHERE id = ? AND lease_owner = ?`,
		now.UnixMilli(), now.Add(s.lease).UnixMilli(), id, owner)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// pollRunLease returns (cancelRequested, leaseLost).
func (s *Service) pollRunLease(ctx context.Context, id int64, owner string) (bool, bool, error) {
	var cancel int64
	err := s.queryRow(ctx, `SELECT cancel_requested FROM code_review_runs WHERE id = ? AND lease_owner = ?`, id, owner).Scan(&cancel)
	if errors.Is(err, sql.ErrNoRows) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	return cancel != 0, false, nil
}

// finishRunLease clears lease columns on terminal transitions.
func finishRunLeaseFields(fields map[string]any) map[string]any {
	fields["lease_owner"] = nil
	fields["lease_until_ms"] = nil
	fields["heartbeat_at_ms"] = nil
	return fields
}

// ErrRunNotClaimable is returned when a run changed state under our feet.
var ErrRunNotClaimable = errors.New("review: 运行状态已变化")

// CountTodayRuns is a small helper used by status/metrics.
func (s *Service) CountTodayRuns(ctx context.Context) (int64, error) {
	dayStart := isoTime(beijingDayStart(s.nowTime()))
	var n int64
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM code_review_runs WHERE created_at >= ?`, dayStart).Scan(&n)
	return n, err
}

// ---- repository state -----------------------------------------------------

// stateScan decodes code_review_repo_state rows.
func scanState(rows *sql.Rows) (*RepoState, error) {
	m, err := scanRow(rows)
	if err != nil {
		return nil, err
	}
	st := &RepoState{}
	for col, v := range m {
		switch col {
		case "repo_id":
			st.RepoID = aStr(v)
		case "branch":
			st.Branch = aStr(v)
		case "last_commit":
			st.LastCommit = aStr(v)
		case "last_run_id":
			st.LastRunID = aNullInt(v)
		case "last_run_at":
			st.LastRunAt = aStr(v)
		case "last_status":
			st.LastStatus = aStr(v)
		case "consecutive_failures":
			st.ConsecutiveFailures = int(aInt(v))
		case "queued_at":
			st.QueuedAt = aStr(v)
		case "updated_at":
			st.UpdatedAt = aStr(v)
		}
	}
	return st, nil
}

// getState loads one (repo, branch) cursor row; nil when missing.
func (s *Service) getState(ctx context.Context, repoID, branch string) (*RepoState, error) {
	rows, err := s.query(ctx, `SELECT repo_id, branch, last_commit, last_run_id, last_run_at, last_status, consecutive_failures, queued_at, updated_at FROM code_review_repo_state WHERE repo_id = ? AND branch = ?`, repoID, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	return scanState(rows)
}

var stateColumns = []string{"last_commit", "last_run_id", "last_run_at", "last_status", "consecutive_failures", "queued_at", "updated_at"}

// upsertState writes fields for one (repo, branch) cursor row.
func (s *Service) upsertState(ctx context.Context, repoID, branch string, fields map[string]any) error {
	if len(fields) == 0 {
		return nil
	}
	cols := []string{"repo_id", "branch"}
	args := []any{repoID, branch}
	updates := make([]string, 0, len(fields))
	for c, v := range fields {
		cols = append(cols, c)
		args = append(args, sqlValue(v))
		quoted := s.quoteIdent(c)
		if s.dialect.Name() == "mysql" {
			updates = append(updates, quoted+" = VALUES("+quoted+")")
		} else {
			updates = append(updates, quoted+" = excluded."+quoted)
		}
	}
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = s.quoteIdent(c)
	}
	q := `INSERT INTO code_review_repo_state (` + strings.Join(quoted, ", ") + `) VALUES (` + placeholders(len(cols)) + `) `
	if s.dialect.Name() == "mysql" {
		q += `ON DUPLICATE KEY UPDATE ` + strings.Join(updates, ", ")
	} else {
		q += `ON CONFLICT (repo_id, branch) DO UPDATE SET ` + strings.Join(updates, ", ")
	}
	_, err := s.exec(ctx, q, args...)
	return err
}

// AdvanceCursor applies the old cursor rule: only TERMINAL_OK statuses advance
// last_commit; manual runs never reach here. Failed statuses increment the
// consecutive failure counter.
func (s *Service) AdvanceCursor(ctx context.Context, repoID, branch, commit string, runID int64, status Status) error {
	prev, err := s.getState(ctx, repoID, branch)
	if err != nil {
		return err
	}
	advance := IsTerminalOK(status)
	fields := map[string]any{
		"last_run_id": runID,
		"last_run_at": isoTime(s.nowTime()),
		"last_status": string(status),
		"updated_at":  isoTime(s.nowTime()),
	}
	if advance {
		fields["last_commit"] = commit
		fields["consecutive_failures"] = 0
	} else {
		failures := 0
		if prev != nil {
			failures = prev.ConsecutiveFailures
			if prev.LastCommit != "" {
				fields["last_commit"] = prev.LastCommit
			} else {
				fields["last_commit"] = nil
			}
		}
		fields["consecutive_failures"] = failures
	}
	if err := s.upsertState(ctx, repoID, branch, fields); err != nil {
		return err
	}
	if advance {
		if err := s.setRun(ctx, runID, map[string]any{"cursor_advanced": 1}); err != nil {
			return err
		}
	}
	return nil
}

// RecordFailure increments the consecutive failure counter and records the
// terminal failure status for a run.
func (s *Service) RecordFailure(ctx context.Context, repoID, branch string, runID int64, status Status) error {
	prev, err := s.getState(ctx, repoID, branch)
	if err != nil {
		return err
	}
	fields := map[string]any{
		"last_run_id":          runID,
		"last_run_at":          isoTime(s.nowTime()),
		"last_status":          string(status),
		"consecutive_failures": 1,
		"updated_at":           isoTime(s.nowTime()),
	}
	if prev != nil {
		fields["consecutive_failures"] = prev.ConsecutiveFailures + 1
	}
	return s.upsertState(ctx, repoID, branch, fields)
}

// RepoStates returns all cursor rows (excluding the internal repo-busy rows).
func (s *Service) RepoStates(ctx context.Context) ([]RepoState, error) {
	rows, err := s.query(ctx, `SELECT repo_id, branch, last_commit, last_run_id, last_run_at, last_status, consecutive_failures, queued_at, updated_at FROM code_review_repo_state WHERE branch <> '' ORDER BY repo_id, branch`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RepoState
	for rows.Next() {
		st, err := scanState(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}

// LastRunAtAnyBranch returns MAX(last_run_at) for a repo (schedule gating).
func (s *Service) LastRunAtAnyBranch(ctx context.Context, repoID string) (string, error) {
	var v sql.NullString
	err := s.queryRow(ctx, `SELECT MAX(last_run_at) FROM code_review_repo_state WHERE repo_id = ?`, repoID).Scan(&v)
	if err != nil {
		return "", err
	}
	return v.String, nil
}

// ---- list / comments ------------------------------------------------------

// RunList is a page of runs plus the total count.
type RunList struct {
	Runs  []Run `json:"runs"`
	Total int   `json:"total"`
}

// ListRuns lists runs with optional repo/status filters (id DESC).
func (s *Service) ListRuns(ctx context.Context, repoID string, status Status, limit, offset int) (*RunList, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	where := []string{"1 = 1"}
	args := []any{}
	if repoID != "" {
		where = append(where, "repo_id = ?")
		args = append(args, repoID)
	}
	if status != "" {
		where = append(where, "status = ?")
		args = append(args, string(status))
	}
	whereSQL := strings.Join(where, " AND ")
	var total int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM code_review_runs WHERE `+whereSQL, args...).Scan(&total); err != nil {
		return nil, err
	}
	q := `SELECT ` + s.selectRunCols(runListExtra) + ` FROM code_review_runs WHERE ` + whereSQL + ` ORDER BY id DESC LIMIT ? OFFSET ?`
	qArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.query(ctx, q, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &RunList{Total: total}
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out.Runs = append(out.Runs, *run)
	}
	return out, rows.Err()
}

// ListComments lists comments of one run ordered by idx.
func (s *Service) ListComments(ctx context.Context, runID int64, limit, offset int) ([]Comment, error) {
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.query(ctx, `SELECT id, run_id, repo_id, idx, path, start_line, end_line, content, existing_code, suggestion_code, thinking, truncated, dismissed, dismissed_at, dismissed_by, dismiss_reason FROM code_review_comments WHERE run_id = ? ORDER BY idx LIMIT ? OFFSET ?`, runID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Comment
	for rows.Next() {
		m, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, Comment{
			ID:             aInt(m["id"]),
			RunID:          aInt(m["run_id"]),
			RepoID:         aStr(m["repo_id"]),
			Idx:            int(aInt(m["idx"])),
			Path:           aStr(m["path"]),
			StartLine:      aNullInt(m["start_line"]),
			EndLine:        aNullInt(m["end_line"]),
			Content:        aStr(m["content"]),
			ExistingCode:   aStr(m["existing_code"]),
			SuggestionCode: aStr(m["suggestion_code"]),
			Thinking:       aStr(m["thinking"]),
			Truncated:      aBool(m["truncated"]),
			Dismissed:      aBool(m["dismissed"]),
			DismissedAt:    aStr(m["dismissed_at"]),
			DismissedBy:    aStr(m["dismissed_by"]),
			DismissReason:  aStr(m["dismiss_reason"]),
		})
	}
	return out, rows.Err()
}

// fieldMax mirrors the old FIELD_MAX cut for comment text columns.
const fieldMax = 8192

// cutField truncates to fieldMax and reports whether it truncated.
func cutField(s string) (string, bool) {
	if len([]rune(s)) <= fieldMax {
		return s, false
	}
	return string([]rune(s)[:fieldMax]), true
}

// saveComments stores the accepted comments (old storeComments path).
func (s *Service) saveComments(ctx context.Context, runID int64, repoID string, comments []OCRComment) error {
	if len(comments) == 0 {
		return nil
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := `INSERT INTO code_review_comments (run_id, repo_id, idx, path, start_line, end_line, content, existing_code, suggestion_code, thinking, truncated) VALUES (?,?,?,?,?,?,?,?,?,?,?)`
	stmt, err := tx.PrepareContext(ctx, s.dialect.Rebind(q))
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, c := range comments {
		content, t1 := cutField(c.Content)
		existing, t2 := cutField(c.ExistingCode)
		suggestion, t3 := cutField(c.SuggestionCode)
		thinking, t4 := cutField(c.Thinking)
		path := c.Path
		if path == "" {
			path = "?"
		}
		path = sliceChars(path, 512)
		var start, end any
		if c.StartLine != nil {
			start = *c.StartLine
		}
		if c.EndLine != nil {
			end = *c.EndLine
		}
		truncated := 0
		if t1 || t2 || t3 || t4 {
			truncated = 1
		}
		if _, err := stmt.ExecContext(ctx, runID, repoID, i, path, start, end, content, existing, suggestion, thinking, truncated); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ---- value decoding helpers ----------------------------------------------

func aStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case []byte:
		return string(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	case bool:
		if t {
			return "1"
		}
		return "0"
	case time.Time:
		return isoTime(t)
	}
	return fmt.Sprint(v)
}

func aInt(v any) int64 {
	switch t := v.(type) {
	case nil:
		return 0
	case int64:
		return t
	case int:
		return int64(t)
	case int32:
		return int64(t)
	case float64:
		return int64(t)
	case bool:
		if t {
			return 1
		}
		return 0
	case []byte:
		n, _ := strconv.ParseInt(string(t), 10, 64)
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		if n != 0 || strings.TrimSpace(t) != "" {
			return n
		}
		f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return int64(f)
	case time.Time:
		return t.UnixMilli()
	}
	return 0
}

func aBool(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case int64:
		return t != 0
	case float64:
		return t != 0
	case []byte:
		return string(t) == "1" || strings.EqualFold(string(t), "true")
	case string:
		return t == "1" || strings.EqualFold(t, "true")
	}
	return false
}

func aNullInt(v any) *int64 {
	switch v.(type) {
	case nil:
		return nil
	}
	n := aInt(v)
	return &n
}
