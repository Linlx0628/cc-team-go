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
	"cc-team-go/internal/quota"
	"cc-team-go/internal/store"
)

// CheckCandidate implements gateway.Policy. The pool daily token quota is a
// shared allowance: a rejection fails over so another profile (or pool) may
// still serve the request. The per-profile points cap is a hard profile choice
// when the client pinned a suffix, and failover-eligible only on the default
// entry, matching the legacy loop.
func (e *Engine) CheckCandidate(rc *gateway.RequestContext, cand *gateway.Candidate) *gateway.Reject {
	if rc == nil || cand == nil || cand.Profile == nil || e.st == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if rej := e.checkPoolQuota(ctx, rc, cand.Profile); rej != nil {
		return rej
	}
	return e.checkProfilePoints(ctx, rc, cand.Profile)
}

// checkPoolQuota reproduces checkTokenQuota from the legacy server.
func (e *Engine) checkPoolQuota(ctx context.Context, rc *gateway.RequestContext, p *config.Profile) *gateway.Reject {
	cfg := e.config()
	now := e.nowTime()
	today := biztime.Date(now)
	poolName, pool := e.resolvePool(p, cfg)
	members := poolSuffixes(cfg, poolName)
	if len(members) == 0 {
		if sfx := profileSuffixName(p, rc.Suffix); sfx != "" {
			members = []string{sfx}
		}
	}
	pointsMode := e.PointsMode(rc.UserKey)
	userQuota := int64(0)
	if !pointsMode {
		userQuota = userPoolQuota(pool, rc.UserKey)
	}
	baseLimit := userQuota
	if baseLimit <= 0 {
		baseLimit = poolQuota(pool)
	}
	// Unlimited pools skip the DB read entirely (the legacy code returned the
	// "无限制" allowance before touching usage rows too).
	if baseLimit <= 0 {
		return nil
	}
	usage, err := e.st.PoolUsage(ctx, today, rc.UserKey, members)
	if err != nil {
		e.log.Warn("policy: pool usage", "err", err)
		return nil
	}
	op, ok, err := e.st.GetQuotaDailyOps(ctx, poolName, rc.UserKey, today)
	if err != nil {
		e.log.Warn("policy: quota daily ops", "err", err)
	}
	baseline := int64(0)
	bonus := int64(0)
	if ok {
		baseline = op.ResetBaseline
		if op.Bonus > 0 {
			bonus = op.Bonus
		}
	}
	used := quota.Used(usage.Used, baseline)
	limit := baseLimit + bonus
	if used < limit {
		return nil
	}
	model := rc.ResolvedModel
	if model == "" {
		model = rc.Model
	}
	rate, _ := quota.Rate(p, model, now, nil)
	dayRatio := 1.0
	if usage.Used > 0 {
		dayRatio = float64(usage.Raw) / float64(usage.Used)
	}
	rawUsed := int64(math.Max(0, math.Round(float64(usage.Raw)-float64(baseline)*dayRatio)))
	discounted := int64(0)
	if rawUsed > used {
		discounted = rawUsed - used
	}
	source := "额度池配额"
	if pointsMode {
		source = "点数模式·团队池护栏"
	} else if userQuota > 0 {
		source = "个人配额"
	}
	detail := &gateway.QuotaDetail{
		Used:       used,
		Limit:      limit,
		Remaining:  quota.Remaining(limit, used),
		Source:     source,
		RawUsed:    rawUsed,
		Discounted: discounted,
		Rate:       rate,
	}
	msg := quotaExceededMessage(detail, poolLabel(pool, poolName), members, pointsMode, rc.UserKey)
	return &gateway.Reject{
		Kind:     "quota",
		Status:   429,
		Code:     "quota_exceeded",
		Message:  msg,
		Quota:    detail,
		Failover: true,
	}
}

// checkProfilePoints reproduces checkProfilePointLimit: only points members
// are gated, and the cap reads usage_daily.billing_weighted_tokens (the column
// the old server summed), keyed by the profile suffix plus member.
func (e *Engine) checkProfilePoints(ctx context.Context, rc *gateway.RequestContext, p *config.Profile) *gateway.Reject {
	if !e.PointsMode(rc.UserKey) {
		return nil
	}
	cfg := e.config()
	name := p.Name
	if name == "" {
		name = p.Suffix
	}
	limits, ok := cfg.ProfilePointLimits[name]
	if !ok || limits == nil {
		return nil
	}
	totalCap := normalizeCap(limits.Total)
	userCap := normalizeCap(limits.Users[rc.UserKey])
	if !totalCap.Enabled && !userCap.Enabled {
		return nil
	}
	now := e.nowTime()
	today := biztime.Date(now)
	dbProfile := profileSuffixName(p, rc.Suffix)
	var totalU, userU *pointsUsage
	if totalCap.Enabled {
		from := capWindowStart(totalCap, now)
		row, err := e.st.BillingRange(ctx, store.BillingFilter{Profile: dbProfile, From: from, To: today})
		if err != nil {
			e.log.Warn("policy: profile billing range", "err", err)
		} else {
			pu := computePointsUsage(capBudget(totalCap), row.Used, today, now)
			pu.Requests = row.Requests
			totalU = &pu
		}
	}
	if userCap.Enabled {
		from := capWindowStart(userCap, now)
		row, err := e.st.BillingRange(ctx, store.BillingFilter{Profile: dbProfile, UserKey: rc.UserKey, From: from, To: today})
		if err != nil {
			e.log.Warn("policy: user profile billing range", "err", err)
		} else {
			pu := computePointsUsage(capBudget(userCap), row.Used, today, now)
			pu.Requests = row.Requests
			userU = &pu
		}
	}
	blocking := ""
	var hit *pointsUsage
	hitCap := totalCap
	if userU != nil && userU.Exhausted {
		blocking = "user"
		hit = userU
		hitCap = userCap
	} else if totalU != nil && totalU.Exhausted {
		blocking = "total"
		hit = totalU
	}
	if blocking == "" || hit == nil {
		return nil
	}
	reset := startOfDay(hit.NextPeriodStart, now)
	retryAfter := hit.RetryAfterSeconds
	if retryAfter <= 0 && !reset.IsZero() {
		retryAfter = secondsUntil(reset, now)
	}
	if retryAfter <= 0 {
		retryAfter = 60
	}
	return &gateway.Reject{
		Kind:        "profile_points",
		Status:      429,
		Code:        "profile_points_exceeded",
		Message:     profilePointsExceededMessage(name, blocking, totalU, userU, ""),
		RetryAfter:  retryAfter,
		PointsReset: reset,
		Points: &gateway.PointsDetail{
			Profile:     name,
			Scope:       blocking,
			Used:        int64(hit.UsedPoints),
			Limit:       int64(hitCap.Points),
			Remaining:   int64(hit.RemainingPoints),
			Period:      hit.Period,
			PeriodStart: hit.PeriodStart,
			PeriodEnd:   hit.PeriodEnd,
		},
		Failover: rc.Suffix == "",
	}
}

