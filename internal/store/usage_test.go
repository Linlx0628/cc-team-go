package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/migrations"
)

// newTestStore creates a migrated SQLite database in a temp dir and a Store on
// top of it. This is the same path operators use for the single-binary SQLite
// deployment (db.Open + db.Migrate(migrations.FS)).
func newTestStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(dir, "test.db")}
	sqlDB, d, err := db.Open(cfg)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, d, migrations.FS); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	s := New(sqlDB, d)
	s.Logf = t.Logf
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	})
	return s, sqlDB
}

func countRows(t *testing.T, sqlDB *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := sqlDB.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func countTable(t *testing.T, sqlDB *sql.DB, table string) int64 {
	t.Helper()
	return countRows(t, sqlDB, "SELECT COUNT(*) FROM "+table)
}

func mustExec(t *testing.T, sqlDB *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := sqlDB.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func mustString(t *testing.T, sqlDB *sql.DB, query string, args ...any) string {
	t.Helper()
	var v string
	if err := sqlDB.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return v
}

func mustInt(t *testing.T, sqlDB *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var v int64
	if err := sqlDB.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	return v
}

func sampleEvent(at time.Time) UsageEvent {
	return UsageEvent{
		Profile:               "glm",
		UserKey:               "alice",
		UserName:              "Alice",
		At:                    at,
		Model:                 "glm-4.6",
		Client:                "claude-code",
		Session:               "sess-1",
		InputTokens:           100,
		OutputTokens:          50,
		Requests:              1,
		CacheCreation:         10,
		CacheRead:             20,
		WeightedTokens:        180,
		BillingWeightedTokens: 0,
	}
}

// TestRecordUsageNineTables checks one event fans out to the nine usage tables
// with the legacy column semantics (hour slot, ISO session times, model tokens
// = input+output).
func TestRecordUsageNineTables(t *testing.T) {
	s, sqlDB := newTestStore(t)
	at := time.Date(2026, 3, 10, 14, 10, 0, 0, cst)
	if err := s.RecordUsage(context.Background(), sampleEvent(at)); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}

	for _, table := range []string{"users", "usage_daily", "usage_daily_model", "usage_daily_hourly", "usage_model", "usage_hourly", "usage_hourly_model", "usage_session", "usage_daily_client"} {
		if n := countTable(t, sqlDB, table); n != 1 {
			t.Errorf("%s rows = %d, want 1", table, n)
		}
	}

	if got := mustString(t, sqlDB, `SELECT date FROM usage_daily WHERE profile = 'glm' AND user_key = 'alice'`); got != "2026-03-10" {
		t.Errorf("usage_daily.date = %q, want 2026-03-10", got)
	}
	if got := mustString(t, sqlDB, `SELECT hour FROM usage_hourly`); got != "14:00" {
		t.Errorf("usage_hourly.hour = %q, want 14:00", got)
	}
	if got := mustString(t, sqlDB, `SELECT hour FROM usage_daily_hourly`); got != "14:00" {
		t.Errorf("usage_daily_hourly.hour = %q, want 14:00", got)
	}
	if got := mustInt(t, sqlDB, `SELECT tokens FROM usage_model WHERE model = 'glm-4.6'`); got != 150 {
		t.Errorf("usage_model.tokens = %d, want 150 (input+output)", got)
	}
	if got := mustInt(t, sqlDB, `SELECT weighted_tokens FROM usage_daily`); got != 180 {
		t.Errorf("usage_daily.weighted_tokens = %d, want 180", got)
	}
	// session first/last are JS toISOString() style: UTC, millisecond, Z.
	wantISO := at.UTC().Format("2006-01-02T15:04:05.000Z")
	if got := mustString(t, sqlDB, `SELECT first_seen FROM usage_session`); got != wantISO {
		t.Errorf("usage_session.first_seen = %q, want %q", got, wantISO)
	}
	if got := mustString(t, sqlDB, `SELECT last_seen FROM usage_session`); got != wantISO {
		t.Errorf("usage_session.last_seen = %q, want %q", got, wantISO)
	}
	if got := mustString(t, sqlDB, `SELECT client FROM usage_session`); got != "claude-code" {
		t.Errorf("usage_session.client = %q", got)
	}
	if got := mustString(t, sqlDB, `SELECT name FROM users`); got != "Alice" {
		t.Errorf("users.name = %q", got)
	}
}

// TestBatchAggregation writes three events for the same key in one call and
// expects a single aggregated row per table, plus per-user aggregation.
func TestBatchAggregation(t *testing.T) {
	s, sqlDB := newTestStore(t)
	at := time.Date(2026, 3, 10, 9, 5, 0, 0, cst)
	evs := []UsageEvent{sampleEvent(at), sampleEvent(at.Add(time.Minute)), sampleEvent(at.Add(2 * time.Minute))}
	for i := range evs {
		evs[i].InputTokens = 10
		evs[i].OutputTokens = 5
		evs[i].WeightedTokens = 20
	}
	// second user in the same batch must not merge into alice's rows
	other := sampleEvent(at)
	other.UserKey = "bob"
	other.UserName = "Bob"
	other.Session = "sess-2"
	evs = append(evs, other)

	if err := s.RecordUsageBatch(context.Background(), evs); err != nil {
		t.Fatalf("RecordUsageBatch: %v", err)
	}
	if n := countTable(t, sqlDB, "usage_daily"); n != 2 {
		t.Fatalf("usage_daily rows = %d, want 2", n)
	}
	if got := mustInt(t, sqlDB, `SELECT requests FROM usage_daily WHERE user_key = 'alice'`); got != 3 {
		t.Errorf("alice requests = %d, want 3", got)
	}
	if got := mustInt(t, sqlDB, `SELECT input_tokens FROM usage_daily WHERE user_key = 'alice'`); got != 30 {
		t.Errorf("alice input = %d, want 30", got)
	}
	if got := mustInt(t, sqlDB, `SELECT weighted_tokens FROM usage_daily WHERE user_key = 'alice'`); got != 60 {
		t.Errorf("alice weighted = %d, want 60", got)
	}
	if n := countTable(t, sqlDB, "users"); n != 2 {
		t.Errorf("users rows = %d, want 2", n)
	}
	// usage_hourly has no user column: every event shares one (profile,date,hour) row
	if n := countTable(t, sqlDB, "usage_hourly"); n != 1 {
		t.Errorf("usage_hourly rows = %d, want 1 (profile,date,hour)", n)
	}
}

// TestSessionFirstLastAndClient pins the legacy session semantics: min
// first_seen, max last_seen, first client wins, and NoSession is skipped.
func TestSessionFirstLastAndClient(t *testing.T) {
	s, sqlDB := newTestStore(t)
	base := time.Date(2026, 3, 10, 10, 0, 0, 0, cst)

	first := sampleEvent(base)
	first.Client = "claude-code"
	second := sampleEvent(base.Add(30 * time.Minute))
	second.FirstSeen = base.Add(30 * time.Minute)
	second.Client = "codex"
	if err := s.RecordUsageBatch(context.Background(), []UsageEvent{first, second}); err != nil {
		t.Fatalf("RecordUsageBatch: %v", err)
	}
	if got := mustString(t, sqlDB, `SELECT client FROM usage_session`); got != "claude-code" {
		t.Errorf("client = %q, want first client claude-code", got)
	}
	if got := mustString(t, sqlDB, `SELECT last_seen FROM usage_session`); got != isoMillis(base.Add(30*time.Minute)) {
		t.Errorf("last_seen = %q", got)
	}

	noSess := sampleEvent(base)
	noSess.Session = NoSession
	if err := s.RecordUsage(context.Background(), noSess); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	if n := countTable(t, sqlDB, "usage_session"); n != 1 {
		t.Errorf("usage_session rows = %d, want 1 (NoSession must be skipped)", n)
	}
	// ...but the request still counts in the aggregate tables.
	if got := mustInt(t, sqlDB, `SELECT requests FROM usage_daily`); got != 3 {
		t.Errorf("usage_daily.requests = %d, want 3", got)
	}
}

// TestAsyncWriterAndShutdown exercises the channel goroutine: 250 events are
// flushed by the size threshold, and 5 more are flushed by Shutdown.
func TestAsyncWriterAndShutdown(t *testing.T) {
	s, sqlDB := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.Start(ctx)

	at := time.Date(2026, 3, 10, 11, 0, 0, 0, cst)
	for i := 0; i < 250; i++ {
		ev := sampleEvent(at)
		ev.UserKey = "async-user"
		if !s.RecordAsync(context.Background(), ev) {
			t.Fatalf("RecordAsync returned false at %d", i)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.AsyncStats().Written < 250 {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for flush: %+v", s.AsyncStats())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := countTable(t, sqlDB, "usage_daily"); got != 1 {
		t.Errorf("usage_daily rows = %d, want 1", got)
	}
	if got := mustInt(t, sqlDB, `SELECT requests FROM usage_daily`); got != 250 {
		t.Errorf("requests = %d, want 250", got)
	}

	// Shutdown must flush whatever is still buffered.
	s.FlushInterval = time.Hour // won't tick within the test
	for i := 0; i < 5; i++ {
		ev := sampleEvent(at)
		ev.UserKey = "shutdown-user"
		s.RecordAsync(context.Background(), ev)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if got := mustInt(t, sqlDB, `SELECT requests FROM usage_daily WHERE user_key = 'shutdown-user'`); got != 5 {
		t.Errorf("shutdown flush requests = %d, want 5", got)
	}
}

// TestQueueFullFallback builds a Store with a capacity-1 queue (white-box) and
// checks the sync fallback keeps accounting when the queue is saturated.
func TestQueueFullFallback(t *testing.T) {
	_, sqlDB := newTestStore(t)
	s := &Store{
		DB:            sqlDB,
		BatchSize:     100,
		FlushInterval: time.Hour,
		WriteTimeout:  5 * time.Second,
		Logf:          t.Logf,
		done:          make(chan struct{}),
		stop:          make(chan struct{}),
		queue:         make(chan UsageEvent, 1),
		pointQueue:    make(chan PointRecord, 1),
	}
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, cst)
	if !s.RecordAsync(context.Background(), sampleEvent(at)) {
		t.Fatalf("first RecordAsync should queue")
	}
	if s.RecordAsync(context.Background(), sampleEvent(at)) {
		t.Fatalf("second RecordAsync should fall back (queue full)")
	}
	if got := s.AsyncStats().SyncFallbacks; got != 1 {
		t.Errorf("SyncFallbacks = %d, want 1", got)
	}
	if got := countTable(t, sqlDB, "users"); got != 1 {
		t.Errorf("fallback row not written, users = %d", got)
	}
	if err := s.Flush(context.Background()); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got := mustInt(t, sqlDB, `SELECT total_requests FROM users`); got != 2 {
		t.Errorf("total_requests = %d, want 2", got)
	}
}

// TestUsageReads checks the /api/stats-shaped read queries.
func TestUsageReads(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	day1 := time.Date(2026, 3, 9, 10, 10, 0, 0, cst)
	day2 := time.Date(2026, 3, 10, 16, 40, 0, 0, cst)

	mk := func(at time.Time, user, model, client string, in, out int64) UsageEvent {
		return UsageEvent{
			Profile: "glm", UserKey: user, UserName: user, At: at,
			Model: model, Client: client,
			InputTokens: in, OutputTokens: out, Requests: 1,
			WeightedTokens: in + out,
		}
	}
	evs := []UsageEvent{
		mk(day1, "u1", "m1", "c1", 10, 5),
		mk(day1, "u2", "m2", "c2", 20, 10),
		mk(day2, "u1", "m1", "c1", 30, 15),
	}
	if err := s.RecordUsageBatch(ctx, evs); err != nil {
		t.Fatalf("RecordUsageBatch: %v", err)
	}

	trend, err := s.DailyTrend(ctx, UsageFilter{Profile: "glm", From: "2026-03-09", To: "2026-03-10"})
	if err != nil {
		t.Fatalf("DailyTrend: %v", err)
	}
	if len(trend) != 2 {
		t.Fatalf("DailyTrend rows = %d, want 2", len(trend))
	}
	if trend[0].InputTokens != 30 || trend[1].InputTokens != 30 {
		t.Errorf("DailyTrend inputs = %d/%d, want 30/30", trend[0].InputTokens, trend[1].InputTokens)
	}
	if trend[1].WeightedTokens != 45 {
		t.Errorf("DailyTrend weighted = %d, want 45", trend[1].WeightedTokens)
	}

	byUser, err := s.DailyByUser(ctx, UsageFilter{From: "2026-03-09", To: "2026-03-10"})
	if err != nil {
		t.Fatalf("DailyByUser: %v", err)
	}
	if len(byUser) != 3 {
		t.Errorf("DailyByUser rows = %d, want 3", len(byUser))
	}

	hourly, err := s.HourlyStats(ctx, UsageFilter{})
	if err != nil {
		t.Fatalf("HourlyStats: %v", err)
	}
	if len(hourly) != 2 || hourly[0].Hour != "10:00" || hourly[1].Hour != "16:30" {
		t.Errorf("HourlyStats = %+v", hourly)
	}

	models, err := s.ModelTotals(ctx)
	if err != nil {
		t.Fatalf("ModelTotals: %v", err)
	}
	if len(models) != 2 {
		t.Errorf("ModelTotals rows = %d, want 2", len(models))
	}
	for _, m := range models {
		if m.Model == "m1" && (m.Tokens != 60 || m.Requests != 2) {
			t.Errorf("m1 totals = %+v, want tokens 60 requests 2", m)
		}
	}

	users, err := s.UserTotals(ctx)
	if err != nil {
		t.Fatalf("UserTotals: %v", err)
	}
	if len(users) != 2 {
		t.Errorf("UserTotals rows = %d, want 2", len(users))
	}

	clients, err := s.ClientStats(ctx, UsageFilter{})
	if err != nil {
		t.Fatalf("ClientStats: %v", err)
	}
	if len(clients) != 3 {
		t.Errorf("ClientStats rows = %d, want 3", len(clients))
	}

	dailyModels, err := s.DailyModelStats(ctx, UsageFilter{})
	if err != nil {
		t.Fatalf("DailyModelStats: %v", err)
	}
	if len(dailyModels) != 3 {
		t.Errorf("DailyModelStats rows = %d, want 3", len(dailyModels))
	}

	pool, err := s.PoolUsage(ctx, "2026-03-10", "u1", []string{"glm"})
	if err != nil {
		t.Fatalf("PoolUsage: %v", err)
	}
	if pool.Used != 45 || pool.Raw != 45 {
		t.Errorf("PoolUsage = %+v, want used/raw 45", pool)
	}

	// errors read shape
	if err := s.InsertError(ctx, ErrorEvent{Profile: "glm", Time: isoMillis(day2), UserKey: "u1", StatusCode: 500, Error: "boom", Path: "/v1/messages", Model: "m1"}); err != nil {
		t.Fatalf("InsertError: %v", err)
	}
	errs, err := s.Errors(ctx, UsageFilter{Profile: "glm"})
	if err != nil {
		t.Fatalf("Errors: %v", err)
	}
	if len(errs) != 1 || errs[0].StatusCode != 500 || errs[0].Path != "/v1/messages" {
		t.Errorf("Errors = %+v", errs)
	}
}

// TestPersonalUsage checks today/trend/model/client/hourly aggregation and the
// zero-filled trend series.
func TestPersonalUsage(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	day1 := time.Date(2026, 3, 9, 9, 0, 0, 0, cst)
	day2 := time.Date(2026, 3, 10, 9, 0, 0, 0, cst)
	mk := func(at time.Time, model, client string, in, out int64) UsageEvent {
		return UsageEvent{Profile: "glm", UserKey: "u1", UserName: "u1", At: at, Model: model, Client: client, InputTokens: in, OutputTokens: out, Requests: 1, WeightedTokens: in + out}
	}
	if err := s.RecordUsageBatch(ctx, []UsageEvent{mk(day1, "m1", "c1", 10, 5), mk(day2, "m1", "c1", 20, 10), mk(day2, "m2", "c2", 5, 5)}); err != nil {
		t.Fatalf("RecordUsageBatch: %v", err)
	}

	usage, err := s.PersonalUsage(ctx, PersonalUsageQuery{UserKey: "u1", Profiles: []string{"glm"}, From: "2026-03-09", To: "2026-03-10", Today: "2026-03-10"})
	if err != nil {
		t.Fatalf("PersonalUsage: %v", err)
	}
	if usage.Today.Date != "2026-03-10" || usage.Today.Input != 25 || usage.Today.Output != 15 {
		t.Errorf("today = %+v", usage.Today)
	}
	if len(usage.Trend) != 2 || usage.Trend[0].Total != 15 || usage.Trend[1].Total != 40 {
		t.Errorf("trend = %+v", usage.Trend)
	}
	if len(usage.Models) != 2 {
		t.Errorf("models = %+v", usage.Models)
	}
	if len(usage.Clients) != 2 {
		t.Errorf("clients = %+v", usage.Clients)
	}
	if len(usage.Hourly) != 1 || usage.Hourly[0].Hour != "09:00" {
		t.Errorf("hourly = %+v", usage.Hourly)
	}
	// gap fill: an empty middle day shows up as a zero row
	withGap, err := s.PersonalUsage(ctx, PersonalUsageQuery{UserKey: "u1", Profiles: []string{"glm"}, From: "2026-03-08", To: "2026-03-10", Today: "2026-03-10"})
	if err != nil {
		t.Fatalf("PersonalUsage gap: %v", err)
	}
	if len(withGap.Trend) != 3 || withGap.Trend[0].Date != "2026-03-08" || withGap.Trend[0].Total != 0 {
		t.Errorf("gap-filled trend = %+v", withGap.Trend)
	}
}

// TestMeta checks the kv_meta JSON-snapshot helpers.
func TestMeta(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	if _, found, err := s.GetMeta(ctx, "missing"); err != nil || found {
		t.Fatalf("GetMeta missing: found=%v err=%v", found, err)
	}
	if err := s.SetMeta(ctx, "rate-limit", `{"p1":{"resumeAt":1}}`); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	v, found, err := s.GetMeta(ctx, "rate-limit")
	if err != nil || !found || v != `{"p1":{"resumeAt":1}}` {
		t.Fatalf("GetMeta = %q found=%v err=%v", v, found, err)
	}
	if err := s.SetMeta(ctx, "rate-limit", `{}`); err != nil {
		t.Fatalf("SetMeta overwrite: %v", err)
	}
	if v, _, _ := s.GetMeta(ctx, "rate-limit"); v != `{}` {
		t.Errorf("meta overwrite = %q", v)
	}
	if err := s.DeleteMeta(ctx, "rate-limit"); err != nil {
		t.Fatalf("DeleteMeta: %v", err)
	}
}

func TestProjectUsageAggregation(t *testing.T) {
	s, db := newTestStore(t)
	ctx := context.Background()
	ev := UsageEvent{
		Profile: "glm", UserKey: "jx-a", Model: "glm-5", Project: "app-one",
		Date: "2026-12-01", Requests: 1, InputTokens: 100, OutputTokens: 20, WeightedTokens: 130,
	}
	if err := s.RecordUsageBatch(ctx, []UsageEvent{ev, ev}); err != nil {
		t.Fatalf("record: %v", err)
	}
	// A second batch must accumulate, not replace.
	ev2 := ev
	ev2.Project = "app-one"
	ev2.InputTokens = 50
	if err := s.RecordUsageBatch(ctx, []UsageEvent{ev2}); err != nil {
		t.Fatalf("record 2: %v", err)
	}
	// Unlabelled traffic must not create a project row.
	ev3 := ev
	ev3.Project = ""
	if err := s.RecordUsageBatch(ctx, []UsageEvent{ev3}); err != nil {
		t.Fatalf("record 3: %v", err)
	}
	var project string
	var req, in, out, weighted int64
	err := db.QueryRowContext(ctx, s.D.Rebind(`SELECT project, requests, input_tokens, output_tokens, weighted_tokens FROM project_usage_daily`)).
		Scan(&project, &req, &in, &out, &weighted)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if project != "app-one" || req != 3 || in != 250 || out != 60 || weighted != 390 {
		t.Fatalf("unexpected aggregate project=%s req=%d in=%d out=%d weighted=%d", project, req, in, out, weighted)
	}
}
