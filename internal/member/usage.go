package member

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
	"cc-team-go/internal/store"
)

// memberSections is the whitelist accepted by GET /api/my-usage?section=.
// Anything else is a 400 (the frontend only ever asks for these names).
var memberSections = map[string]bool{
	"overview":    true,
	"points":      true,
	"rates":       true,
	"analysis":    true,
	"requests":    true,
	"sessions":    true,
	"leaderboard": true,
	"review":      true,
	"notify":      true,
	"agent":       true,
}

// handleMyUsage dispatches one usage section for the authenticated member.
func (s *Server) handleMyUsage(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	if m == nil {
		writeError(w, http.StatusUnauthorized, "member_unauthorized", memberAuthError)
		return
	}
	cfg := s.cfg.Current()
	q := r.URL.Query()
	section := strings.TrimSpace(q.Get("section"))
	if section == "" {
		section = "overview"
	}
	if !memberSections[section] {
		writeError(w, http.StatusBadRequest, "unknown_section", "未知的 section: "+section)
		return
	}
	protocol := strings.TrimSpace(q.Get("protocol"))
	if protocol != "" && protocol != "anthropic" && protocol != "responses" {
		writeError(w, http.StatusBadRequest, "invalid_protocol", "protocol 只能是 anthropic 或 responses")
		return
	}
	profiles, errMsg, status := s.selectUsageProfiles(cfg, m, q.Get("profile"), protocol)
	if status != 0 {
		writeError(w, status, "profile_forbidden", errMsg)
		return
	}
	start, end, ok := parseRange(q.Get("start"), q.Get("end"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_range", "日期格式应为 YYYY-MM-DD")
		return
	}
	// The personal requests UI sends a single ?date=; accept it as a one-day
	// range when explicit start/end are absent.
	if day := strings.TrimSpace(q.Get("date")); day != "" && q.Get("start") == "" && q.Get("end") == "" {
		if _, err := biztime.ParseDate(day); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_range", "日期格式应为 YYYY-MM-DD")
			return
		}
		start, end = day, day
	}
	payload := map[string]any{
		"username":     m.Name,
		"section":      section,
		"profiles":     profileNames(profiles),
		"protocolView": nil,
		"usageRange":   map[string]string{"start": start, "end": end},
	}
	if protocol != "" {
		payload["protocolView"] = protocol
	}
	if q.Get("profile") != "" && q.Get("profile") != "all" {
		payload["profile"] = profiles[0].Suffix
		payload["profileSuffix"] = profiles[0].Suffix
		payload["profileName"] = profiles[0].Name
	}

	ctx := r.Context()
	switch section {
	case "overview":
		s.buildOverview(ctx, payload, cfg, m, profiles, start, end, q.Get("heatmap") != "0")
	case "analysis":
		s.buildAnalysis(ctx, payload, cfg, m, profiles, start, end)
	case "points":
		v, err := s.pointsPayload(ctx, cfg, m)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "读取点数预算失败")
			return
		}
		payload["pointsSection"] = v
	case "rates":
		payload["rates"] = s.ratesPayload(cfg, profiles)
	case "requests":
		limit, beforeID := parsePageParams(q)
		s.requestsPayload(ctx, payload, cfg, m, profiles, start, end, limit, beforeID)
	case "sessions":
		if q.Get("start") == "" && q.Get("end") == "" {
			start = addDays(todayDate(), -6)
			end = todayDate()
			payload["usageRange"] = map[string]string{"start": start, "end": end}
		}
		s.sessionsPayload(ctx, payload, cfg, m, profiles, start, end, 100)
	case "leaderboard":
		dim := strings.TrimSpace(q.Get("dimension"))
		if dim == "" {
			dim = "requests"
		}
		win := strings.TrimSpace(q.Get("window"))
		if win == "" {
			win = "week"
		}
		s.leaderboardPayload(ctx, payload, cfg, m, dim, win)
	case "review":
		payload["review"] = s.reviewSection(ctx, cfg, m)
	case "notify":
		payload["notify"] = s.notifyPrefsPayload(ctx, cfg, m)
	case "agent":
		payload["agent"] = map[string]any{
			"available": false,
			"reason":    "产出画像依赖产出事件表迁移，当前版本暂未开放",
		}
	}
	// Legacy attached the 30-day point statistics to every section while points
	// mode was enabled; the points page and the analysis page both read it.
	if pointsMode(cfg, m.Key) {
		payload["pointStats"] = s.memberPointStats(ctx, cfg, m, profiles, todayDate())
	}
	for k, v := range s.compatExtras(ctx, cfg, m) {
		payload[k] = v
	}
	writeJSON(w, http.StatusOK, payload)
}

