package member

import (
	"context"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
)

// This file holds the member-side aggregates that the legacy Node server
// computed with dedicated SQL helpers:
//
//   - pointStats  (近 30 天点数统计：每日柱、按方案/模型分布、Top 榜)
//   - profileStats (analysis：按方案的区间/今日用量)
//   - modelRows    (analysis：模型 × 方案的富字段表，含缓存/倍率/计权/点数)
//
// They read the raw tables (usage_daily / usage_daily_model / point_requests)
// because store.PersonalUsage only aggregates across profiles.

// pointStatEntry is one row of a point distribution table.
type pointStatEntry struct {
	Name                  string  `json:"name"`
	Profile               string  `json:"profile,omitempty"`
	Model                 string  `json:"model,omitempty"`
	Protocol              string  `json:"protocol,omitempty"`
	Points                float64 `json:"points"`
	Requests              int64   `json:"requests"`
	BillingWeightedTokens int64   `json:"billingWeightedTokens"`
}

// pointStatsWindow mirrors the legacy 30-day statistics window. The
// point_requests table only guarantees 90 days of retention, so the window is
// clamped to that floor.
const pointStatsDays = 30
const pointStatsRetentionDays = 90

// memberPointStats builds the point statistics block (legacy
// buildMemberPointStats). The result is attached to every my-usage response
// while points mode is enabled.
func (s *Server) memberPointStats(ctx context.Context, cfg *config.Config, m *memberSession, profiles []*config.Profile, end string) map[string]any {
	if end == "" {
		end = todayDate()
	}
	from := addDays(end, -(pointStatsDays - 1))
	if floor := addDays(end, -(pointStatsRetentionDays - 1)); from < floor {
		from = floor
	}
	suffixes := suffixesOf(profiles)

	// Daily buckets, zero-filled so the bar chart never shifts.
	daily := make([]map[string]any, 0, pointStatsDays)
	byDate := map[string][2]int64{} // date -> {billingWeighted, requests}
	if rows, err := s.pointRequestDaily(ctx, m.Key, suffixes, from, end); err == nil {
		for _, r := range rows {
			byDate[r.date] = [2]int64{r.billing, r.requests}
		}
	}
	totalBilling := int64(0)
	totalRequests := int64(0)
	activeDays := 0
	todayPoints := 0.0
	maxPoints := 0.0
	peakDate := ""
	for i := 0; i < pointStatsDays; i++ {
		date := addDays(from, i)
		v := byDate[date]
		dayPoints := round2(points.FromBilling(v[0]))
		daily = append(daily, map[string]any{
			"date":     date,
			"points":   dayPoints,
			"requests": v[1],
		})
		totalBilling += v[0]
		totalRequests += v[1]
		if v[1] > 0 {
			activeDays++
		}
		if date == end {
			todayPoints = dayPoints
		}
		if dayPoints > maxPoints {
			maxPoints = dayPoints
			peakDate = date
		}
	}
	totalPoints := round2(points.FromBilling(totalBilling))
	var peakDay any
	if peakDate != "" && maxPoints > 0 {
		peakDay = map[string]any{"date": peakDate, "points": maxPoints}
	}

	byProfile := map[string]pointStatEntry{}
	byModel := map[string]pointStatEntry{}
	topProfiles := []pointStatEntry{}
	topModels := []pointStatEntry{}
	names := profileNameMap(profiles)
	if rows, err := s.pointRequestByProfile(ctx, m.Key, suffixes, from, end, 10); err == nil {
		for _, r := range rows {
			entry := pointStatEntry{
				Name:                  names[r.profile],
				Profile:               r.profile,
				Points:                round2(points.FromBilling(r.billing)),
				Requests:              r.requests,
				BillingWeightedTokens: r.billing,
			}
			if entry.Name == "" {
				entry.Name = r.profile
			}
			byProfile[r.profile] = entry
			topProfiles = append(topProfiles, entry)
		}
	}
	if rows, err := s.pointRequestByModel(ctx, m.Key, suffixes, from, end, 10); err == nil {
		for _, r := range rows {
			label := r.model
			if r.protocol != "" {
				label += " · " + r.protocol
			}
			entry := pointStatEntry{
				Name:                  label,
				Model:                 r.model,
				Protocol:              r.protocol,
				Points:                round2(points.FromBilling(r.billing)),
				Requests:              r.requests,
				BillingWeightedTokens: r.billing,
			}
			byModel[label] = entry
			topModels = append(topModels, entry)
		}
	}

	return map[string]any{
		"days":                  pointStatsDays,
		"from":                  from,
		"to":                    end,
		"unitTokens":            points.Unit,
		"daily":                 daily,
		"totalPoints":           totalPoints,
		"avgDailyPoints":        round2(totalPoints / float64(pointStatsDays)),
		"todayPoints":           todayPoints,
		"activeDays":            activeDays,
		"peakDay":               peakDay,
		"requests":              totalRequests,
		"billingWeightedTokens": totalBilling,
		"byProfile":             byProfile,
		"byModel":               byModel,
		"topProfiles":           topProfiles,
		"topModels":             topModels,
	}
}

