// Package export ports the legacy plan-report exporter (lib/report-export.mjs
// + lib/xlsx.mjs + the /api/plan-export handlers): collect one plan's usage
// for a month/week period, render a self-contained HTML report, a five-sheet
// XLSX workbook and a CSV summary, and manage the export job records.
//
// The package is read-only with respect to the accounting tables; the only
// writes are export_jobs rows and files under the configured export directory.
package export

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/db"
)

// Params identifies one plan period to report on.
type Params struct {
	// Suffix is the profile suffix ("glm", "kimi", ...).
	Suffix string
	// ProfileName is the display name of the profile.
	ProfileName string
	Protocol    string
	Upstream    string
	// Period is "month" or "week".
	Period string
	// From/To are inclusive Beijing dates ("2006-01-02").
	From string
	To   string
}

// ProfileInfo is the minimal profile view the exporter needs.
type ProfileInfo struct {
	Name     string
	Suffix   string
	Protocol string
	Upstream string
}

// Summary totals one period.
type Summary struct {
	Requests     int64 `json:"requests"`
	Input        int64 `json:"input"`
	Output       int64 `json:"output"`
	CacheWrite   int64 `json:"cacheWrite"`
	CacheRead    int64 `json:"cacheRead"`
	Total        int64 `json:"total"`
	Weighted     int64 `json:"weighted"`
	ActiveUsers  int64 `json:"activeUsers"`
	DaysWithData int64 `json:"daysWithData"`
}

// DailyRow is one day of the report.
type DailyRow struct {
	Date       string `json:"date"`
	Requests   int64  `json:"requests"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheWrite int64  `json:"cacheWrite"`
	CacheRead  int64  `json:"cacheRead"`
	Total      int64  `json:"total"`
	Weighted   int64  `json:"weighted"`
}

// UserRow is one member of the plan aggregated over the period.
type UserRow struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	Requests   int64  `json:"requests"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheWrite int64  `json:"cacheWrite"`
	CacheRead  int64  `json:"cacheRead"`
	Total      int64  `json:"total"`
	Weighted   int64  `json:"weighted"`
	ActiveDays int64  `json:"activeDays"`
	LastDay    string `json:"lastDay"`
}

// ModelRow is one model aggregated over the period.
type ModelRow struct {
	Model      string `json:"model"`
	Requests   int64  `json:"requests"`
	Input      int64  `json:"input"`
	Output     int64  `json:"output"`
	CacheWrite int64  `json:"cacheWrite"`
	CacheRead  int64  `json:"cacheRead"`
	Total      int64  `json:"total"`
	Weighted   int64  `json:"weighted"`
}

// MatrixCell is the daily total for one member.
type MatrixCell struct {
	Requests int64 `json:"requests"`
	Total    int64 `json:"total"`
}

// AnalysisRow is one model's billing attribution.
type AnalysisRow struct {
	Model     string   `json:"model"`
	Requests  int64    `json:"requests"`
	Raw       int64    `json:"raw"`
	Weighted  int64    `json:"weighted"`
	BillShare float64  `json:"billShare"`
	CumShare  *float64 `json:"cumShare"`
	EffRate   *float64 `json:"effRate"`
}

// ModelAnalysis explains where the plan's weighted consumption went.
type ModelAnalysis struct {
	Rows         []AnalysisRow `json:"rows"`
	TopModel     *AnalysisRow  `json:"topModel"`
	Top2Share    float64       `json:"top2Share"`
	Attribution  float64       `json:"attribution"`
	PlanWeighted int64         `json:"planWeighted"`
	PlanRequests int64         `json:"planRequests"`
}

// Report is the complete data set rendered by HTML/XLSX/CSV.
type Report struct {
	ProfileName string `json:"profileName"`
	Protocol    string `json:"protocol"`
	Upstream    string `json:"upstream"`
	Period      string `json:"period"`
	From        string `json:"from"`
	To          string `json:"to"`
	GeneratedAt string `json:"generatedAt"`

	Summary       Summary                          `json:"summary"`
	Daily         []DailyRow                       `json:"daily"`
	Users         []UserRow                        `json:"users"`
	Models        []ModelRow                       `json:"models"`
	Matrix        map[string]map[string]MatrixCell `json:"matrix"`
	Days          []string                         `json:"days"`
	ModelAnalysis ModelAnalysis                    `json:"modelAnalysis"`
}