// selectUsageProfiles resolves the ?profile= selector.
func (s *Server) selectUsageProfiles(cfg *config.Config, m *memberSession, profileParam, protocol string) ([]*config.Profile, string, int) {
	profileParam = strings.TrimSpace(profileParam)
	if profileParam == "" || profileParam == "all" {
		profiles := s.profilesFor(cfg, m, protocol)
		if len(profiles) == 0 {
			return nil, "User is not allowed to view any profile.", http.StatusForbidden
		}
		return profiles, "", 0
	}
	for _, p := range s.profilesFor(cfg, m, "") {
		if p.Suffix == profileParam || p.Name == profileParam {
			if protocol != "" && string(p.Protocol) != protocol {
				return nil, "方案协议不匹配: " + profileParam, http.StatusForbidden
			}
			return []*config.Profile{p}, "", 0
		}
	}
	return nil, "User is not allowed to view profile \"" + profileParam + "\"", http.StatusForbidden
}

func parseRange(start, end string) (string, string, bool) {
	start, end = strings.TrimSpace(start), strings.TrimSpace(end)
	if start == "" && end == "" {
		t := todayDate()
		return t, t, true
	}
	if start == "" {
		start = todayDate()
	}
	if end == "" {
		end = todayDate()
	}
	for _, d := range []string{start, end} {
		if _, err := biztime.ParseDate(d); err != nil {
			return "", "", false
		}
	}
	if start > end {
		start, end = end, start
	}
	return start, end, true
}

func parsePageParams(q map[string][]string) (limit int, beforeID int64) {
	limit = 30
	if v := firstParam(q, "limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n < 1 {
				n = 1
			}
			if n > 100 {
				n = 100
			}
			limit = n
		}
	}
	if v := firstParam(q, "beforeId"); v != "" {
		beforeID, _ = strconv.ParseInt(v, 10, 64)
	}
	return limit, beforeID
}

func firstParam(q map[string][]string, key string) string {
	if vs := q[key]; len(vs) > 0 {
		return vs[0]
	}
	return ""
}

// --- overview -------------------------------------------------------------

func (s *Server) buildOverview(ctx context.Context, payload map[string]any, cfg *config.Config, m *memberSession, profiles []*config.Profile, start, end string, includeHeatmap bool) {
	usage, err := s.st.PersonalUsage(ctx, store.PersonalUsageQuery{
		UserKey:  m.Key,
		Profiles: suffixesOf(profiles),
		From:     start,
		To:       end,
	})
	if err != nil {
		s.log.Warn("personal usage", "error", err)
		payload["error"] = "读取用量数据失败"
		return
	}
	qs, err := s.quotaView(ctx, cfg, m, profiles)
	if err != nil {
		s.log.Warn("quota view", "error", err)
	}
	cacheRead, cacheWrite := int64(0), int64(0)
	for _, d := range usage.Trend {
		cacheRead += d.CacheRead
		cacheWrite += d.CacheWrite
	}
	cacheBase := float64(usage.Today.Input + usage.Today.Output + cacheRead + cacheWrite)
	if cacheBase <= 0 && len(usage.Trend) > 0 {
		for _, d := range usage.Trend {
			cacheBase += float64(d.Input + d.Output + d.CacheRead + d.CacheWrite)
		}
	}
	hitRate := 0.0
	if cacheBase > 0 {
		hitRate = round2(float64(cacheRead) / cacheBase * 100)
	}
	payload["range"] = map[string]string{"start": start, "end": end}
	payload["today"] = usage.Today
	payload["trend"] = usage.Trend
	payload["models"] = usage.Models
	payload["clients"] = usage.Clients
	payload["hourly"] = usage.Hourly
	payload["cache"] = map[string]any{"cacheRead": cacheRead, "cacheWrite": cacheWrite, "hitRate": hitRate}
	payload["quota"] = qs
	payload["trendRange"] = map[string]string{"start": start, "end": end}
	// The overview chart is labelled "最近 30 天每日总 Token", but the KPI/cache
	// numbers above intentionally follow the selected range (default: today only).
	// When the range is a single day the trend would collapse to one bar, so
	// widen just the chart series to the 30 days ending on that day.
	if start == end {
		if day, err := biztime.ParseDate(start); err == nil {
			trendStart := biztime.Date(day.AddDate(0, 0, -29))
			if wide, err := s.st.PersonalUsage(ctx, store.PersonalUsageQuery{
				UserKey:  m.Key,
				Profiles: suffixesOf(profiles),
				From:     trendStart,
				To:       end,
			}); err != nil {
				s.log.Warn("personal usage trend", "error", err)
			} else {
				payload["trend"] = wide.Trend
				payload["trendRange"] = map[string]string{"start": trendStart, "end": end}
			}
		}
	}
	if notices := s.quotaNotices(ctx, cfg, m, qs); len(notices) > 0 {
		payload["quotaNotice"] = notices
	}
	if includeHeatmap {
		payload["heatmap"] = s.buildHeatmap(ctx, m, profiles)
	}
}

