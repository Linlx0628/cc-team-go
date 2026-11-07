package review

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"sync/atomic"
	"testing"
	"time"

	"cc-team-go/internal/db"
	"cc-team-go/migrations"

	_ "modernc.org/sqlite"
)

// testDialect is the minimal sqlite dialect used by the store tests.
type testDialect struct{}

func (testDialect) Rebind(q string) string { return q }
func (testDialect) Name() string           { return "sqlite" }

var testDBSeq int64

// newTestDB boots an in-memory sqlite database from the real migrations so the
// store layer is exercised against the production schema (0001 + 0003).
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := fmt.Sprintf("file:reviewtest_%d?mode=memory&cache=shared", atomic.AddInt64(&testDBSeq, 1))
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })

	ctx := context.Background()
	for _, name := range []string{"sqlite/0001_core.sql", "sqlite/0003_review.sql"} {
		raw, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, stmt := range db.SplitStatements(string(raw)) {
			if _, err := sqlDB.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("exec %s: %v\nstatement: %s", name, err, stmt)
			}
		}
	}
	return sqlDB
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	sqlDB := newTestDB(t)
	cfg := Config{
		Enabled:               true,
		WorkspaceDir:          t.TempDir(),
		MaxParallelJobs:       2,
		ColdStartCommits:      10,
		DefaultTimeoutMinutes: 30,
		AutoResumeRounds:      2,
		StoreComments:         boolPtr(true),
		Repos: []Repo{{
			ID: "abcdef12", Name: "测试仓库", Source: "local", LocalPath: t.TempDir(),
			Branch: "main", Enabled: boolPtr(true),
		}},
	}
	svc, err := New(Options{DB: sqlDB, Dialect: testDialect{}, Config: cfg})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc
}

func TestClaimRunSerializesSameRepo(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	now := isoTime(svc.nowTime())

	id1, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-a", RepoName: "A", Trigger: TriggerManual, Branch: "main", Status: StatusQueued, CreatedAt: now})
	if err != nil {
		t.Fatalf("insert run1: %v", err)
	}
	if _, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-a", RepoName: "A", Trigger: TriggerAPI, Branch: "main", Status: StatusQueued, CreatedAt: now}); err != nil {
		t.Fatalf("insert run2: %v", err)
	}

	claim1, err := svc.ClaimRun(ctx)
	if err != nil {
		t.Fatalf("claim1: %v", err)
	}
	if claim1 == nil || claim1.Run.ID != id1 {
		t.Fatalf("claim1 = %+v, want run %d", claim1, id1)
	}
	if claim1.Owner == "" || claim1.LeaseUntil == "" {
		t.Fatalf("claim missing lease fields: %+v", claim1)
	}
	if claim1.Run.Status != StatusSyncing {
		t.Fatalf("claimed run status = %s, want syncing", claim1.Run.Status)
	}
	if claim1.Run.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1", claim1.Run.Attempt)
	}

	// Same repo must stay serialized while the first lease is held.
	claim2, err := svc.ClaimRun(ctx)
	if err != nil {
		t.Fatalf("claim2: %v", err)
	}
	if claim2 != nil {
		t.Fatalf("same-repo claim returned %+v, want nil", claim2)
	}

	// A different repo is independent.
	id3, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-b", RepoName: "B", Trigger: TriggerSchedule, Branch: "main", Status: StatusQueued, CreatedAt: now})
	if err != nil {
		t.Fatalf("insert run3: %v", err)
	}
	claim3, err := svc.ClaimRun(ctx)
	if err != nil {
		t.Fatalf("claim3: %v", err)
	}
	if claim3 == nil || claim3.Run.ID != id3 {
		t.Fatalf("claim3 = %+v, want run %d", claim3, id3)
	}
}