// CollectPlanReport aggregates the usage tables for one plan and period.
func CollectPlanReport(ctx context.Context, sqlDB *sql.DB, d *db.Dialect, p Params) (*Report, error) {
	r := &Report{
		ProfileName: p.ProfileName,
		Protocol:    p.Protocol,
		Upstream:    p.Upstream,
		Period:      p.Period,
		From:        p.From,
		To:          p.To,
		GeneratedAt: biztime.Now().Format("2006-01-02 15:04") + " (UTC+8)",
		Matrix:      map[string]map[string]MatrixCell{},
	}
	const dailySQL = `SELECT date, SUM(requests), SUM(input_tokens), SUM(output_tokens),
		SUM(cache_creation), SUM(cache_read), SUM(weighted_tokens)
		FROM usage_daily WHERE profile = ? AND date >= ? AND date <= ?
		GROUP BY date ORDER BY date`
	if err := eachRow(ctx, sqlDB, d,
		dailySQL, []any{p.Suffix, p.From, p.To},
		func(rows *sql.Rows) error {
			var dr DailyRow
			if err := rows.Scan(&dr.Date, &dr.Requests, &dr.Input, &dr.Output, &dr.CacheWrite, &dr.CacheRead, &dr.Weighted); err != nil {
				return err
			}
			dr.Total = dr.Input + dr.Output + dr.CacheWrite + dr.CacheRead
			r.Daily = append(r.Daily, dr)
			r.Summary.Requests += dr.Requests
			r.Summary.Input += dr.Input
			r.Summary.Output += dr.Output
			r.Summary.CacheWrite += dr.CacheWrite
			r.Summary.CacheRead += dr.CacheRead
			r.Summary.Total += dr.Total
			r.Summary.Weighted += dr.Weighted
			r.Days = append(r.Days, dr.Date)
			return nil
		}); err != nil {
		return nil, fmt.Errorf("collect daily: %w", err)
	}
	r.Summary.DaysWithData = int64(len(r.Daily))

	const userSQL = `SELECT d.user_key, COALESCE(MAX(u.name), ''),
		SUM(d.requests), SUM(d.input_tokens), SUM(d.output_tokens),
		SUM(d.cache_creation), SUM(d.cache_read), SUM(d.weighted_tokens),
		COUNT(DISTINCT d.date), MAX(d.date)
		FROM usage_daily d
		LEFT JOIN users u ON u.profile = d.profile AND u.user_key = d.user_key
		WHERE d.profile = ? AND d.date >= ? AND d.date <= ?
		GROUP BY d.user_key ORDER BY SUM(d.weighted_tokens) DESC, d.user_key`
	if err := eachRow(ctx, sqlDB, d, userSQL, []any{p.Suffix, p.From, p.To}, func(rows *sql.Rows) error {
		var u UserRow
		if err := rows.Scan(&u.Key, &u.Name, &u.Requests, &u.Input, &u.Output, &u.CacheWrite, &u.CacheRead, &u.Weighted, &u.ActiveDays, &u.LastDay); err != nil {
			return err
		}
		u.Total = u.Input + u.Output + u.CacheWrite + u.CacheRead
		r.Users = append(r.Users, u)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("collect users: %w", err)
	}
	r.Summary.ActiveUsers = int64(len(r.Users))

	const modelSQL = `SELECT model, SUM(requests), SUM(input_tokens), SUM(output_tokens),
		SUM(cache_creation), SUM(cache_read), SUM(weighted_tokens)
		FROM usage_daily_model WHERE profile = ? AND date >= ? AND date <= ?
		GROUP BY model ORDER BY SUM(weighted_tokens) DESC, model`
	if err := eachRow(ctx, sqlDB, d, modelSQL, []any{p.Suffix, p.From, p.To}, func(rows *sql.Rows) error {
		var m ModelRow
		if err := rows.Scan(&m.Model, &m.Requests, &m.Input, &m.Output, &m.CacheWrite, &m.CacheRead, &m.Weighted); err != nil {
			return err
		}
		m.Total = m.Input + m.Output + m.CacheWrite + m.CacheRead
		r.Models = append(r.Models, m)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("collect models: %w", err)
	}

	const matrixSQL = `SELECT date, user_key, SUM(requests), SUM(input_tokens + output_tokens + cache_creation + cache_read)
		FROM usage_daily WHERE profile = ? AND date >= ? AND date <= ?
		GROUP BY date, user_key`
	if err := eachRow(ctx, sqlDB, d, matrixSQL, []any{p.Suffix, p.From, p.To}, func(rows *sql.Rows) error {
		var date, key string
		var cell MatrixCell
		if err := rows.Scan(&date, &key, &cell.Requests, &cell.Total); err != nil {
			return err
		}
		if r.Matrix[key] == nil {
			r.Matrix[key] = map[string]MatrixCell{}
		}
		r.Matrix[key][date] = cell
		return nil
	}); err != nil {
		return nil, fmt.Errorf("collect matrix: %w", err)
	}

	r.ModelAnalysis = AnalyzeModelConsumption(r)
	return r, nil
}

// AnalyzeModelConsumption attributes weighted consumption to models.
func AnalyzeModelConsumption(r *Report) ModelAnalysis {
	planWeighted := r.Summary.Weighted
	out := ModelAnalysis{PlanWeighted: planWeighted, PlanRequests: r.Summary.Requests}
	var modelWeighted int64
	sorted := append([]ModelRow(nil), r.Models...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Weighted > sorted[j].Weighted })
	var cum float64
	for i, m := range sorted {
		row := AnalysisRow{Model: m.Model, Requests: m.Requests, Weighted: m.Weighted, Raw: m.Total}
		if planWeighted > 0 {
			row.BillShare = float64(m.Weighted) / float64(planWeighted)
		}
		cum += row.BillShare
		if cum > 1 {
			cum = 1
		}
		c := roundTo(cum, 4)
		row.CumShare = &c
		if m.Total > 0 {
			eff := roundTo(float64(m.Weighted)/float64(m.Total), 4)
			row.EffRate = &eff
		}
		modelWeighted += m.Weighted
		out.Rows = append(out.Rows, row)
		if i == 0 {
			top := out.Rows[0]
			out.TopModel = &top
		}
		if i == 1 {
			out.Top2Share = roundTo(out.Rows[0].BillShare+out.Rows[1].BillShare, 4)
		}
	}
	if len(out.Rows) == 1 {
		out.Top2Share = out.Rows[0].BillShare
	}
	if planWeighted > 0 {
		out.Attribution = roundTo(float64(modelWeighted)/float64(planWeighted), 4)
		if out.Attribution > 1 {
			out.Attribution = 1
		}
	}
	return out
}

// eachRow runs a query and invokes fn for every row.
func eachRow(ctx context.Context, sqlDB *sql.DB, d *db.Dialect, query string, args []any, fn func(*sql.Rows) error) error {
	rows, err := sqlDB.QueryContext(ctx, d.Rebind(query), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// --- period helpers ---------------------------------------------------------

// AddDays shifts a Beijing date string by n days.
func AddDays(date string, n int) string {
	t, err := biztime.ParseDate(date)
	if err != nil {
		return date
	}
	return biztime.Date(t.AddDate(0, 0, n))
}

// WeekStartOf returns the Monday of the week containing date.
func WeekStartOf(date string) string {
	t, err := biztime.ParseDate(date)
	if err != nil {
		return date
	}
	return biztime.Date(biztime.WeekStart(t))
}

// MonthEnd returns the last day of the month containing month ("YYYY-MM").
func MonthEnd(month string) string {
	t, err := time.ParseInLocation("2006-01", month, biztime.Location)
	if err != nil {
		return month
	}
	return biztime.Date(biztime.NextMonthStart(t).AddDate(0, 0, -1))
}

// ResolvePeriod expands a month/week selector into inclusive date bounds.
// month: value is "YYYY-MM" (empty = current month); week: value is the
// Monday date ("YYYY-MM-DD", empty = current week).
func ResolvePeriod(period, value string, now time.Time) (from, to string, err error) {
	switch period {
	case "month":
		month := strings.TrimSpace(value)
		if month == "" {
			month = biztime.Date(now)[:7]
		}
		if _, perr := time.ParseInLocation("2006-01", month, biztime.Location); perr != nil {
			return "", "", fmt.Errorf("周期格式不合法:month 传 YYYY-MM")
		}
		return month + "-01", MonthEnd(month), nil
	case "week":
		week := strings.TrimSpace(value)
		if week == "" {
			week = WeekStartOf(biztime.Date(now))
		}
		t, perr := biztime.ParseDate(week)
		if perr != nil {
			return "", "", fmt.Errorf("周期格式不合法:week 传周一日期 YYYY-MM-DD")
		}
		ws := biztime.Date(biztime.WeekStart(t))
		if ws != week {
			return "", "", fmt.Errorf("周期格式不合法:week 必须传周一日期")
		}
		return ws, AddDays(ws, 6), nil
	default:
		return "", "", fmt.Errorf("period 只支持 month / week")
	}
}

// Periods is the list of exportable periods for one plan.
type Periods struct {
	Months  []string      `json:"months"`
	Weeks   []WeekPeriod  `json:"weeks"`
	Current CurrentPeriod `json:"current"`
}

// WeekPeriod is one exportable week.
type WeekPeriod struct {
	Start string `json:"start"`
	End   string `json:"end"`
	Label string `json:"label"`
}

// CurrentPeriod is the currently open month/week.
type CurrentPeriod struct {
	Month string `json:"month"`
	Week  string `json:"week"`
}

// ListPeriods enumerates exportable periods from a plan's earliest data day.
// Months are capped at 60 and weeks at 104, newest first.
func ListPeriods(ctx context.Context, sqlDB *sql.DB, d *db.Dialect, suffix string, now time.Time) (Periods, error) {
	today := biztime.Date(now)
	var min sql.NullString
	q := `SELECT MIN(date) FROM usage_daily WHERE profile = ?`
	if err := sqlDB.QueryRowContext(ctx, d.Rebind(q), suffix).Scan(&min); err != nil && err != sql.ErrNoRows {
		return Periods{}, err
	}
	first := today
	if min.Valid && min.String != "" {
		first = min.String
	}
	out := Periods{Current: CurrentPeriod{Month: today[:7], Week: WeekStartOf(today)}}
	firstMonth := first[:7]
	ym := today[:7]
	for i := 0; i < 60; i++ {
		out.Months = append(out.Months, ym)
		if ym <= firstMonth {
			break
		}
		t, err := time.ParseInLocation("2006-01", ym, biztime.Location)
		if err != nil {
			break
		}
		ym = biztime.Date(t.AddDate(0, -1, 0))[:7]
	}
	curWeek := WeekStartOf(today)
	firstWeek := WeekStartOf(first)
	ws := curWeek
	for i := 0; i < 104; i++ {
		we := AddDays(ws, 6)
		out.Weeks = append(out.Weeks, WeekPeriod{Start: ws, End: we, Label: ws + " ~ " + we[5:]})
		if ws <= firstWeek {
			break
		}
		ws = AddDays(ws, -7)
	}
	return out, nil
}

// --- formatting helpers -----------------------------------------------------

func roundTo(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}

func fmtCn(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	parts = append([]string{s}, parts...)
	out := strings.Join(parts, ",")
	if neg {
		out = "-" + out
	}
	return out
}

// pct1 renders a 0..1 ratio as a one-decimal percentage.
func pct1(v float64) string { return strconv.FormatFloat(v*100, 'f', 1, 64) + "%" }

// rate2 renders a multiplier with two decimals.
func rate2(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }

// MaskKey masks a virtual key the same way the old UI does.
func MaskKey(key string) string {
	if len(key) <= 8 {
		if key == "" {
			return "-"
		}
		return key[:1] + "****"
	}
	return key[:8] + "****"
}

// Esc escapes text for HTML.
func Esc(s string) string { return html.EscapeString(s) }