type pointRequestDailyRow struct {
	date     string
	billing  int64
	requests int64
}

func (s *Server) pointRequestDaily(ctx context.Context, userKey string, suffixes []string, from, to string) ([]pointRequestDailyRow, error) {
	extra, args := profileFilter(suffixes)
	q := `SELECT day, COALESCE(SUM(billing_weighted_tokens),0), COUNT(*) FROM point_requests
		WHERE user_key = ? AND day >= ? AND day <= ?` + extra + ` GROUP BY day ORDER BY day`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), append([]any{userKey, from, to}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pointRequestDailyRow
	for rows.Next() {
		var r pointRequestDailyRow
		if err := rows.Scan(&r.date, &r.billing, &r.requests); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

type pointRequestGroupRow struct {
	profile  string
	model    string
	protocol string
	billing  int64
	requests int64
}

func (s *Server) pointRequestByProfile(ctx context.Context, userKey string, suffixes []string, from, to string, limit int) ([]pointRequestGroupRow, error) {
	extra, args := profileFilter(suffixes)
	q := `SELECT profile, COALESCE(SUM(billing_weighted_tokens),0), COUNT(*) FROM point_requests
		WHERE user_key = ? AND day >= ? AND day <= ?` + extra + ` GROUP BY profile ORDER BY 2 DESC, profile LIMIT ?`
	args = append([]any{userKey, from, to}, args...)
	args = append(args, limit)
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pointRequestGroupRow
	for rows.Next() {
		var r pointRequestGroupRow
		if err := rows.Scan(&r.profile, &r.billing, &r.requests); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) pointRequestByModel(ctx context.Context, userKey string, suffixes []string, from, to string, limit int) ([]pointRequestGroupRow, error) {
	extra, args := profileFilter(suffixes)
	q := `SELECT model, protocol, COALESCE(SUM(billing_weighted_tokens),0), COUNT(*) FROM point_requests
		WHERE user_key = ? AND day >= ? AND day <= ?` + extra + ` GROUP BY model, protocol ORDER BY 3 DESC, model LIMIT ?`
	args = append([]any{userKey, from, to}, args...)
	args = append(args, limit)
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pointRequestGroupRow
	for rows.Next() {
		var r pointRequestGroupRow
		if err := rows.Scan(&r.model, &r.protocol, &r.billing, &r.requests); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- analysis: per-plan aggregates (G15) ----------------------------------

type profileStatRow struct {
	Requests              int64   `json:"requests"`
	Tokens                int64   `json:"tokens"`
	CacheRead             int64   `json:"cacheRead"`
	CacheWrite            int64   `json:"cacheWrite"`
	Weighted              int64   `json:"weighted"`
	BillingWeightedTokens int64   `json:"billingWeightedTokens"`
	Points                float64 `json:"points"`
	TodayRequests         int64   `json:"todayRequests"`
	TodayTokens           int64   `json:"todayTokens"`
	TodayPoints           float64 `json:"todayPoints"`
}

// analysisProfileStats aggregates the selected range and today by profile
// suffix. Data comes from usage_daily (requests/tokens/cache) and
// point_requests (points), which is why it cannot reuse PersonalUsage.
func (s *Server) analysisProfileStats(ctx context.Context, m *memberSession, profiles []*config.Profile, start, end, today string) map[string]profileStatRow {
	out := map[string]profileStatRow{}
	suffixes := suffixesOf(profiles)
	if len(suffixes) == 0 {
		return out
	}
	names := profileNameMap(profiles)
	extra, args := profileFilter(suffixes)

	type acc struct {
		requests, input, output, cacheRead, cacheWrite, weighted, billing int64
	}
	read := func(dateFrom, dateTo string) map[string]*acc {
		q := `SELECT profile, COALESCE(SUM(requests),0), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
			COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(weighted_tokens),0),
			COALESCE(SUM(billing_weighted_tokens),0)
			FROM usage_daily WHERE user_key = ? AND date >= ? AND date <= ?` + extra + ` GROUP BY profile`
		rs, err := s.st.DB.QueryContext(ctx, s.rebind(q), append([]any{m.Key, dateFrom, dateTo}, args...)...)
		if err != nil {
			return nil
		}
		defer rs.Close()
		res := map[string]*acc{}
		for rs.Next() {
			var profile string
			var a acc
			if err := rs.Scan(&profile, &a.requests, &a.input, &a.output, &a.cacheWrite, &a.cacheRead, &a.weighted, &a.billing); err != nil {
				return nil
			}
			res[profile] = &a
		}
		return res
	}
	period := read(start, end)
	if period == nil {
		return out
	}
	todayAcc := read(today, today)
	pointsPeriod := map[string]float64{}
	pointsToday := map[string]float64{}
	if rows, err := s.pointRequestByProfile(ctx, m.Key, suffixes, start, end, 100); err == nil {
		for _, r := range rows {
			pointsPeriod[r.profile] = round2(points.FromBilling(r.billing))
		}
	}
	if today != "" {
		if rows, err := s.pointRequestByProfile(ctx, m.Key, suffixes, today, today, 100); err == nil {
			for _, r := range rows {
				pointsToday[r.profile] = round2(points.FromBilling(r.billing))
			}
		}
	}
	for suffix, a := range period {
		row := profileStatRow{
			Requests:              a.requests,
			Tokens:                a.input + a.output,
			CacheRead:             a.cacheRead,
			CacheWrite:            a.cacheWrite,
			Weighted:              a.weighted,
			BillingWeightedTokens: a.billing,
			Points:                pointsPeriod[suffix],
		}
		if t := todayAcc[suffix]; t != nil {
			row.TodayRequests = t.requests
			row.TodayTokens = t.input + t.output
		}
		row.TodayPoints = pointsToday[suffix]
		out[suffix] = row
	}
	// A profile with point-only activity in the window still deserves a row.
	for suffix := range pointsPeriod {
		if _, ok := out[suffix]; ok {
			continue
		}
		out[suffix] = profileStatRow{Points: pointsPeriod[suffix], TodayPoints: pointsToday[suffix]}
	}
	_ = names
	return out
}

// --- analysis: model × profile rows (G16) ---------------------------------

type modelStatRow struct {
	Profile               string  `json:"profile"`
	ProfileName           string  `json:"profileName"`
	Model                 string  `json:"model"`
	Protocol              string  `json:"protocol"`
	Requests              int64   `json:"requests"`
	InputTokens           int64   `json:"inputTokens"`
	OutputTokens          int64   `json:"outputTokens"`
	CacheRead             int64   `json:"cacheRead"`
	CacheWrite            int64   `json:"cacheWrite"`
	Total                 int64   `json:"total"`
	Weighted              int64   `json:"weighted"`
	BillingWeightedTokens int64   `json:"billingWeightedTokens"`
	Points                float64 `json:"points"`
	Rate                  float64 `json:"rate"`
	RateIsDefault         bool    `json:"rateIsDefault"`
	InPeak                bool    `json:"inPeak"`
}

// analysisModelRows aggregates per model and profile with the fields the
// analysis table needs (cache read/write, current rate, weighted tokens and
// the point cost of the billing-weighted tokens).
func (s *Server) analysisModelRows(ctx context.Context, cfg *config.Config, m *memberSession, profiles []*config.Profile, start, end string) []modelStatRow {
	suffixes := suffixesOf(profiles)
	if len(suffixes) == 0 {
		return []modelStatRow{}
	}
	bySuffix := map[string]*config.Profile{}
	names := map[string]string{}
	for _, p := range profiles {
		bySuffix[p.Suffix] = p
		names[p.Suffix] = p.Name
	}
	extra, args := profileFilter(suffixes)
	q := `SELECT profile, model, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0), COALESCE(SUM(requests),0),
		COALESCE(SUM(weighted_tokens),0), COALESCE(SUM(billing_weighted_tokens),0)
		FROM usage_daily_model WHERE user_key = ? AND date >= ? AND date <= ?` + extra + `
		GROUP BY profile, model ORDER BY 9 DESC, model LIMIT 100`
	rs, err := s.st.DB.QueryContext(ctx, s.rebind(q), append([]any{m.Key, start, end}, args...)...)
	if err != nil {
		return []modelStatRow{}
	}
	defer rs.Close()
	now := time.Now()
	out := make([]modelStatRow, 0, 16)
	for rs.Next() {
		var row modelStatRow
		if err := rs.Scan(&row.Profile, &row.Model, &row.InputTokens, &row.OutputTokens, &row.CacheWrite, &row.CacheRead,
			&row.Requests, &row.Weighted, &row.BillingWeightedTokens); err != nil {
			return out
		}
		row.Total = row.InputTokens + row.OutputTokens + row.CacheRead + row.CacheWrite
		row.Points = round2(points.FromBilling(row.BillingWeightedTokens))
		row.ProfileName = names[row.Profile]
		if row.ProfileName == "" {
			row.ProfileName = row.Profile
		}
		if p := bySuffix[row.Profile]; p != nil {
			row.Protocol = string(p.Protocol)
			rate, peak := quota.Rate(p, row.Model, now, nil)
			row.Rate = rate
			row.InPeak = peak
			_, customQuota := p.ModelQuotaRates[row.Model]
			row.RateIsDefault = !customQuota
		}
		row.Rate = round2(row.Rate)
		out = append(out, row)
	}
	_ = cfg
	return out
}

// --- small helpers --------------------------------------------------------

// profileFilter renders " AND profile IN (?,?…)" with its args; no profiles
// means "no filter" (empty string, no args).
func profileFilter(values []string) (string, []any) {
	if len(values) == 0 {
		return "", nil
	}
	ph, args := inClause(values)
	return " AND profile IN (" + ph + ")", args
}

// fmtTokens renders a token volume the way the legacy UI did (K/M/B).
func fmtTokens(n int64) string {
	neg := ""
	if n < 0 {
		neg, n = "-", -n
	}
	switch {
	case n >= 1_000_000_000:
		return neg + trimZero(float64(n)/1e9) + "B"
	case n >= 1_000_000:
		return neg + trimZero(float64(n)/1e6) + "M"
	case n >= 1_000:
		return neg + trimZero(float64(n)/1e3) + "K"
	default:
		return neg + intToString(n)
	}
}

// fmtPoints renders a point amount without a trailing ".0".
func fmtPoints(v float64) string {
	return trimZero(v)
}

func trimZero(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// profileNameMap maps suffix -> display name.
func profileNameMap(profiles []*config.Profile) map[string]string {
	out := make(map[string]string, len(profiles))
	for _, p := range profiles {
		out[p.Suffix] = p.Name
	}
	return out
}
