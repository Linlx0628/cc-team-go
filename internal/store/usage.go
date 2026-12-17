package store

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// NoSession is the sentinel session id the gateway uses for non-session
// requests. It is never written to usage_session.
const NoSession = "nosession"

// UsageEvent is one completed upstream request, already enriched by the
// gateway with billing weights and quota multipliers (the store only persists
// values, it never re-computes pricing).
type UsageEvent struct {
	Profile  string
	UserKey  string
	UserName string

	// Date is the Beijing calendar date; empty derives it from At.
	Date string
	// Hour is the 15-minute slot ("14:00"/"14:15"); empty derives it from At.
	Hour    string
	Model   string
	Client  string
	Project string
	Session string

	// Per-request metadata used by the unified request_logs history.
	Protocol        string
	TurnKind        string
	PointsMode      bool
	PointRate       float64
	DurationMs      int64
	ReasoningEffort string
	// LogRequest marks an event originating from a real gateway request; only
	// those events append to request_logs (tests/imports leave it false).
	LogRequest bool

	// At is the request completion time. FirstSeen/LastSeen default to At.
	At        time.Time
	FirstSeen time.Time
	LastSeen  time.Time

	InputTokens           int64
	OutputTokens          int64
	Requests              int64
	CacheCreation         int64
	CacheRead             int64
	WeightedTokens        int64
	BillingWeightedTokens int64
}

// RecordUsage persists one event synchronously (single transaction).
func (s *Store) RecordUsage(ctx context.Context, ev UsageEvent) error {
	return s.RecordUsageBatch(ctx, []UsageEvent{ev})
}

// RecordUsageBatch persists a set of events in one transaction. Events are
// aggregated in memory first, so N events touching the same row produce a
// single multi-row upsert per table instead of N round trips.
func (s *Store) RecordUsageBatch(ctx context.Context, events []UsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	prepared, _ := prepareUsage(events, time.Now())
	if len(prepared) == 0 {
		return nil
	}
	return s.writeBatch(ctx, prepared, nil)
}

// prepareUsage normalises events and drops the ones that cannot be accounted
// (missing user key). Requests<0 are treated as invalid, 0 defaults to 1.
func prepareUsage(events []UsageEvent, now time.Time) ([]UsageEvent, []PointRecord) {
	out := make([]UsageEvent, 0, len(events))
	for _, ev := range events {
		if ev.UserKey == "" {
			continue
		}
		if ev.Requests < 0 {
			continue
		}
		if ev.Requests == 0 {
			ev.Requests = 1
		}
		if ev.At.IsZero() {
			ev.At = now
		}
		if ev.Date == "" {
			ev.Date = beijingDate(ev.At)
		}
		ev.Hour = hourSlotOf(ev.Hour, ev.At)
		if ev.FirstSeen.IsZero() {
			ev.FirstSeen = ev.At
		}
		if ev.LastSeen.IsZero() {
			ev.LastSeen = ev.At
		}
		out = append(out, ev)
	}
	return out, nil
}