func TestAdvanceCursorRules(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	runID, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-a", RepoName: "A", Trigger: TriggerManual, Branch: "main", Status: StatusRunning, CreatedAt: isoTime(svc.nowTime())})
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}

	// partial advances the cursor (TERMINAL_OK semantics).
	if err := svc.AdvanceCursor(ctx, "repo-a", "main", "aaaa1111", runID, StatusPartial); err != nil {
		t.Fatalf("advance partial: %v", err)
	}
	st, err := svc.getState(ctx, "repo-a", "main")
	if err != nil || st == nil {
		t.Fatalf("getState: %v %v", st, err)
	}
	if st.LastCommit != "aaaa1111" || st.ConsecutiveFailures != 0 {
		t.Fatalf("state after partial = %+v", st)
	}
	r, _ := svc.GetRun(ctx, runID)
	if r == nil || !r.CursorAdvanced {
		t.Fatalf("cursor_advanced not set: %+v", r)
	}

	// failed does NOT advance; the previous commit is preserved, failures +1.
	if err := svc.AdvanceCursor(ctx, "repo-a", "main", "bbbb2222", runID, StatusFailed); err != nil {
		t.Fatalf("advance failed: %v", err)
	}
	st, _ = svc.getState(ctx, "repo-a", "main")
	if st.LastCommit != "aaaa1111" {
		t.Fatalf("failed advanced cursor: %+v", st)
	}
	// AdvanceCursor keeps the previous failure count; only the catch path
	// increments it (old advanceCursor semantics).
	if st.ConsecutiveFailures != 0 || st.LastStatus != string(StatusFailed) {
		t.Fatalf("failed state = %+v", st)
	}
	// cursor_advanced records "this run advanced at some point"; it is never
	// reset by a later failure (old advanceCursor only ever set it).
	if r, _ := svc.GetRun(ctx, runID); !r.CursorAdvanced {
		t.Fatalf("cursor_advanced lost")
	}

	// RecordFailure increments the counter.
	if err := svc.RecordFailure(ctx, "repo-a", "main", runID, StatusTimeout); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	st, _ = svc.getState(ctx, "repo-a", "main")
	if st.ConsecutiveFailures != 1 || st.LastStatus != string(StatusTimeout) {
		t.Fatalf("state after record failure = %+v", st)
	}

	// skipped advances and resets failures (empty range is progress).
	if err := svc.AdvanceCursor(ctx, "repo-a", "main", "cccc3333", runID, StatusSkipped); err != nil {
		t.Fatalf("advance skipped: %v", err)
	}
	st, _ = svc.getState(ctx, "repo-a", "main")
	if st.LastCommit != "cccc3333" || st.ConsecutiveFailures != 0 {
		t.Fatalf("state after skipped = %+v", st)
	}

	// canceled never advances and keeps the commit.
	if err := svc.AdvanceCursor(ctx, "repo-a", "main", "dddd4444", runID, StatusCanceled); err != nil {
		t.Fatalf("advance canceled: %v", err)
	}
	st, _ = svc.getState(ctx, "repo-a", "main")
	if st.LastCommit != "cccc3333" {
		t.Fatalf("canceled advanced cursor: %+v", st)
	}
}