// quotaNotices derives the legacy #qNotice banners from the quota snapshot:
// temporary add-on, weighted conversion, admin reset and (in points mode) an
// exhausted budget or a nearly-exhausted team pool.
func (s *Server) quotaNotices(ctx context.Context, cfg *config.Config, m *memberSession, qs quotaSnapshot) []map[string]any {
	notices := make([]map[string]any, 0, 4)
	if pointsMode(cfg, m.Key) {
		if budget := pointBudgetFor(cfg, m.Key); budget != nil {
			period := pointPeriod(cfg, budget)
			startDate, endDate := pointWindow(period)
			totals, err := s.st.SumPointUsage(ctx, m.Key, period, startDate, endDate)
			if err == nil {
				baseline := int64(0)
				if ops, ok, err := s.st.GetPointPeriodOps(ctx, m.Key, startDate); err == nil && ok {
					baseline = ops.ResetBaselineWeighted
				}
				usedWeighted := maxInt64(0, totals.BillingWeightedTokens-baseline)
				usedPoints := round2(points.FromBilling(usedWeighted))
				grantPoints := int64(0)
				if grants, err := s.st.ListPointGrants(ctx, store.PointGrantFilter{UserKey: m.Key, ActiveAt: isoMillis(time.Now())}); err == nil {
					for _, g := range grants {
						grantPoints += g.Points
					}
				}
				budgetPoints := budget.BudgetPoints + grantPoints
				if budgetPoints > 0 && usedPoints >= float64(budgetPoints) {
					notices = append(notices, map[string]any{
						"kind":  "points_exhausted",
						"tone":  "bad",
						"title": "本期点数已用完",
						"text": "本期已用 " + fmtPoints(usedPoints) + " 点，预算 " + fmtPoints(float64(budgetPoints)) +
							" 点，已超出 " + fmtPoints(usedPoints-float64(budgetPoints)) + " 点。点数模式下请联系管理员调整预算，或改用倍率更低的模型。",
					})
				}
				if qs.Limit > 0 && qs.Pct >= 80 {
					notices = append(notices, map[string]any{
						"kind":  "pool_guardrail",
						"tone":  "warn",
						"title": "团队池护栏接近上限",
						"text": "团队池本期已用 " + fmtTokens(qs.Used) + " / " + fmtTokens(qs.Limit) +
							"，剩余 " + fmtTokens(qs.Remaining) + "。个人点数仍按预算扣减，但池耗尽后将无法发起请求。",
					})
				}
			}
		}
	}
	if qs.Limit > 0 && qs.Bonus > 0 {
		text := "为你追加 +" + fmtTokens(qs.Bonus) + " 临时额度，今日总额度 " + fmtTokens(qs.Limit) +
			"（基础 " + fmtTokens(qs.Limit-qs.Bonus) + " + 临时 " + fmtTokens(qs.Bonus) + "）。临时额度明日零点自动恢复为基础额度，无需任何操作。"
		notices = append(notices, map[string]any{
			"kind":  "bonus",
			"tone":  "accent",
			"title": "今日临时加量已生效",
			"text":  text,
		})
	}
	if qs.RawUsed > 0 && qs.Used != qs.RawUsed {
		delta := qs.RawUsed - qs.Used
		verb := "已为你减免 " + fmtTokens(delta) + " 额度"
		if delta < 0 {
			verb = "已为你加收 " + fmtTokens(-delta) + " 额度"
		}
		cacheRead := ""
		if qs.CacheRead > 0 {
			cacheRead = "，其中缓存命中 " + fmtTokens(qs.CacheRead)
		}
		notices = append(notices, map[string]any{
			"kind":  "weighted",
			"tone":  "plain",
			"title": "计权折算生效",
			"text": "今日实际使用 " + fmtTokens(qs.RawUsed) + " tokens（输入+输出）" + cacheRead +
				"，计入配额 " + fmtTokens(qs.Used) + "，" + verb + "。",
		})
	}
	if qs.ResetApplied {
		notices = append(notices, map[string]any{
			"kind":  "reset",
			"tone":  "accent",
			"title": "今日用量已被管理员重置",
			"text":  "配额已恢复满额，可立即继续使用。下方「今日用量」等统计数字仍为今日实际消耗（统计报表保留），配额判定已从重置时刻重新计算。",
		})
	}
	return notices
}