// writeBatch runs all writes of one batch inside a single transaction.
func (s *Store) writeBatch(ctx context.Context, usage []UsageEvent, points []PointRecord) error {
	wctx, cancel := context.WithTimeout(ctx, s.WriteTimeout)
	defer cancel()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	tx, err := s.DB.BeginTx(wctx, nil)
	if err != nil {
		return err
	}
	if err := s.writeUsage(wctx, tx, usage); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := s.writeProjectUsage(wctx, tx, usage); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := s.writeRequestLogs(wctx, tx, usage); err != nil {
		_ = tx.Rollback()
		return err
	}
	if len(points) > 0 {
		if err := s.writePoints(wctx, tx, points); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// --- per-table aggregation -------------------------------------------------

type userKey struct {
	profile string
	userKey string
}

type dailyKey struct {
	profile string
	date    string
	userKey string
}

type dailyModelKey struct {
	profile string
	date    string
	userKey string
	model   string
}

type dailyHourlyKey struct {
	profile string
	date    string
	userKey string
	hour    string
}

type modelKey struct {
	profile string
	model   string
}

type hourlyKey struct {
	profile string
	date    string
	hour    string
}

type hourlyModelKey struct {
	profile string
	date    string
	userKey string
	hour    string
	model   string
}

type sessionKey struct {
	profile string
	userKey string
	session string
	date    string
}

type dailyClientKey struct {
	profile string
	date    string
	userKey string
	client  string
}

type usageSum struct {
	input, output, requests, cacheCreation, cacheRead, weighted, billing int64
}

func (u *usageSum) add(ev UsageEvent) {
	u.input += ev.InputTokens
	u.output += ev.OutputTokens
	u.requests += ev.Requests
	u.cacheCreation += ev.CacheCreation
	u.cacheRead += ev.CacheRead
	u.weighted += ev.WeightedTokens
	u.billing += ev.BillingWeightedTokens
}

type userAgg struct {
	name                     string
	input, output, requests  int64
	cacheCreation, cacheRead int64
	lastActive               string
}

type sessionAgg struct {
	firstSeen, lastSeen                               string
	input, output, requests, cacheCreation, cacheRead int64
	client                                            string
}

// writeUsage aggregates events per primary key and emits one multi-row upsert
// per table. All tables are part of the same transaction.
func (s *Store) writeUsage(ctx context.Context, tx *sql.Tx, events []UsageEvent) error {
	users := make(map[userKey]*userAgg, len(events))
	days := make(map[dailyKey]*usageSum, len(events))
	dayModels := make(map[dailyModelKey]*usageSum, len(events))
	dayHourly := make(map[dailyHourlyKey]*usageSum, len(events))
	models := make(map[modelKey]*usageSum, len(events))
	hourly := make(map[hourlyKey]*usageSum, len(events))
	hourlyModels := make(map[hourlyModelKey]*usageSum, len(events))
	sessions := make(map[sessionKey]*sessionAgg, len(events))
	dayClients := make(map[dailyClientKey]*usageSum, len(events))

	for _, ev := range events {
		uk := userKey{ev.Profile, ev.UserKey}
		ua := users[uk]
		if ua == nil {
			ua = &userAgg{}
			users[uk] = ua
		}
		if ev.UserName != "" {
			ua.name = ev.UserName
		}
		ua.input += ev.InputTokens
		ua.output += ev.OutputTokens
		ua.requests += ev.Requests
		ua.cacheCreation += ev.CacheCreation
		ua.cacheRead += ev.CacheRead
		if la := isoMillis(ev.At); la > ua.lastActive {
			ua.lastActive = la
		}

		dk := dailyKey{ev.Profile, ev.Date, ev.UserKey}
		if days[dk] == nil {
			days[dk] = &usageSum{}
		}
		days[dk].add(ev)

		dmk := dailyModelKey{ev.Profile, ev.Date, ev.UserKey, ev.Model}
		if dayModels[dmk] == nil {
			dayModels[dmk] = &usageSum{}
		}
		dayModels[dmk].add(ev)

		dhk := dailyHourlyKey{ev.Profile, ev.Date, ev.UserKey, ev.Hour}
		if dayHourly[dhk] == nil {
			dayHourly[dhk] = &usageSum{}
		}
		dayHourly[dhk].add(ev)

		mk := modelKey{ev.Profile, ev.Model}
		if models[mk] == nil {
			models[mk] = &usageSum{}
		}
		models[mk].add(ev)

		hk := hourlyKey{ev.Profile, ev.Date, ev.Hour}
		if hourly[hk] == nil {
			hourly[hk] = &usageSum{}
		}
		hourly[hk].add(ev)

		hmk := hourlyModelKey{ev.Profile, ev.Date, ev.UserKey, ev.Hour, ev.Model}
		if hourlyModels[hmk] == nil {
			hourlyModels[hmk] = &usageSum{}
		}
		hourlyModels[hmk].add(ev)

		if ev.Session != "" && ev.Session != NoSession {
			sk := sessionKey{ev.Profile, ev.UserKey, ev.Session, ev.Date}
			sa := sessions[sk]
			first := isoMillis(ev.FirstSeen)
			last := isoMillis(ev.LastSeen)
			if sa == nil {
				sa = &sessionAgg{firstSeen: first, lastSeen: last, client: ev.Client}
				sessions[sk] = sa
			} else {
				if first < sa.firstSeen {
					sa.firstSeen = first
				}
				if last > sa.lastSeen {
					sa.lastSeen = last
				}
			}
			sa.input += ev.InputTokens
			sa.output += ev.OutputTokens
			sa.requests += ev.Requests
			sa.cacheCreation += ev.CacheCreation
			sa.cacheRead += ev.CacheRead
		}

		if ev.Client != "" {
			dck := dailyClientKey{ev.Profile, ev.Date, ev.UserKey, ev.Client}
			if dayClients[dck] == nil {
				dayClients[dck] = &usageSum{}
			}
			dayClients[dck].add(ev)
		}
	}

	// users
	{
		rows := make([][]any, 0, len(users))
		for k, v := range users {
			rows = append(rows, []any{k.profile, k.userKey, v.name, v.input, v.output, v.requests, v.cacheCreation, v.cacheRead, v.lastActive})
		}
		if err := s.execUpsert(ctx, tx, s.usersTable(), rows); err != nil {
			return err
		}
	}
	// usage_daily
	{
		rows := make([][]any, 0, len(days))
		for k, v := range days {
			rows = append(rows, []any{k.profile, k.date, k.userKey, v.input, v.output, v.requests, v.cacheCreation, v.cacheRead, v.weighted, v.billing})
		}
		if err := s.execUpsert(ctx, tx, s.usageDailyTable(), rows); err != nil {
			return err
		}
	}
	// usage_model: tokens is input+output (legacy meaning, not weighted)
	{
		rows := make([][]any, 0, len(models))
		for k, v := range models {
			rows = append(rows, []any{k.profile, k.model, v.input + v.output, v.requests})
		}
		if err := s.execUpsert(ctx, tx, s.usageModelTable(), rows); err != nil {
			return err
		}
	}
	// usage_daily_model
	{
		rows := make([][]any, 0, len(dayModels))
		for k, v := range dayModels {
			rows = append(rows, []any{k.profile, k.date, k.userKey, k.model, v.input, v.output, v.requests, v.weighted, v.billing, v.cacheCreation, v.cacheRead})
		}
		if err := s.execUpsert(ctx, tx, s.usageDailyModelTable(), rows); err != nil {
			return err
		}
	}
	// usage_hourly
	{
		rows := make([][]any, 0, len(hourly))
		for k, v := range hourly {
			rows = append(rows, []any{k.profile, k.date, k.hour, v.requests, v.input, v.output, v.cacheCreation, v.cacheRead})
		}
		if err := s.execUpsert(ctx, tx, s.usageHourlyTable(), rows); err != nil {
			return err
		}
	}
	// usage_daily_hourly
	{
		rows := make([][]any, 0, len(dayHourly))
		for k, v := range dayHourly {
			rows = append(rows, []any{k.profile, k.date, k.userKey, k.hour, v.requests, v.input, v.output, v.cacheCreation, v.cacheRead, v.weighted})
		}
		if err := s.execUpsert(ctx, tx, s.usageDailyHourlyTable(), rows); err != nil {
			return err
		}
	}
	// usage_hourly_model
	{
		rows := make([][]any, 0, len(hourlyModels))
		for k, v := range hourlyModels {
			rows = append(rows, []any{k.profile, k.date, k.userKey, k.hour, k.model, v.requests, v.input, v.output, v.cacheCreation, v.cacheRead})
		}
		if err := s.execUpsert(ctx, tx, s.usageHourlyModelTable(), rows); err != nil {
			return err
		}
	}
	// usage_session
	{
		rows := make([][]any, 0, len(sessions))
		for k, v := range sessions {
			rows = append(rows, []any{k.profile, k.userKey, k.session, k.date, v.firstSeen, v.lastSeen, v.input, v.output, v.requests, v.cacheCreation, v.cacheRead, nullStr(v.client)})
		}
		if err := s.execUpsert(ctx, tx, s.usageSessionTable(), rows); err != nil {
			return err
		}
	}
	// usage_daily_client
	{
		rows := make([][]any, 0, len(dayClients))
		for k, v := range dayClients {
			rows = append(rows, []any{k.profile, k.date, k.userKey, k.client, v.input, v.output, v.requests, v.weighted})
		}
		if err := s.execUpsert(ctx, tx, s.usageDailyClientTable(), rows); err != nil {
			return err
		}
	}
	return nil
}

// --- table descriptors -----------------------------------------------------

func (s *Store) usersTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "users",
		cols: []string{"profile", "user_key", "name", "total_input", "total_output", "total_requests", "cache_creation", "cache_read", "last_active"},
		pk:   []string{"profile", "user_key"},
		updates: []string{
			"name = CASE WHEN {x}name = '' THEN {t}name ELSE {x}name END",
			sums("total_input"),
			sums("total_output"),
			sums("total_requests"),
			sums("cache_creation"),
			sums("cache_read"),
			"last_active = " + s.greatest("{t}last_active", "{x}last_active"),
		},
	}
}