// normalizeCap mirrors lib/points.mjs normalizeProfilePointLimit: cap is only
// enabled when explicitly enabled with a positive points amount.
func normalizeCap(c *config.PointCap) config.PointCap {
	if c == nil {
		return config.PointCap{Period: periodMonth}
	}
	out := *c
	if out.Points < 0 {
		out.Points = 0
	}
	if out.Points > 10_000_000 {
		out.Points = 10_000_000
	}
	if !validPeriod(out.Period) {
		out.Period = periodMonth
	}
	out.Enabled = out.Enabled && out.Points > 0
	out.StartsAt = strings.TrimSpace(out.StartsAt)
	if out.StartsAt != "" {
		if _, err := biztime.ParseDate(out.StartsAt); err != nil {
			out.StartsAt = ""
		}
	}
	return out
}

func capBudget(c config.PointCap) config.PointBudget {
	return config.PointBudget{Enabled: c.Enabled, BudgetPoints: int64(c.Points), Period: c.Period, StartsAt: c.StartsAt}
}

func capWindowStart(c config.PointCap, now time.Time) string {
	start, _ := biztime.PeriodBounds(c.Period, now)
	ws := biztime.Date(start)
	if c.StartsAt != "" && c.StartsAt > ws {
		ws = c.StartsAt
	}
	return ws
}

func poolLabel(pool *config.QuotaPool, name string) string {
	if pool != nil && strings.TrimSpace(pool.Label) != "" {
		return strings.TrimSpace(pool.Label)
	}
	return name
}

// quotaExceededMessage mirrors lib/quota.mjs quotaExceededMessage.
func quotaExceededMessage(q *gateway.QuotaDetail, poolLabel string, poolProfiles []string, pointsMode bool, userKey string) string {
	if q == nil {
		return "今日配额已用尽。"
	}
	skew := q.RawUsed - q.Used
	weighted := skew != 0 || q.Rate != 1
	poolNote := ""
	if len(poolProfiles) > 1 && poolLabel != "" {
		poolNote = fmt.Sprintf("（额度池「%s」，%d 个方案共用）", poolLabel, len(poolProfiles))
	}
	var lines []string
	if weighted {
		lines = append(lines, fmt.Sprintf("今日配额已用尽：%s / %s（计权）%s", fmtInt(q.Used), fmtInt(q.Limit), poolNote))
	} else {
		lines = append(lines, fmt.Sprintf("今日Token额度已用完。已用: %s, 限额: %s。%s", fmtInt(q.Used), fmtInt(q.Limit), poolNote))
	}
	if skew != 0 {
		if skew > 0 {
			lines = append(lines, fmt.Sprintf("实际 token %s，已抵扣 %s", fmtInt(q.RawUsed), fmtInt(skew)))
		} else {
			lines = append(lines, fmt.Sprintf("实际 token %s，已加收 %s", fmtInt(q.RawUsed), fmtInt(-skew)))
		}
	}
	_ = pointsMode
	_ = userKey
	lines = append(lines, "额度将于北京时间次日凌晨重置。")
	return strings.Join(lines, "\n")
}

// profilePointsExceededMessage mirrors lib/points.mjs.
func profilePointsExceededMessage(profileName, blocking string, total, user *pointsUsage, usageURL string) string {
	hit := user
	scope := "你在这个方案的点数上限"
	if blocking == "total" {
		hit = total
		scope = "本方案总点数上限"
	}
	label := "日"
	if hit != nil {
		label = periodLabel(hit.Period)
	}
	lines := []string{}
	if hit != nil {
		lines = append(lines, fmt.Sprintf("方案「%s」的%s已用尽（本%s）：%s / %s 点。",
			profileName, scope, label, fmtFloat(hit.UsedPoints), fmtInt(hit.BudgetPoints)))
		lines = append(lines, fmt.Sprintf("本周期 %s ~ %s，将于北京时间 %s 00:00 恢复。",
			hit.PeriodStart, hit.PeriodEnd, hit.NextPeriodStart))
	}
	if blocking != "total" && total != nil && total.Enabled && total.Exhausted {
		lines = append(lines, fmt.Sprintf("（本方案总上限也已用尽：%s / %s 点）", fmtFloat(total.UsedPoints), fmtInt(total.BudgetPoints)))
	}
	if usageURL != "" {
		lines = append(lines, "查看我的用量: "+usageURL)
	}
	return strings.Join(lines, "\n")
}
