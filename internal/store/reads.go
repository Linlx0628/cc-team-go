package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// UsageFilter is the common filter for accounting reads. Empty fields mean
// "no filter"; From/To are inclusive Beijing dates ("2006-01-02").
type UsageFilter struct {
	Profile string
	UserKey string
	From    string
	To      string
	Limit   int
}

// --- DTOs (json field names mirror the old /api/stats payload) -------------

// DailyStat is one row of the daily trend.
type DailyStat struct {
	Date                string `json:"date"`
	InputTokens         int64  `json:"inputTokens"`
	OutputTokens        int64  `json:"outputTokens"`
	Requests            int64  `json:"requests"`
	CacheCreationTokens int64  `json:"cacheCreationTokens"`
	CacheReadTokens     int64  `json:"cacheReadTokens"`
	WeightedTokens      int64  `json:"weightedTokens"`
}

// DailyUserStat is one (date, user) accounting row.
type DailyUserStat struct {
	Date                string `json:"date"`
	UserKey             string `json:"userKey"`
	InputTokens         int64  `json:"inputTokens"`
	OutputTokens        int64  `json:"outputTokens"`
	Requests            int64  `json:"requests"`
	CacheCreationTokens int64  `json:"cacheCreationTokens"`
	CacheReadTokens     int64  `json:"cacheReadTokens"`
	WeightedTokens      int64  `json:"weightedTokens"`
}

// UserStat is the lifetime counters row from users.
type UserStat struct {
	UserKey             string `json:"userKey"`
	Name                string `json:"name"`
	TotalInputTokens    int64  `json:"totalInputTokens"`
	TotalOutputTokens   int64  `json:"totalOutputTokens"`
	TotalRequests       int64  `json:"totalRequests"`
	CacheCreationTokens int64  `json:"cacheCreationTokens"`
	CacheReadTokens     int64  `json:"cacheReadTokens"`
	LastActive          string `json:"lastActive"`
}

// ModelStat is a per-model lifetime counter.
type ModelStat struct {
	Profile  string `json:"profile"`
	Model    string `json:"model"`
	Tokens   int64  `json:"tokens"`
	Requests int64  `json:"requests"`
}

// HourlyStat is one (date, hour) row of the hourly chart.
type HourlyStat struct {
	Date                string `json:"date"`
	Hour                string `json:"hour"`
	Requests            int64  `json:"requests"`
	InputTokens         int64  `json:"inputTokens"`
	OutputTokens        int64  `json:"outputTokens"`
	CacheCreationTokens int64  `json:"cacheCreationTokens"`
	CacheReadTokens     int64  `json:"cacheReadTokens"`
}

// DailyModelStat is one (date, user, model) row, used by the model breakdown.
type DailyModelStat struct {
	Date         string `json:"date"`
	UserKey      string `json:"userKey"`
	Model        string `json:"model"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	Requests     int64  `json:"requests"`
}

// DailyClientStat is one (date, user, client) row.
type DailyClientStat struct {
	Date         string `json:"date"`
	UserKey      string `json:"userKey"`
	Client       string `json:"client"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	Requests     int64  `json:"requests"`
}

// DailyHourlyStat is one (date, user, hour) row.
type DailyHourlyStat struct {
	Date         string `json:"date"`
	UserKey      string `json:"userKey"`
	Hour         string `json:"hour"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	Requests     int64  `json:"requests"`
}

// ErrorRow mirrors one row of the errors table for the admin error list.
type ErrorRow struct {
	ID         int64  `json:"id"`
	Time       string `json:"time"`
	User       string `json:"user"`
	UserKey    string `json:"userKey"`
	StatusCode int64  `json:"statusCode"`
	Error      string `json:"error"`
	Path       string `json:"path"`
	Model      string `json:"model"`
}

// PoolUsage is the aggregated usage of a quota pool for one user on one day.
type PoolUsage struct {
	Used      int64 `json:"used"`
	Raw       int64 `json:"raw"`
	CacheRead int64 `json:"cacheRead"`
}

// PersonalDay is one day of a member's usage trend.
type PersonalDay struct {
	Date       string `json:"date"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheWrite int64  `json:"cacheWrite"`
	CacheRead  int64  `json:"cacheRead"`
	Requests   int64  `json:"requests"`
	Total      int64  `json:"total"`
}