func (s *Store) usageDailyTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "usage_daily",
		cols: []string{"profile", "date", "user_key", "input_tokens", "output_tokens", "requests", "cache_creation", "cache_read", "weighted_tokens", "billing_weighted_tokens"},
		pk:   []string{"profile", "date", "user_key"},
		updates: []string{
			sums("input_tokens"), sums("output_tokens"), sums("requests"),
			sums("cache_creation"), sums("cache_read"), sums("weighted_tokens"),
			"billing_weighted_tokens = COALESCE({t}billing_weighted_tokens, {t}weighted_tokens) + {x}billing_weighted_tokens",
		},
	}
}

func (s *Store) usageDailyModelTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "usage_daily_model",
		cols: []string{"profile", "date", "user_key", "model", "input_tokens", "output_tokens", "requests", "weighted_tokens", "billing_weighted_tokens", "cache_creation", "cache_read"},
		pk:   []string{"profile", "date", "user_key", "model"},
		updates: []string{
			sums("input_tokens"), sums("output_tokens"), sums("requests"),
			sums("weighted_tokens"),
			"billing_weighted_tokens = COALESCE({t}billing_weighted_tokens, {t}weighted_tokens) + {x}billing_weighted_tokens",
			sums("cache_creation"), sums("cache_read"),
		},
	}
}