func (s *Server) buildHeatmap(ctx context.Context, m *memberSession, profiles []*config.Profile) map[string]any {
	end := todayDate()
	begin := addDays(end, -370)
	usage, err := s.st.PersonalUsage(ctx, store.PersonalUsageQuery{
		UserKey:  m.Key,
		Profiles: suffixesOf(profiles),
		From:     begin,
		To:       end,
	})
	if err != nil {
		return map[string]any{
			"startDate": begin,
			"endDate":   end,
			"days":      []any{},
			"summary":   map[string]any{"activeDays": 0, "totalTokens": int64(0), "longestStreak": 0},
		}
	}
	// Every date in the window is emitted, including zeros: the frontend lays
	// cells out by date, so dropping empty days shifted the whole grid.
	days := make([]map[string]any, 0, len(usage.Trend))
	activeDays := 0
	totalTokens := int64(0)
	streak, longest := 0, 0
	maxDay := int64(0)
	maxDate := ""
	for _, d := range usage.Trend {
		days = append(days, map[string]any{"date": d.Date, "total": d.Total, "requests": d.Requests})
		if d.Total > 0 {
			activeDays++
			streak++
			if streak > longest {
				longest = streak
			}
		} else {
			streak = 0
		}
		totalTokens += d.Total
		if d.Total > maxDay {
			maxDay = d.Total
			maxDate = d.Date
		}
	}
	var peakDay any
	if maxDate != "" && maxDay > 0 {
		peakDay = map[string]any{"date": maxDate, "total": maxDay}
	}
	summary := map[string]any{
		"activeDays":    activeDays,
		"totalTokens":   totalTokens,
		"longestStreak": longest,
	}
	if peakDay != nil {
		summary["maxDay"] = peakDay
	}
	return map[string]any{"startDate": begin, "endDate": end, "days": days, "summary": summary}
}

// --- analysis -------------------------------------------------------------

func (s *Server) buildAnalysis(ctx context.Context, payload map[string]any, cfg *config.Config, m *memberSession, profiles []*config.Profile, start, end string) {
	usage, err := s.st.PersonalUsage(ctx, store.PersonalUsageQuery{
		UserKey:  m.Key,
		Profiles: suffixesOf(profiles),
		From:     start,
		To:       end,
	})
	if err != nil {
		payload["error"] = "读取用量数据失败"
		return
	}
	startDate, _ := biztime.ParseDate(start)
	_ = startDate
	pointsTotals, err := s.st.SumPointUsage(ctx, m.Key, "day", start, end)
	if err != nil {
		pointsTotals = store.PointUsageTotals{}
	}
	payload["range"] = map[string]string{"start": start, "end": end}
	payload["today"] = usage.Today
	payload["trend"] = usage.Trend
	payload["models"] = usage.Models
	payload["clients"] = usage.Clients
	payload["hourly"] = usage.Hourly
	payload["pointStats"] = map[string]any{
		"points":                round2(points.FromBilling(pointsTotals.BillingWeightedTokens)),
		"billingWeightedTokens": pointsTotals.BillingWeightedTokens,
		"requests":              pointsTotals.Requests,
	}
	payload["profileStats"] = s.analysisProfileStats(ctx, m, profiles, start, end, usage.Today.Date)
	payload["modelRows"] = s.analysisModelRows(ctx, cfg, m, profiles, start, end)
}

