package policy

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/gateway"
	"cc-team-go/internal/points"
)

// pointsUsage is the legacy computePointsUsage payload (lib/points.mjs).
type pointsUsage struct {
	Enabled               bool
	Period                string
	PeriodStart           string
	PeriodEnd             string
	NextPeriodStart       string
	StartsAt              string
	WindowStart           string
	BudgetPoints          int64
	LimitWeighted         int64
	UsedWeighted          int64
	UsedPoints            float64
	UsedPointsExact       float64
	RemainingWeighted     int64
	RemainingPoints       float64
	RemainingPointsExact  float64
	OverPoints            float64
	OverPointsExact       float64
	Pct                   *float64
	Exhausted             bool
	Allowed               bool
	RetryAfterSeconds     int
	BonusPoints           int64
	CheckinPoints         int64
	TempPoints            int64
	ResetBaselineWeighted int64
	Requests              int64
}

func validPeriod(p string) bool {
	return p == periodDay || p == periodWeek || p == periodMonth
}

// pointBudget returns the member's budget with legacy defaults applied: a
// missing (or invalid) period follows pointSettings.defaultPeriod.
func (e *Engine) pointBudget(userKey string) config.PointBudget {
	cfg := e.config()
	var b config.PointBudget
	if raw, ok := cfg.PointBudgets[userKey]; ok && raw != nil {
		b = *raw
	}
	if !validPeriod(b.Period) {
		p := cfg.PointSettings.DefaultPeriod
		if !validPeriod(p) {
			p = periodMonth
		}
		b.Period = p
	}
	b.StartsAt = strings.TrimSpace(b.StartsAt)
	return b
}

// computePointsUsage mirrors lib/points.mjs computePointsUsage: the budget
// window is anchored on the Beijing business date, and a startsAt in the
// future (or inside this period) narrows the window without deleting history.
func computePointsUsage(budget config.PointBudget, usedWeighted int64, today string, now time.Time) pointsUsage {
	if !validPeriod(budget.Period) {
		budget.Period = periodMonth
	}
	anchor := now
	if today != "" {
		if t, err := biztime.ParseDate(today); err == nil {
			anchor = t
		}
	}
	start, end := biztime.PeriodBounds(budget.Period, anchor)
	periodStart := biztime.Date(start)
	periodEnd := biztime.Date(end.AddDate(0, 0, -1))
	nextStart := biztime.Date(end)
	windowStart := periodStart
	if budget.StartsAt != "" && budget.StartsAt > windowStart {
		windowStart = budget.StartsAt
	}
	limitWeighted := int64(0)
	if budget.Enabled {
		limitWeighted = points.ToBilling(budget.BudgetPoints)
	}
	used := usedWeighted
	if today != "" && today < windowStart {
		used = 0
	}
	if used < 0 {
		used = 0
	}
	usedPoints := points.FromBilling(used)
	remainingWeighted := int64(0)
	remainingPoints := 0.0
	remainingPointsExact := 0.0
	if budget.Enabled {
		if limitWeighted > used {
			remainingWeighted = limitWeighted - used
		}
		if float64(budget.BudgetPoints) > usedPoints {
			remainingPoints = float64(budget.BudgetPoints) - usedPoints
		}
		remainingPointsExact = roundTo(math.Max(float64(budget.BudgetPoints)-usedPoints, 0), 2)
	} else {
		remainingPoints = math.Inf(1)
		remainingPointsExact = math.Inf(1)
	}
	overPoints := 0.0
	overPointsExact := 0.0
	if used > limitWeighted {
		overPoints = points.FromBilling(used - limitWeighted)
		overPointsExact = roundTo(overPoints, 2)
	}
	var pct *float64
	if budget.Enabled {
		v := 0.0
		if limitWeighted > 0 {
			v = roundTo(float64(used)/float64(limitWeighted)*100, 1)
		} else if used > 0 {
			v = 100
		}
		pct = &v
	}
	exhausted := budget.Enabled && used >= limitWeighted
	allowed := !budget.Enabled || used < limitWeighted
	return pointsUsage{
		Enabled:              budget.Enabled,
		Period:               budget.Period,
		PeriodStart:          periodStart,
		PeriodEnd:            periodEnd,
		NextPeriodStart:      nextStart,
		StartsAt:             budget.StartsAt,
		WindowStart:          windowStart,
		BudgetPoints:         budget.BudgetPoints,
		LimitWeighted:        limitWeighted,
		UsedWeighted:         used,
		UsedPoints:           math.Floor(usedPoints),
		UsedPointsExact:      roundTo(usedPoints, 2),
		RemainingWeighted:    remainingWeighted,
		RemainingPoints:      remainingPoints,
		RemainingPointsExact: remainingPointsExact,
		OverPoints:           overPoints,
		OverPointsExact:      overPointsExact,
		Pct:                  pct,
		Exhausted:            exhausted,
		Allowed:              allowed,
		RetryAfterSeconds:    secondsUntil(end, now),
	}
}