func (s *Store) usageModelTable() upsertTable {
	return upsertTable{
		name: "usage_model",
		cols: []string{"profile", "model", "tokens", "requests"},
		pk:   []string{"profile", "model"},
		updates: []string{
			"tokens = {t}tokens + {x}tokens",
			"requests = {t}requests + {x}requests",
		},
	}
}

func (s *Store) usageHourlyTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "usage_hourly",
		cols: []string{"profile", "date", "hour", "requests", "input_tokens", "output_tokens", "cache_creation", "cache_read"},
		pk:   []string{"profile", "date", "hour"},
		updates: []string{
			sums("requests"), sums("input_tokens"), sums("output_tokens"),
			sums("cache_creation"), sums("cache_read"),
		},
	}
}

func (s *Store) usageDailyHourlyTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "usage_daily_hourly",
		cols: []string{"profile", "date", "user_key", "hour", "requests", "input_tokens", "output_tokens", "cache_creation", "cache_read", "weighted_tokens"},
		pk:   []string{"profile", "date", "user_key", "hour"},
		updates: []string{
			sums("requests"), sums("input_tokens"), sums("output_tokens"),
			sums("cache_creation"), sums("cache_read"), sums("weighted_tokens"),
		},
	}
}

func (s *Store) usageHourlyModelTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "usage_hourly_model",
		cols: []string{"profile", "date", "user_key", "hour", "model", "requests", "input_tokens", "output_tokens", "cache_creation", "cache_read"},
		pk:   []string{"profile", "date", "user_key", "hour", "model"},
		updates: []string{
			sums("requests"), sums("input_tokens"), sums("output_tokens"),
			sums("cache_creation"), sums("cache_read"),
		},
	}
}