// --- points ---------------------------------------------------------------

func (s *Server) pointsPayload(ctx context.Context, cfg *config.Config, m *memberSession) (map[string]any, error) {
	budget := pointBudgetFor(cfg, m.Key)
	enabled := budget != nil && budget.Enabled
	period := pointPeriod(cfg, budget)
	startDate, endDate := pointWindow(period)

	var budgetPoints int64
	billingFactor := 1.0
	startsAt, note := "", ""
	if budget != nil {
		budgetPoints = budget.BudgetPoints
		if budget.BillingFactor > 0 {
			billingFactor = budget.BillingFactor
		}
		startsAt, note = budget.StartsAt, budget.Note
	}
	totals, err := s.st.SumPointUsage(ctx, m.Key, period, startDate, endDate)
	if err != nil {
		return nil, err
	}
	baseline := int64(0)
	if ops, ok, err := s.st.GetPointPeriodOps(ctx, m.Key, startDate); err == nil && ok {
		baseline = ops.ResetBaselineWeighted
	}
	usedWeighted := maxInt64(0, totals.BillingWeightedTokens-baseline)
	grants, err := s.st.ListPointGrants(ctx, store.PointGrantFilter{UserKey: m.Key, ActiveAt: isoMillis(time.Now())})
	if err != nil {
		grants = nil
	}
	var grantPoints int64
	for _, g := range grants {
		grantPoints += g.Points
	}
	usedPoints := round2(points.FromBilling(usedWeighted))
	totalPoints := float64(budgetPoints + grantPoints)
	remaining := round2(totalPoints - usedPoints)
	// Burn-down projection: average daily spend since the period opened.
	today := todayDate()
	elapsedDays := daysBetween(startDate, today) + 1
	if elapsedDays < 1 {
		elapsedDays = 1
	}
	avgDailyPoints := round2(usedPoints / float64(elapsedDays))
	var projectedExhaust any
	if avgDailyPoints > 0 && remaining > 0 {
		daysLeft := int(math.Ceil(remaining / avgDailyPoints))
		if daysLeft <= 3650 {
			projectedExhaust = addDays(today, daysLeft)
		}
	}

	checkin, err := s.checkinStatus(ctx, cfg, m)
	if err != nil {
		checkin = map[string]any{"error": err.Error()}
	}
	return map[string]any{
		"enabled": enabled,
		"budget": map[string]any{
			"points":        budgetPoints,
			"period":        period,
			"startsAt":      startsAt,
			"note":          note,
			"billingFactor": billingFactor,
		},
		"period":                map[string]string{"start": startDate, "end": endDate},
		"usedPoints":            usedPoints,
		"usedWeightedTokens":    usedWeighted,
		"budgetPoints":          budgetPoints,
		"grantPoints":           grantPoints,
		"totalPoints":           totalPoints,
		"remainingPoints":       remaining,
		"resetBaselineWeighted": baseline,
		"avgDailyPoints":        avgDailyPoints,
		"periodElapsedDays":     elapsedDays,
		"projectedExhaustDate":  projectedExhaust,
		"checkin":               checkin,
		"grants":                grants,
		"selfSelect":            enabled && cfg.PointSettings.AllowSelfSelect,
		"settings": map[string]any{
			"allowSelfSelect":  cfg.PointSettings.AllowSelfSelect,
			"defaultPeriod":    cfg.PointSettings.DefaultPeriod,
			"cacheReadFactor":  cfg.PointSettings.CacheReadFactor,
			"cacheWriteFactor": cfg.PointSettings.CacheWriteFactor,
			"unit":             points.Unit,
		},
	}, nil
}

// --- rates ----------------------------------------------------------------