func TestReapExpiredLeasesOnly(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	now := svc.nowTime()
	nowISO := isoTime(now)

	expired, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-a", RepoName: "A", Trigger: TriggerManual, Branch: "main", Status: StatusRunning, CreatedAt: nowISO})
	if err != nil {
		t.Fatalf("insert expired: %v", err)
	}
	if err := svc.setRun(ctx, expired, map[string]any{
		"status": StatusRunning, "lease_owner": "dead-worker",
		"lease_until_ms": now.Add(-time.Minute).UnixMilli(), "heartbeat_at_ms": now.Add(-time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatalf("mark expired: %v", err)
	}

	live, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-b", RepoName: "B", Trigger: TriggerManual, Branch: "main", Status: StatusRunning, CreatedAt: nowISO})
	if err != nil {
		t.Fatalf("insert live: %v", err)
	}
	if err := svc.setRun(ctx, live, map[string]any{
		"status": StatusRunning, "lease_owner": "alive-worker",
		"lease_until_ms": now.Add(time.Minute).UnixMilli(),
	}); err != nil {
		t.Fatalf("mark live: %v", err)
	}

	// A queued run without any lease must never be reaped.
	queued, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-c", RepoName: "C", Trigger: TriggerManual, Branch: "main", Status: StatusQueued, CreatedAt: nowISO})
	if err != nil {
		t.Fatalf("insert queued: %v", err)
	}

	n, err := svc.ReapExpiredLeases(ctx)
	if err != nil {
		t.Fatalf("reap: %v", err)
	}
	if n != 1 {
		t.Fatalf("reaped %d, want 1", n)
	}
	r, _ := svc.GetRun(ctx, expired)
	if r == nil || r.Status != StatusFailed || r.ErrorClass != "lease_expired" {
		t.Fatalf("expired run = %+v", r)
	}
	if r.LeaseOwner != "" {
		t.Fatalf("lease not cleared: %+v", r)
	}
	if r, _ := svc.GetRun(ctx, live); r.Status != StatusRunning {
		t.Fatalf("live run was reaped: %+v", r)
	}
	if r, _ := svc.GetRun(ctx, queued); r.Status != StatusQueued {
		t.Fatalf("queued run was reaped: %+v", r)
	}
}

func TestEnqueueBudgetAndDeliveryIdempotency(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()

	// Exhaust the daily budget: one run today with 100 tokens, budget 1.
	svc.UpdateConfig(Config{
		Enabled: true, WorkspaceDir: svc.Workspace().Root, DailyTokenBudget: 1,
		PerRepoDiskLimitMB: 2048, MaxParallelJobs: 2, StoreComments: boolPtr(true),
		Repos: svc.Config().Repos,
	}, 0)
	runID, err := svc.insertRun(ctx, insertRunInput{RepoID: "abcdef12", RepoName: "测试仓库", Trigger: TriggerAPI, Branch: "main", Status: StatusSuccess, CreatedAt: isoTime(svc.nowTime())})
	if err != nil {
		t.Fatalf("insert budget run: %v", err)
	}
	if err := svc.setRun(ctx, runID, map[string]any{"input_tokens": 60, "output_tokens": 40}); err != nil {
		t.Fatalf("set tokens: %v", err)
	}
	if _, err := svc.Enqueue(ctx, "abcdef12", EnqueueOptions{Trigger: TriggerAPI, Branch: "main"}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	res, err := svc.Enqueue(ctx, "abcdef12", EnqueueOptions{Trigger: TriggerAPI, Branch: "main"})
	if err != nil {
		t.Fatalf("enqueue over budget: %v", err)
	}
	if !res.Skipped || res.Note != "超出当日 token 预算" {
		t.Fatalf("budget result = %+v", res)
	}
	skipped, _ := svc.GetRun(ctx, res.RunID)
	if skipped == nil || skipped.Status != StatusSkipped || skipped.Note != "超出当日 token 预算" {
		t.Fatalf("skipped run = %+v", skipped)
	}

	// Unlimited budget: delivery idempotency and dedupe.
	svc.UpdateConfig(Config{
		Enabled: true, WorkspaceDir: svc.Workspace().Root, PerRepoDiskLimitMB: 2048,
		MaxParallelJobs: 2, StoreComments: boolPtr(true), Repos: svc.Config().Repos,
	}, 0)
	first, err := svc.Enqueue(ctx, "abcdef12", EnqueueOptions{Trigger: TriggerWebhook, Branch: "main", DeliveryID: "gh:delivery-1"})
	if err != nil {
		t.Fatalf("enqueue delivery: %v", err)
	}
	second, err := svc.Enqueue(ctx, "abcdef12", EnqueueOptions{Trigger: TriggerWebhook, Branch: "main", DeliveryID: "gh:delivery-1"})
	if err != nil {
		t.Fatalf("enqueue delivery twice: %v", err)
	}
	if !second.Deduped || second.RunID != first.RunID {
		t.Fatalf("delivery dedupe = %+v (first %d)", second, first.RunID)
	}
	// Same repo active run is deduped for non-manual triggers.
	third, err := svc.Enqueue(ctx, "abcdef12", EnqueueOptions{Trigger: TriggerAPI, Branch: "main", Dedupe: true})
	if err != nil {
		t.Fatalf("enqueue dedupe: %v", err)
	}
	if !third.Deduped || third.RunID != first.RunID {
		t.Fatalf("active-run dedupe = %+v (delivery run %d)", third, first.RunID)
	}
}

func TestCancelQueuedAndResolveRules(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	id, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-a", RepoName: "A", Trigger: TriggerManual, Branch: "main", Status: StatusQueued, CreatedAt: isoTime(svc.nowTime())})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	res, err := svc.Cancel(ctx, id)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !res.Canceled {
		t.Fatalf("cancel result = %+v", res)
	}
	r, _ := svc.GetRun(ctx, id)
	if r == nil || r.Status != StatusCanceled || r.FinishedAt == "" {
		t.Fatalf("canceled run = %+v", r)
	}
	if _, err := svc.SetResolved(ctx, id, true, "admin"); err != nil {
		t.Fatalf("resolve canceled run should be allowed: %v", err)
	}
	r, _ = svc.GetRun(ctx, id)
	if !r.Resolved || r.ResolvedBy != "admin" {
		t.Fatalf("resolve fields = %+v", r)
	}
	// In-flight runs cannot be marked resolved.
	active, _ := svc.insertRun(ctx, insertRunInput{RepoID: "repo-a", RepoName: "A", Trigger: TriggerManual, Branch: "main", Status: StatusRunning, CreatedAt: isoTime(svc.nowTime())})
	if _, err := svc.SetResolved(ctx, active, true, "admin"); err == nil {
		t.Fatalf("resolving an in-flight run should fail")
	}
}

func TestSetCommentDismissedValidation(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()
	runID, err := svc.insertRun(ctx, insertRunInput{RepoID: "repo-a", RepoName: "A", Trigger: TriggerManual, Branch: "main", Status: StatusSuccess, CreatedAt: isoTime(svc.nowTime())})
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if err := svc.saveComments(ctx, runID, "repo-a", []OCRComment{
		{Path: "a.go", Content: "issue", Thinking: "reason"},
	}); err != nil {
		t.Fatalf("save comments: %v", err)
	}
	comments, err := svc.ListComments(ctx, runID, 10, 0)
	if err != nil || len(comments) != 1 {
		t.Fatalf("list comments: %v %v", comments, err)
	}
	id := comments[0].ID
	if _, err := svc.SetCommentDismissed(ctx, id, true, " ", "admin"); err == nil {
		t.Fatalf("empty dismiss reason should fail")
	}
	long := make([]byte, 501)
	for i := range long {
		long[i] = 'x'
	}
	if _, err := svc.SetCommentDismissed(ctx, id, true, string(long), "admin"); err == nil {
		t.Fatalf("too-long dismiss reason should fail")
	}
	cm, err := svc.SetCommentDismissed(ctx, id, true, "测试原因", "admin")
	if err != nil {
		t.Fatalf("dismiss: %v", err)
	}
	if !cm.Dismissed || cm.DismissReason != "测试原因" || cm.DismissedBy != "admin" || cm.DismissedAt == "" {
		t.Fatalf("dismissed comment = %+v", cm)
	}
	// Persisted.
	comments, _ = svc.ListComments(ctx, runID, 10, 0)
	if !comments[0].Dismissed {
		t.Fatalf("dismissed flag not persisted: %+v", comments[0])
	}
}