// PersonalModel is the per-model usage of one member.
type PersonalModel struct {
	Model        string `json:"model"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	Requests     int64  `json:"requests"`
}

// PersonalClient is the per-client usage of one member.
type PersonalClient struct {
	Client       string `json:"client"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	Requests     int64  `json:"requests"`
}

// PersonalHourly is the hourly usage of one member on a day.
type PersonalHourly struct {
	Hour         string `json:"hour"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	Requests     int64  `json:"requests"`
}

// PersonalUsageQuery selects a member usage report. Today is the day used for
// the Today/Hourly sections (defaults to the last day in To, else today).
type PersonalUsageQuery struct {
	UserKey  string
	Profiles []string
	From     string
	To       string
	Today    string
}

// PersonalUsage is the member usage report.
type PersonalUsage struct {
	UserKey string           `json:"userKey"`
	Today   PersonalDay      `json:"today"`
	Trend   []PersonalDay    `json:"trend"`
	Models  []PersonalModel  `json:"models"`
	Clients []PersonalClient `json:"clients"`
	Hourly  []PersonalHourly `json:"hourly"`
}

// --- where builder ---------------------------------------------------------

type whereBuilder struct {
	conds []string
	args  []any
}

func (w *whereBuilder) add(cond string, args ...any) {
	w.conds = append(w.conds, cond)
	w.args = append(w.args, args...)
}

func (w *whereBuilder) common(f UsageFilter) {
	if f.Profile != "" {
		w.add("profile = ?", f.Profile)
	}
	if f.UserKey != "" {
		w.add("user_key = ?", f.UserKey)
	}
	if f.From != "" {
		w.add("date >= ?", f.From)
	}
	if f.To != "" {
		w.add("date <= ?", f.To)
	}
}

func (w *whereBuilder) profiles(col string, profiles []string) {
	if len(profiles) == 0 {
		return
	}
	placeholders := make([]string, len(profiles))
	args := make([]any, len(profiles))
	for i, p := range profiles {
		placeholders[i] = "?"
		args[i] = p
	}
	w.add(col+" IN ("+strings.Join(placeholders, ", ")+")", args...)
}

func (w *whereBuilder) sql() string {
	if len(w.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.conds, " AND ")
}

func (w *whereBuilder) query(q string) string {
	return q + w.sql()
}

func limitOrDefault(limit int) int {
	if limit <= 0 || limit > 5000 {
		return 200
	}
	return limit
}

// --- read queries ----------------------------------------------------------

// DailyTrend returns the per-day totals (date ascending).
func (s *Store) DailyTrend(ctx context.Context, f UsageFilter) ([]DailyStat, error) {
	w := &whereBuilder{}
	w.common(f)
	q := w.query(`SELECT date, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(requests),0), COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0),
		COALESCE(SUM(weighted_tokens),0)
		FROM usage_daily`) + ` GROUP BY date ORDER BY date`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyStat
	for rows.Next() {
		var d DailyStat
		if err := rows.Scan(&d.Date, &d.InputTokens, &d.OutputTokens, &d.Requests, &d.CacheCreationTokens, &d.CacheReadTokens, &d.WeightedTokens); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DailyByUser returns the per-day per-user totals.
func (s *Store) DailyByUser(ctx context.Context, f UsageFilter) ([]DailyUserStat, error) {
	w := &whereBuilder{}
	w.common(f)
	q := w.query(`SELECT date, user_key, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(requests),0), COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0),
		COALESCE(SUM(weighted_tokens),0)
		FROM usage_daily`) + ` GROUP BY date, user_key ORDER BY date, user_key`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyUserStat
	for rows.Next() {
		var d DailyUserStat
		if err := rows.Scan(&d.Date, &d.UserKey, &d.InputTokens, &d.OutputTokens, &d.Requests, &d.CacheCreationTokens, &d.CacheReadTokens, &d.WeightedTokens); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UserTotals returns the lifetime counters of every known user.
func (s *Store) UserTotals(ctx context.Context) ([]UserStat, error) {
	const q = `SELECT user_key, name, COALESCE(total_input,0), COALESCE(total_output,0),
		COALESCE(total_requests,0), COALESCE(cache_creation,0), COALESCE(cache_read,0),
		COALESCE(last_active,'')
		FROM users ORDER BY user_key`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserStat
	for rows.Next() {
		var u UserStat
		if err := rows.Scan(&u.UserKey, &u.Name, &u.TotalInputTokens, &u.TotalOutputTokens, &u.TotalRequests, &u.CacheCreationTokens, &u.CacheReadTokens, &u.LastActive); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ModelTotals returns lifetime per-model counters from usage_model.
func (s *Store) ModelTotals(ctx context.Context) ([]ModelStat, error) {
	const q = `SELECT profile, model, COALESCE(SUM(tokens),0), COALESCE(SUM(requests),0)
		FROM usage_model GROUP BY profile, model ORDER BY profile, model`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelStat
	for rows.Next() {
		var m ModelStat
		if err := rows.Scan(&m.Profile, &m.Model, &m.Tokens, &m.Requests); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ModelRangeStats returns per-model counters inside a date range, derived from
// usage_daily_model (the range-aware counterpart of ModelTotals).
func (s *Store) ModelRangeStats(ctx context.Context, f UsageFilter) ([]ModelStat, error) {
	w := &whereBuilder{}
	if f.Profile != "" {
		w.add("profile = ?", f.Profile)
	}
	if f.UserKey != "" {
		w.add("user_key = ?", f.UserKey)
	}
	if f.From != "" {
		w.add("date >= ?", f.From)
	}
	if f.To != "" {
		w.add("date <= ?", f.To)
	}
	q := w.query(`SELECT profile, model, COALESCE(SUM(input_tokens + output_tokens),0), COALESCE(SUM(requests),0)
		FROM usage_daily_model`) + ` GROUP BY profile, model ORDER BY profile, model`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelStat
	for rows.Next() {
		var m ModelStat
		if err := rows.Scan(&m.Profile, &m.Model, &m.Tokens, &m.Requests); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// HourlyStats returns per-(date,hour) totals for the hourly chart.
func (s *Store) HourlyStats(ctx context.Context, f UsageFilter) ([]HourlyStat, error) {
	w := &whereBuilder{}
	w.common(f)
	q := w.query(`SELECT date, hour, COALESCE(SUM(requests),0), COALESCE(SUM(input_tokens),0),
		COALESCE(SUM(output_tokens),0), COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0)
		FROM usage_hourly`) + ` GROUP BY date, hour ORDER BY date, hour`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HourlyStat
	for rows.Next() {
		var h HourlyStat
		if err := rows.Scan(&h.Date, &h.Hour, &h.Requests, &h.InputTokens, &h.OutputTokens, &h.CacheCreationTokens, &h.CacheReadTokens); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// DailyModelStats returns the per-(date,user,model) rows of the model matrix.
func (s *Store) DailyModelStats(ctx context.Context, f UsageFilter) ([]DailyModelStat, error) {
	w := &whereBuilder{}
	w.common(f)
	q := w.query(`SELECT date, user_key, model, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(requests),0)
		FROM usage_daily_model`) + ` GROUP BY date, user_key, model ORDER BY date, user_key, model`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyModelStat
	for rows.Next() {
		var d DailyModelStat
		if err := rows.Scan(&d.Date, &d.UserKey, &d.Model, &d.InputTokens, &d.OutputTokens, &d.Requests); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClientStats returns the per-(date,user,client) rows.
func (s *Store) ClientStats(ctx context.Context, f UsageFilter) ([]DailyClientStat, error) {
	w := &whereBuilder{}
	w.common(f)
	q := w.query(`SELECT date, user_key, client, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(requests),0)
		FROM usage_daily_client`) + ` GROUP BY date, user_key, client ORDER BY date, user_key, client`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyClientStat
	for rows.Next() {
		var d DailyClientStat
		if err := rows.Scan(&d.Date, &d.UserKey, &d.Client, &d.InputTokens, &d.OutputTokens, &d.Requests); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DailyHourlyStats returns the per-(date,user,hour) rows.
func (s *Store) DailyHourlyStats(ctx context.Context, f UsageFilter) ([]DailyHourlyStat, error) {
	w := &whereBuilder{}
	w.common(f)
	q := w.query(`SELECT date, user_key, hour, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(requests),0)
		FROM usage_daily_hourly`) + ` GROUP BY date, user_key, hour ORDER BY date, user_key, hour`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DailyHourlyStat
	for rows.Next() {
		var d DailyHourlyStat
		if err := rows.Scan(&d.Date, &d.UserKey, &d.Hour, &d.InputTokens, &d.OutputTokens, &d.Requests); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Errors returns the newest error rows, mirroring the LIMIT 200 admin view.
func (s *Store) Errors(ctx context.Context, f UsageFilter) ([]ErrorRow, error) {
	w := &whereBuilder{}
	if f.Profile != "" {
		w.add("profile = ?", f.Profile)
	}
	if f.From != "" {
		w.add("time >= ?", f.From)
	}
	if f.To != "" {
		w.add("time <= ?", f.To)
	}
	limit := limitOrDefault(f.Limit)
	q := w.query(`SELECT id, time, COALESCE(user_name,''), COALESCE(user_key,''), COALESCE(status_code,0),
		COALESCE(error,''), COALESCE(path,''), COALESCE(model,'')
		FROM errors`) + ` ORDER BY id DESC LIMIT ` + fmt.Sprintf("%d", limit)
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ErrorRow
	for rows.Next() {
		var e ErrorRow
		if err := rows.Scan(&e.ID, &e.Time, &e.User, &e.UserKey, &e.StatusCode, &e.Error, &e.Path, &e.Model); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// PoolUsage aggregates one user's usage on one day across a set of profiles
// (the quota pool view). profiles empty means "all profiles".
func (s *Store) PoolUsage(ctx context.Context, date, userKey string, profiles []string) (PoolUsage, error) {
	w := &whereBuilder{}
	w.add("date = ?", date)
	if userKey != "" {
		w.add("user_key = ?", userKey)
	}
	w.profiles("profile", profiles)
	q := w.query(`SELECT COALESCE(SUM(weighted_tokens),0), COALESCE(SUM(input_tokens + output_tokens),0), COALESCE(SUM(cache_read),0)
		FROM usage_daily`)
	var p PoolUsage
	err := s.DB.QueryRowContext(ctx, s.rebind(q), w.args...).Scan(&p.Used, &p.Raw, &p.CacheRead)
	if err == sql.ErrNoRows {
		return PoolUsage{}, nil
	}
	return p, err
}

// PersonalUsage builds the member usage report.
func (s *Store) PersonalUsage(ctx context.Context, q PersonalUsageQuery) (PersonalUsage, error) {
	out := PersonalUsage{UserKey: q.UserKey}
	today := q.Today
	if today == "" {
		today = q.To
	}
	if today == "" {
		today = beijingDate(time.Now())
	}

	// Today totals (sum across the requested profiles).
	{
		w := &whereBuilder{}
		w.add("user_key = ?", q.UserKey)
		w.add("date = ?", today)
		w.profiles("profile", q.Profiles)
		sqlText := w.query(`SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(requests),0)
			FROM usage_daily`)
		var day PersonalDay
		day.Date = today
		if err := s.DB.QueryRowContext(ctx, s.rebind(sqlText), w.args...).Scan(&day.Input, &day.Output, &day.CacheWrite, &day.CacheRead, &day.Requests); err != nil && err != sql.ErrNoRows {
			return out, err
		}
		day.Total = totalTokens(day.Input, day.Output, day.CacheWrite, day.CacheRead)
		out.Today = day
	}

	// Trend with zero-filled gaps.
	{
		w := &whereBuilder{}
		w.add("user_key = ?", q.UserKey)
		if q.From != "" {
			w.add("date >= ?", q.From)
		}
		if q.To != "" {
			w.add("date <= ?", q.To)
		}
		w.profiles("profile", q.Profiles)
		sqlText := w.query(`SELECT date, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(requests),0)
			FROM usage_daily`) + ` GROUP BY date ORDER BY date`
		rows, err := s.DB.QueryContext(ctx, s.rebind(sqlText), w.args...)
		if err != nil {
			return out, err
		}
		byDate := make(map[string]PersonalDay)
		for rows.Next() {
			var d PersonalDay
			if err := rows.Scan(&d.Date, &d.Input, &d.Output, &d.CacheWrite, &d.CacheRead, &d.Requests); err != nil {
				rows.Close()
				return out, err
			}
			d.Total = totalTokens(d.Input, d.Output, d.CacheWrite, d.CacheRead)
			byDate[d.Date] = d
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
		for _, day := range dateRange(q.From, q.To) {
			if d, ok := byDate[day]; ok {
				out.Trend = append(out.Trend, d)
			} else {
				out.Trend = append(out.Trend, PersonalDay{Date: day})
			}
		}
	}

	// Models (range, or just today when no range was given).
	{
		w := &whereBuilder{}
		w.add("user_key = ?", q.UserKey)
		if q.From != "" {
			w.add("date >= ?", q.From)
		}
		if q.To != "" {
			w.add("date <= ?", q.To)
		} else {
			w.add("date = ?", today)
		}
		w.profiles("profile", q.Profiles)
		sqlText := w.query(`SELECT model, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(requests),0)
			FROM usage_daily_model`) + ` GROUP BY model ORDER BY model`
		rows, err := s.DB.QueryContext(ctx, s.rebind(sqlText), w.args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var m PersonalModel
			if err := rows.Scan(&m.Model, &m.InputTokens, &m.OutputTokens, &m.Requests); err != nil {
				rows.Close()
				return out, err
			}
			out.Models = append(out.Models, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
	}

	// Clients.
	{
		w := &whereBuilder{}
		w.add("user_key = ?", q.UserKey)
		if q.From != "" {
			w.add("date >= ?", q.From)
		}
		if q.To != "" {
			w.add("date <= ?", q.To)
		}
		w.profiles("profile", q.Profiles)
		sqlText := w.query(`SELECT client, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(requests),0)
			FROM usage_daily_client`) + ` GROUP BY client ORDER BY client`
		rows, err := s.DB.QueryContext(ctx, s.rebind(sqlText), w.args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var c PersonalClient
			if err := rows.Scan(&c.Client, &c.InputTokens, &c.OutputTokens, &c.Requests); err != nil {
				rows.Close()
				return out, err
			}
			out.Clients = append(out.Clients, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
	}

	// Hourly for today.
	{
		w := &whereBuilder{}
		w.add("user_key = ?", q.UserKey)
		w.add("date = ?", today)
		w.profiles("profile", q.Profiles)
		sqlText := w.query(`SELECT hour, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(requests),0)
			FROM usage_daily_hourly`) + ` GROUP BY hour ORDER BY hour`
		rows, err := s.DB.QueryContext(ctx, s.rebind(sqlText), w.args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var h PersonalHourly
			if err := rows.Scan(&h.Hour, &h.InputTokens, &h.OutputTokens, &h.Requests); err != nil {
				rows.Close()
				return out, err
			}
			out.Hourly = append(out.Hourly, h)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
	}

	return out, nil
}

// totalTokens is the old dashboard "total" = input+output+cache write+cache read.
func totalTokens(in, out, cacheWrite, cacheRead int64) int64 {
	return in + out + cacheWrite + cacheRead
}

// dateRange returns every Beijing date between from and to (inclusive).
func dateRange(from, to string) []string {
	if from == "" || to == "" {
		return nil
	}
	f, err := time.ParseInLocation("2006-01-02", from, cst)
	if err != nil {
		return nil
	}
	t, err := time.ParseInLocation("2006-01-02", to, cst)
	if err != nil {
		return nil
	}
	if f.After(t) {
		return nil
	}
	var out []string
	for d := f; !d.After(t); d = d.AddDate(0, 0, 1) {
		out = append(out, d.Format("2006-01-02"))
		if len(out) > 4000 {
			return out
		}
	}
	return out
}