func (s *Server) ratesPayload(cfg *config.Config, profiles []*config.Profile) []map[string]any {
	now := time.Now()
	out := make([]map[string]any, 0, len(profiles))
	for _, p := range profiles {
		models := map[string]bool{}
		for _, name := range p.AllowedModels {
			models[name] = true
		}
		for _, name := range p.ModelAliases {
			models[name] = true
		}
		for _, name := range p.PeakModelAliases {
			models[name] = true
		}
		for name := range p.ModelQuotaRates {
			models[name] = true
		}
		for name := range p.PointModelRates {
			models[name] = true
		}
		names := make([]string, 0, len(models))
		for name := range models {
			names = append(names, name)
		}
		sort.Strings(names)
		rows := make([]map[string]any, 0, len(names))
		for _, model := range names {
			qr, qpeak := quota.Rate(p, model, now, nil)
			pr, ppeak := points.Rate(p, model, now, nil)
			pointPeak, pointOffPeak := points.PeakOffPeak(p, model)
			rows = append(rows, map[string]any{
				"model":            model,
				"quotaRate":        qr,
				"quotaPeak":        qpeak,
				"pointRate":        pr,
				"pointPeak":        ppeak,
				"pointPeakRate":    pointPeak,
				"pointOffPeakRate": pointOffPeak,
				"contextWindow":    p.ModelContextWindows[model],
				"multimodal":       p.ModelMultimodal[model],
			})
		}
		out = append(out, map[string]any{
			"name":                p.Name,
			"suffix":              p.Suffix,
			"protocol":            string(p.Protocol),
			"isDefault":           p.IsDefault,
			"billingType":         p.BillingType,
			"quotaPool":           p.QuotaPool,
			"quotaPoolLabel":      poolLabel(cfg, p.QuotaPool),
			"pointsEligible":      p.PointsEligible,
			"inPeak":              quota.IsPeak(p.PeakHours, now),
			"peakQuotaRate":       p.PeakQuotaRate,
			"offPeakQuotaRate":    p.OffPeakQuotaRate,
			"cacheReadQuotaRate":  p.CacheReadQuotaRate,
			"pointPeakRate":       p.PointPeakRate,
			"pointOffPeakRate":    p.PointOffPeakRate,
			"pointsBillingFactor": p.PointsBillingFactor,
			"peakHours":           p.PeakHours,
			"models":              rows,
		})
	}
	return out
}

// --- requests -------------------------------------------------------------

func (s *Server) requestsPayload(ctx context.Context, payload map[string]any, cfg *config.Config, m *memberSession, profiles []*config.Profile, start, end string, limit int, beforeID int64) {
	suffixes := suffixesOf(profiles)
	rows, err := s.listRequestLogs(ctx, m.Key, suffixes, start, end, beforeID, limit)
	if err != nil {
		payload["error"] = "读取请求明细失败"
		return
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	var nextBeforeID any
	if hasMore && len(rows) > 0 {
		nextBeforeID = rows[len(rows)-1].ID
	}
	total, err := s.countRequestLogs(ctx, m.Key, suffixes, start, end)
	if err != nil {
		total = 0
	}
	billing, _, inputTotal, outputTotal, err := s.requestLogTotals(ctx, m.Key, suffixes, start, end)
	if err != nil {
		billing, inputTotal, outputTotal = 0, 0, 0
	}
	// Resolve profile display names once.
	names := map[string]string{}
	for _, p := range profiles {
		names[p.Suffix] = p.Name
	}
	items := make([]pointRequestRow, 0, len(rows))
	for _, row := range rows {
		if n, ok := names[row.Profile]; ok {
			row.ProfileName = n
		}
		if row.ProfileName == "" {
			row.ProfileName = row.Profile
		}
		items = append(items, row)
	}
	billingMode := "quota"
	if pointsMode(cfg, m.Key) {
		billingMode = "points"
	}
	payload["requests"] = map[string]any{
		"enabled":      true,
		"billingMode":  billingMode,
		"items":        items,
		"hasMore":      hasMore,
		"total":        total,
		"nextBeforeId": nextBeforeID,
		"summary": map[string]any{
			"points":                round2(points.FromBilling(billing)),
			"billingWeightedTokens": billing,
			"requests":              total,
			"inputTokens":           inputTotal,
			"outputTokens":          outputTotal,
		},
		"range":         map[string]string{"start": start, "end": end},
		"retentionDays": 90,
	}
}

// handleMyUsageRequests serves the dedicated cursor-paginated endpoint.
func (s *Server) handleMyUsageRequests(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	q := r.URL.Query()
	protocol := strings.TrimSpace(q.Get("protocol"))
	if protocol != "" && protocol != "anthropic" && protocol != "responses" {
		writeError(w, http.StatusBadRequest, "invalid_protocol", "protocol 只能是 anthropic 或 responses")
		return
	}
	profiles, errMsg, status := s.selectUsageProfiles(cfg, m, q.Get("profile"), protocol)
	if status != 0 {
		writeError(w, status, "profile_forbidden", errMsg)
		return
	}
	start, end, ok := parseRange(q.Get("start"), q.Get("end"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_range", "日期格式应为 YYYY-MM-DD")
		return
	}
	if day := strings.TrimSpace(q.Get("date")); day != "" && q.Get("start") == "" && q.Get("end") == "" {
		if _, err := biztime.ParseDate(day); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_range", "日期格式应为 YYYY-MM-DD")
			return
		}
		start, end = day, day
	}
	limit, beforeID := parsePageParams(q)
	payload := map[string]any{}
	s.requestsPayload(r.Context(), payload, cfg, m, profiles, start, end, limit, beforeID)
	resp, _ := payload["requests"].(map[string]any)
	if resp == nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取请求明细失败")
		return
	}
	resp["range"] = map[string]string{"start": start, "end": end}
	writeJSON(w, http.StatusOK, resp)
}