func (s *Store) usageSessionTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "usage_session",
		cols: []string{"profile", "user_key", "session", "date", "first_seen", "last_seen", "input_tokens", "output_tokens", "requests", "cache_creation", "cache_read", "client"},
		pk:   []string{"profile", "user_key", "session", "date"},
		updates: []string{
			"first_seen = " + s.least("{t}first_seen", "{x}first_seen"),
			"last_seen = " + s.greatest("{t}last_seen", "{x}last_seen"),
			sums("input_tokens"), sums("output_tokens"), sums("requests"),
			sums("cache_creation"), sums("cache_read"),
			// client is first-wins: a conflicting row keeps its original value.
		},
	}
}

func (s *Store) usageDailyClientTable() upsertTable {
	sums := func(col string) string { return col + " = {t}" + col + " + {x}" + col }
	return upsertTable{
		name: "usage_daily_client",
		cols: []string{"profile", "date", "user_key", "client", "input_tokens", "output_tokens", "requests", "weighted_tokens"},
		pk:   []string{"profile", "date", "user_key", "client"},
		updates: []string{
			sums("input_tokens"), sums("output_tokens"), sums("requests"),
			sums("weighted_tokens"),
		},
	}
}

// projectUsageKey aggregates one batch by the request's X-CC-Project label.
type projectUsageKey struct {
	date, project, profile, userKey, model string
}

type projectUsageRow struct {
	requests, input, output, cacheCreation, cacheRead, weighted, billing int64
}

// writeProjectUsage upserts the per-project aggregation of one usage batch.
// The table is only touched by this writer (one transaction per batch), so the
// request path never pays an extra round trip.
func (s *Store) writeProjectUsage(ctx context.Context, tx *sql.Tx, usage []UsageEvent) error {
	agg := make(map[projectUsageKey]*projectUsageRow, len(usage))
	for _, ev := range usage {
		project := projectLabel(ev.Project)
		if project == "" {
			continue
		}
		key := projectUsageKey{ev.Date, project, ev.Profile, ev.UserKey, ev.Model}
		row := agg[key]
		if row == nil {
			row = &projectUsageRow{}
			agg[key] = row
		}
		row.requests += ev.Requests
		row.input += ev.InputTokens
		row.output += ev.OutputTokens
		row.cacheCreation += ev.CacheCreation
		row.cacheRead += ev.CacheRead
		row.weighted += ev.WeightedTokens
		row.billing += ev.BillingWeightedTokens
	}
	if len(agg) == 0 {
		return nil
	}
	var query string
	switch s.D.Name() {
	case "mysql":
		query = `INSERT INTO project_usage_daily(date, project, profile, user_key, model, requests, input_tokens, output_tokens, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE requests=requests+VALUES(requests), input_tokens=input_tokens+VALUES(input_tokens), output_tokens=output_tokens+VALUES(output_tokens), cache_creation=cache_creation+VALUES(cache_creation), cache_read=cache_read+VALUES(cache_read), weighted_tokens=weighted_tokens+VALUES(weighted_tokens), billing_weighted_tokens=billing_weighted_tokens+VALUES(billing_weighted_tokens)`
	default:
		query = `INSERT INTO project_usage_daily(date, project, profile, user_key, model, requests, input_tokens, output_tokens, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(date, project, profile, user_key, model) DO UPDATE SET requests=project_usage_daily.requests+excluded.requests, input_tokens=project_usage_daily.input_tokens+excluded.input_tokens, output_tokens=project_usage_daily.output_tokens+excluded.output_tokens, cache_creation=project_usage_daily.cache_creation+excluded.cache_creation, cache_read=project_usage_daily.cache_read+excluded.cache_read, weighted_tokens=project_usage_daily.weighted_tokens+excluded.weighted_tokens, billing_weighted_tokens=project_usage_daily.billing_weighted_tokens+excluded.billing_weighted_tokens`
	}
	query = s.D.Rebind(query)
	for key, row := range agg {
		if _, err := tx.ExecContext(ctx, query, key.date, key.project, key.profile, key.userKey, key.model,
			row.requests, row.input, row.output, row.cacheCreation, row.cacheRead, row.weighted, row.billing); err != nil {
			return err
		}
	}
	return nil
}

// projectLabel normalises the attribution label; empty headers are skipped so
// unattributed traffic keeps using the existing daily tables only.
func projectLabel(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return ""
	}
	if len([]rune(v)) > 80 {
		r := []rune(v)
		v = string(r[:80])
	}
	return v
}