// pointsBudgetUsage reads the live usage for a member and folds check-in and
// grant bonuses into the effective budget.
func (e *Engine) pointsBudgetUsage(ctx context.Context, userKey string) pointsUsage {
	budget := e.pointBudget(userKey)
	today := biztime.Date(e.nowTime())
	pu := computePointsUsage(budget, 0, today, e.nowTime())
	if !budget.Enabled || e.st == nil {
		return pu
	}
	windowStart := pu.WindowStart
	agg, err := e.st.SumPointUsage(ctx, userKey, "day", windowStart, today)
	if err != nil {
		e.log.Warn("policy: sum point usage", "err", err)
		return pu
	}
	op, ok, err := e.st.GetPointPeriodOps(ctx, userKey, windowStart)
	if err != nil {
		e.log.Warn("policy: point period op", "err", err)
	}
	baseline := int64(0)
	if ok && op.ResetBaselineWeighted > 0 {
		baseline = op.ResetBaselineWeighted
	}
	used := agg.BillingWeightedTokens - baseline
	if used < 0 {
		used = 0
	}
	checkin, _, err := e.st.SumPointCheckInPoints(ctx, userKey, windowStart, today)
	if err != nil {
		e.log.Warn("policy: sum point checkins", "err", err)
		checkin = 0
	}
	temp, err := e.st.SumActivePointGrants(ctx, userKey, today)
	if err != nil {
		e.log.Warn("policy: sum point grants", "err", err)
		temp = 0
	}
	if checkin < 0 {
		checkin = 0
	}
	if temp < 0 {
		temp = 0
	}
	bonus := checkin + temp
	effective := budget
	effective.BudgetPoints += bonus
	out := computePointsUsage(effective, used, today, e.nowTime())
	out.BonusPoints = bonus
	out.CheckinPoints = checkin
	out.TempPoints = temp
	out.ResetBaselineWeighted = baseline
	out.Requests = agg.Requests
	return out
}

// Preflight implements gateway.Policy: the member level points budget is a
// per-request gate that never fails over to another profile.
func (e *Engine) Preflight(rc *gateway.RequestContext) *gateway.Reject {
	if rc == nil || rc.UserKey == "" || !e.PointsMode(rc.UserKey) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pu := e.pointsBudgetUsage(ctx, rc.UserKey)
	if !pu.Enabled || pu.Allowed {
		return nil
	}
	reset := startOfDay(pu.NextPeriodStart, e.nowTime())
	retryAfter := pu.RetryAfterSeconds
	if retryAfter <= 0 && !reset.IsZero() {
		retryAfter = secondsUntil(reset, e.nowTime())
	}
	if retryAfter <= 0 {
		retryAfter = 60
	}
	return &gateway.Reject{
		Kind:        "points",
		Status:      429,
		Code:        "points_exceeded",
		Message:     pointsExceededMessage(pu, ""),
		RetryAfter:  retryAfter,
		PointsReset: reset,
		Points: &gateway.PointsDetail{
			Scope:       "budget",
			Used:        int64(pu.UsedPoints),
			Limit:       pu.BudgetPoints,
			Remaining:   int64(pu.RemainingPoints),
			Period:      pu.Period,
			PeriodStart: pu.PeriodStart,
			PeriodEnd:   pu.PeriodEnd,
		},
	}
}

func pointsExceededMessage(p pointsUsage, usageURL string) string {
	label := periodLabel(p.Period)
	lines := []string{
		fmt.Sprintf("本%s点数预算已用尽：已用 %s 点 / 预算 %d 点（计权 token %s / %s，1 点 = %d 计权 token）",
			label, fmtFloat(p.UsedPoints), p.BudgetPoints, fmtInt(p.UsedWeighted), fmtInt(p.LimitWeighted), points.Unit),
	}
	if p.OverPoints > 0 {
		lines = append(lines, fmt.Sprintf("已超出 %s 点。", fmtFloat(p.OverPoints)))
	}
	from := ""
	if p.StartsAt != "" {
		from = fmt.Sprintf("（预算自 %s 起算）", p.StartsAt)
	}
	lines = append(lines, fmt.Sprintf("本周期 %s ~ %s%s", p.PeriodStart, p.PeriodEnd, from))
	lines = append(lines, fmt.Sprintf("点数将于北京时间 %s 00:00 恢复（下一周期）。", p.NextPeriodStart))
	if usageURL != "" {
		lines = append(lines, "查看我的用量与点数明细: "+usageURL)
	}
	return strings.Join(lines, "\n")
}

func startOfDay(date string, now time.Time) time.Time {
	if date == "" {
		return time.Time{}
	}
	t, err := biztime.ParseDate(date)
	if err != nil {
		return time.Time{}
	}
	return t
}