// --- sessions -------------------------------------------------------------

func (s *Server) sessionsPayload(ctx context.Context, payload map[string]any, cfg *config.Config, m *memberSession, profiles []*config.Profile, start, end string, limit int) {
	rows, err := s.usageSessions(ctx, m.Key, suffixesOf(profiles), start, end, limit)
	if err != nil {
		payload["error"] = "读取会话数据失败"
		return
	}
	if rows == nil {
		rows = []sessionRow{}
	}
	var requests, tokens int64
	for _, r := range rows {
		requests += r.Requests
		tokens += r.Tokens
	}
	names := map[string]string{}
	// Map every configured profile (not just the accessible ones): session rows
	// are no longer filtered by profile, so a row may carry a suffix the member
	// is not currently mapped to and would otherwise render without a name.
	for _, p := range cfg.Profiles {
		if p != nil {
			names[p.Suffix] = p.Name
		}
	}
	for i := range rows {
		if n, ok := names[rows[i].Profile]; ok {
			rows[i].ProfileName = n
		}
	}
	payload["range"] = map[string]string{"start": start, "end": end}
	payload["summary"] = map[string]any{"sessions": len(rows), "requests": requests, "tokens": tokens}
	payload["rows"] = rows
	payload["note"] = "会话数据来自 usage_session 聚合；项目维度随产出事件迁移后补齐"
}

// --- leaderboard ----------------------------------------------------------

func (s *Server) leaderboardPayload(ctx context.Context, payload map[string]any, cfg *config.Config, m *memberSession, dimension, window string) {
	switch dimension {
	case "requests", "tokens", "cacheRate", "output":
	default:
		writeErrorPayload(payload, "dimension 只能是 requests/tokens/cacheRate/output")
		return
	}
	start, end := leaderboardWindow(window)
	rows, err := s.leaderboardRows(ctx, cfg, m.Key, start, end, dimension)
	if err != nil {
		writeErrorPayload(payload, "读取排行榜失败")
		return
	}
	// Legacy thresholds: at least 50 requests for rate-style dimensions.
	if dimension == "cacheRate" {
		filtered := rows[:0]
		for _, r := range rows {
			if r.Requests >= 50 {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
		for i := range rows {
			rows[i].Rank = i + 1
		}
	}
	payload["leaderboard"] = map[string]any{
		"dimension": dimension,
		"window":    window,
		"start":     start,
		"end":       end,
		"rows":      rows,
		"sample":    map[string]any{"minRequests": 50},
		"note":      "按使用量聚合；达标门槛 50 次请求（比率类维度）",
	}
}

func leaderboardWindow(window string) (string, string) {
	today := todayDate()
	switch window {
	case "today":
		return today, today
	case "30d":
		return addDays(today, -29), today
	default: // week
		return addDays(today, -6), today
	}
}

func writeErrorPayload(payload map[string]any, msg string) { payload["error"] = msg }
