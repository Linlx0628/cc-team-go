package member

import (
	"context"
	"net/http"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
	"cc-team-go/internal/store"
)

// This file ports the member reward / governance endpoints:
//
//	GET  /api/checkin/status      daily check-in status
//	POST /api/checkin             claim today's bonus (quota-pool or points mode)
//	GET  /api/quota-request       quota-request status (alias of the legacy status view)
//	POST /api/quota-request       submit an add-quota request
//	GET  /api/quota-requests      my request history (?mine=1)
//	GET/POST /api/my-preferred-profile
//	GET  /api/my-activity
//	GET  /api/production/me

// --- check-in -------------------------------------------------------------

// handleCheckinStatus returns the current status without mutating anything.
func (s *Server) handleCheckinStatus(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	status, err := s.checkinStatus(r.Context(), cfg, m)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取签到状态失败")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

// handleCheckin performs the daily check-in.
//
// Both modes keep the legacy behaviour: the random amount is drawn once and
// written atomically with the uniqueness check, so a retry can never double
// credit. Quota-pool mode adds the amount to every pool the member can reach
// (the same draw, not a fresh draw per pool).
func (s *Server) handleCheckin(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	ctx := r.Context()
	cfg := s.cfg.Current()
	profiles := s.profilesFor(cfg, m, "")
	if len(profiles) == 0 {
		writeActionError(w, http.StatusForbidden, "member_no_profile", "该虚拟Key未分配任何可用方案")
		return
	}
	if !cfg.CheckIn.Enabled {
		writeActionError(w, http.StatusBadRequest, "checkin_disabled", "签到功能未开启")
		return
	}
	today := todayDate()

	if pointsMode(cfg, m.Key) {
		budget := pointBudgetFor(cfg, m.Key)
		minP, maxP := cfg.CheckIn.PointMinPoints, cfg.CheckIn.PointMaxPoints
		if minP < 0 {
			minP = 0
		}
		if maxP < minP {
			maxP = minP
		}
		amount := randBetween(int64(minP), int64(maxP))
		ok, err := s.st.CreatePointCheckIn(ctx, store.PointCheckIn{
			UserKey:               m.Key,
			Date:                  today,
			Points:                amount,
			BillingWeightedTokens: amount * points.Unit,
			CreatedAt:             isoMillis(time.Now()),
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "签到失败，请稍后重试")
			return
		}
		if !ok {
			writeActionError(w, http.StatusBadRequest, "already_checked_in", "今日已签到，明天再来吧")
			return
		}
		if budget == nil {
			// The caller was in points mode at auth time; a concurrent config
			// change can only leave the row in place, which is the safe side.
			s.log.Warn("checkin written without point budget", "key", m.Key)
		}
		s.audit(ctx, r, m, "member.checkin", m.Key, "points="+intToString(amount))
		status, _ := s.checkinStatus(ctx, cfg, m)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"mode":            "points",
			"amount":          amount,
			"billingWeighted": amount * points.Unit,
			"status":          status,
		})
		return
	}

	minT, maxT := cfg.CheckIn.MinTokens, cfg.CheckIn.MaxTokens
	if minT < 0 {
		minT = 0
	}
	if maxT < minT {
		maxT = minT
	}
	amount := randBetween(int64(minT), int64(maxT))
	pools := memberPools(cfg, profiles)
	ok, err := s.st.CreateCheckIn(ctx, store.CheckIn{
		UserKey:   m.Key,
		Date:      today,
		Amount:    amount,
		Pools:     jsonStrings(pools),
		CreatedAt: isoMillis(time.Now()),
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "签到失败，请稍后重试")
		return
	}
	if !ok {
		writeActionError(w, http.StatusBadRequest, "already_checked_in", "今日已签到，明天再来吧")
		return
	}
	// Apply the same draw to every reachable pool. The daily-ops row is an
	// accumulator, so an existing bonus (manual grant) is preserved.
	for _, pool := range pools {
		op, found, err := s.st.GetQuotaDailyOps(ctx, pool, m.Key, today)
		if err != nil {
			s.log.Warn("read quota daily ops", "pool", pool, "error", err)
			continue
		}
		if !found {
			op = store.QuotaDailyOps{Pool: pool, UserKey: m.Key, Date: today}
		}
		op.Bonus += amount
		op.UpdatedAt = isoMillis(time.Now())
		if err := s.st.UpsertQuotaDailyOps(ctx, []store.QuotaDailyOps{op}); err != nil {
			s.log.Warn("upsert quota daily ops", "pool", pool, "error", err)
		}
	}
	labels := make([]string, 0, len(pools))
	for _, p := range pools {
		labels = append(labels, poolLabel(cfg, p))
	}
	s.audit(ctx, r, m, "member.checkin", m.Key, "tokens="+intToString(amount))
	status, _ := s.checkinStatus(ctx, cfg, m)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"mode":   "quota",
		"amount": amount,
		"pools":  labels,
		"status": status,
	})
}

// checkinStatus builds the shared status payload (also embedded in points).
func (s *Server) checkinStatus(ctx context.Context, cfg *config.Config, m *memberSession) (map[string]any, error) {
	today := todayDate()
	if pointsMode(cfg, m.Key) {
		minP, maxP := cfg.CheckIn.PointMinPoints, cfg.CheckIn.PointMaxPoints
		if minP < 0 {
			minP = 0
		}
		if maxP < minP {
			maxP = minP
		}
		count, totalPoints, _, _ := s.pointCheckinTotals(ctx, m.Key)
		dates, _ := s.checkinDates(ctx, "point_check_ins", m.Key)
		var todayPoints int64
		if row, ok, err := s.st.GetPointCheckIn(ctx, m.Key, today); err == nil && ok {
			todayPoints = row.Points
		}
		checked := todayPoints > 0 || containsDate(dates, today)
		return map[string]any{
			"available":      cfg.CheckIn.Enabled && !checked,
			"enabled":        cfg.CheckIn.Enabled,
			"mode":           "points",
			"checkedInToday": checked,
			"todayPoints":    todayPoints,
			"streak":         streakFrom(dates, today),
			"totalCheckIns":  count,
			"totalPoints":    totalPoints,
			"minPoints":      minP,
			"maxPoints":      maxP,
		}, nil
	}
	minT, maxT := cfg.CheckIn.MinTokens, cfg.CheckIn.MaxTokens
	if minT < 0 {
		minT = 0
	}
	if maxT < minT {
		maxT = minT
	}
	count, totalTokens, _ := s.poolCheckinTotals(ctx, m.Key)
	dates, _ := s.checkinDates(ctx, "check_ins", m.Key)
	var todayAmount int64
	todayPools := []string{}
	if row, ok, err := s.st.GetCheckIn(ctx, m.Key, today); err == nil && ok {
		todayAmount = row.Amount
		todayPools = decodeStrings(row.Pools)
	}
	checked := todayAmount > 0 || containsDate(dates, today)
	return map[string]any{
		"available":      cfg.CheckIn.Enabled && !checked,
		"enabled":        cfg.CheckIn.Enabled,
		"mode":           "quota",
		"checkedInToday": checked,
		"todayAmount":    todayAmount,
		"todayPools":     todayPools,
		"streak":         streakFrom(dates, today),
		"totalCheckIns":  count,
		"totalTokens":    totalTokens,
		"minTokens":      minT,
		"maxTokens":      maxT,
	}, nil
}

// streakFrom counts consecutive Beijing dates ending today (or yesterday when
// today's check-in has not happened yet).
func streakFrom(dates []string, today string) int {
	if len(dates) == 0 {
		return 0
	}
	set := make(map[string]bool, len(dates))
	for _, d := range dates {
		set[d] = true
	}
	cursor := today
	if !set[cursor] {
		cursor = addDays(today, -1)
	}
	streak := 0
	for streak < 4000 && set[cursor] {
		streak++
		cursor = addDays(cursor, -1)
	}
	return streak
}

func containsDate(dates []string, date string) bool {
	for _, d := range dates {
		if d == date {
			return true
		}
	}
	return false
}

// --- quota requests -------------------------------------------------------

type poolOption struct {
	Name    string `json:"name"`
	Label   string `json:"label"`
	Limited bool   `json:"limited"`
}

func (s *Server) quotaRequestStatus(ctx context.Context, cfg *config.Config, m *memberSession) (map[string]any, error) {
	profiles := s.profilesFor(cfg, m, "")
	pools := memberPools(cfg, profiles)
	opts := make([]poolOption, 0, len(pools))
	for _, p := range pools {
		opts = append(opts, poolOption{Name: p, Label: poolLabel(cfg, p), Limited: poolLimited(cfg, p, m.Key)})
	}
	today := todayDate()
	todayCount, err := s.countQuotaRequestsSince(ctx, m.Key, dayStartISO(today), "")
	if err != nil {
		return nil, err
	}
	weekStart := weekStartISO(time.Now())
	handled, err := s.countHandledQuotaRequests(ctx, m.Key, weekStart)
	if err != nil {
		return nil, err
	}
	recent, err := s.ownQuotaRequests(ctx, m.Key, 20)
	if err != nil {
		return nil, err
	}
	limit := cfg.QuotaRequest.WeeklyLimit
	remaining := int64(limit) - handled
	if remaining < 0 {
		remaining = 0
	}
	enabled := cfg.QuotaRequest.Enabled && !pointsMode(cfg, m.Key)
	return map[string]any{
		"available":       enabled && todayCount == 0 && remaining > 0,
		"enabled":         enabled,
		"pointsMode":      pointsMode(cfg, m.Key),
		"weeklyLimit":     limit,
		"handledThisWeek": handled,
		"remaining":       remaining,
		"todaySubmitted":  todayCount > 0,
		"pools":           opts,
		"myRecent":        recent,
	}, nil
}

// countHandledQuotaRequests counts requests that an admin has processed this
// week. Legacy semantics: any status other than pending/cancelled counts.
func (s *Server) countHandledQuotaRequests(ctx context.Context, userKey, sinceISO string) (int64, error) {
	q := `SELECT COUNT(*) FROM quota_requests
		WHERE user_key = ? AND COALESCE(handled_at,'') >= ?
		AND status NOT IN ('pending','cancelled','canceled')`
	var n int64
	err := s.st.DB.QueryRowContext(ctx, s.rebind(q), userKey, sinceISO).Scan(&n)
	return n, err
}

func (s *Server) handleQuotaRequestGet(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	status, err := s.quotaRequestStatus(r.Context(), cfg, m)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取加量申请状态失败")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleQuotaRequestPost(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	ctx := r.Context()
	if pointsMode(cfg, m.Key) {
		writeActionError(w, http.StatusConflict, "quota_request_unavailable_points",
			"点数模式下加量申请不适用；点数预算由管理员调整，本期额度请联系管理员")
		return
	}
	if !cfg.QuotaRequest.Enabled {
		writeActionError(w, http.StatusBadRequest, "quota_request_disabled", "加量申请功能未开启")
		return
	}
	var body struct {
		Reason string `json:"reason"`
		Pool   string `json:"pool"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeActionError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" {
		writeActionError(w, http.StatusBadRequest, "reason_required", "请填写申请理由")
		return
	}
	if len([]rune(reason)) > 200 {
		writeActionError(w, http.StatusBadRequest, "reason_too_long", "申请理由不能超过 200 字")
		return
	}
	today := todayDate()
	todayCount, err := s.countQuotaRequestsSince(ctx, m.Key, dayStartISO(today), "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取申请记录失败")
		return
	}
	if todayCount > 0 {
		writeActionError(w, http.StatusBadRequest, "already_requested", "今天已经提交过申请了，每天限 1 次，明天再来")
		return
	}
	profiles := s.profilesFor(cfg, m, "")
	allowed := false
	for _, p := range memberPools(cfg, profiles) {
		if p == body.Pool {
			allowed = true
			break
		}
	}
	if body.Pool == "" || !allowed {
		writeActionError(w, http.StatusBadRequest, "invalid_pool", "请选择你要申请加量的额度池")
		return
	}
	if !poolLimited(cfg, body.Pool, m.Key) {
		writeActionError(w, http.StatusBadRequest, "pool_unlimited",
			"额度池「"+poolLabel(cfg, body.Pool)+"」当前不限量，无需申请加量")
		return
	}
	weekStart := weekStartISO(time.Now())
	handled, err := s.countHandledQuotaRequests(ctx, m.Key, weekStart)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取申请记录失败")
		return
	}
	if limit := cfg.QuotaRequest.WeeklyLimit; limit > 0 && handled >= int64(limit) {
		writeActionError(w, http.StatusTooManyRequests, "weekly_limit_reached",
			"本周已有 "+intToString(handled)+" 次申请被处理，达到每周上限 "+intToString(int64(limit))+" 次，下周一刷新")
		return
	}
	id, err := s.st.CreateQuotaRequest(ctx, store.QuotaRequest{
		UserKey:   m.Key,
		Username:  m.Name,
		Reason:    reason,
		Status:    "pending",
		CreatedAt: isoMillis(time.Now()),
		Pool:      body.Pool,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "提交申请失败，请稍后重试")
		return
	}
	s.audit(ctx, r, m, "member.quota_request", intToString(id), "pool="+body.Pool)
	status, _ := s.quotaRequestStatus(ctx, cfg, m)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "status": "pending", "quotaRequest": status})
}

// handleQuotaRequestsGet returns the member's own request history.
func (s *Server) handleQuotaRequestsGet(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	limit := parseIntDefault(r.URL.Query().Get("limit"), 20)
	rows, err := s.ownQuotaRequests(r.Context(), m.Key, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取申请记录失败")
		return
	}
	status, _ := s.quotaRequestStatus(r.Context(), s.cfg.Current(), m)
	writeJSON(w, http.StatusOK, map[string]any{
		"items":        rows,
		"quotaRequest": status,
	})
}

// --- preferred profile ----------------------------------------------------

func (s *Server) handlePreferredProfileGet(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	ctx := r.Context()
	pref, ok, err := s.st.GetMemberPreference(ctx, m.Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取首选方案失败")
		return
	}
	preferred := map[string]string{"anthropic": "", "responses": ""}
	if ok {
		preferred["anthropic"] = pref.PreferredAnthropic
		preferred["responses"] = pref.PreferredResponses
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pointsMode":      pointsMode(cfg, m.Key),
		"allowSelfSelect": cfg.PointSettings.AllowSelfSelect,
		"preferred":       preferred,
		"plans":           s.preferredPlans(cfg, m),
		// auto mirrors the legacy per-protocol "auto" row so the member picker
		// can show the group the gateway would schedule right now.
		"auto": preferredAuto(cfg, time.Now()),
	})
}

func (s *Server) handlePreferredProfilePost(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	ctx := r.Context()
	if !pointsMode(cfg, m.Key) {
		writeActionError(w, http.StatusConflict, "points_disabled", "当前未启用点数预算，无需选择首选方案")
		return
	}
	if !cfg.PointSettings.AllowSelfSelect {
		writeActionError(w, http.StatusForbidden, "self_select_disabled", "管理员已关闭成员自选方案")
		return
	}
	var body struct {
		Protocol string `json:"protocol"`
		Suffix   string `json:"suffix"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeActionError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if body.Protocol != "anthropic" && body.Protocol != "responses" {
		writeActionError(w, http.StatusBadRequest, "invalid_protocol", "protocol 只能是 anthropic 或 responses")
		return
	}
	suffix := strings.TrimSpace(body.Suffix)
	if suffix != "" {
		var target *config.Profile
		for _, p := range s.profilesFor(cfg, m, body.Protocol) {
			if p.Suffix == suffix || p.Name == suffix {
				target = p
				break
			}
		}
		if target == nil {
			writeActionError(w, http.StatusForbidden, "profile_forbidden", "无权使用该方案")
			return
		}
		if !target.PointsEligible {
			writeActionError(w, http.StatusForbidden, "profile_not_points_eligible", "该方案未开放点数计费，不能设为首选")
			return
		}
	}
	pref, ok, err := s.st.GetMemberPreference(ctx, m.Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取首选方案失败")
		return
	}
	if !ok {
		pref = store.MemberPreference{UserKey: m.Key}
	}
	if body.Protocol == "anthropic" {
		pref.PreferredAnthropic = suffix
	} else {
		pref.PreferredResponses = suffix
	}
	pref.UpdatedAt = time.Now().UnixMilli()
	if err := s.st.SetMemberPreference(ctx, pref); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "保存首选方案失败")
		return
	}
	if s.invalidatePref != nil {
		s.invalidatePref(m.Key)
	}
	s.audit(ctx, r, m, "member.preferred_profile", m.Key, body.Protocol+"="+suffix)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"preferred": map[string]string{
			"anthropic": pref.PreferredAnthropic,
			"responses": pref.PreferredResponses,
		},
	})
}

// --- my activity ----------------------------------------------------------

func (s *Server) handleMyActivity(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	profiles := s.profilesFor(cfg, m, "")
	if len(profiles) == 0 {
		writeError(w, http.StatusForbidden, "profile_forbidden", "User is not allowed to view any profile.")
		return
	}
	start, end, ok := parseRange(r.URL.Query().Get("start"), r.URL.Query().Get("end"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_range", "日期格式应为 YYYY-MM-DD")
		return
	}
	rows, err := s.activityRows(r.Context(), m.Key, suffixesOf(profiles), start, end)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取活动数据失败")
		return
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"range": map[string]string{"start": start, "end": end},
		"rows":  rows,
		"note":  "项目维度随产出事件迁移后补齐；当前按方案×客户端聚合",
	})
}

// --- production agent profile --------------------------------------------
// handleProductionMe lives in production.go.

// --- small helpers --------------------------------------------------------

func intToString(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func jsonStrings(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteByte('[')
	for i, s := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('"')
		for _, c := range s {
			switch c {
			case '"', '\\':
				b.WriteByte('\\')
			}
			b.WriteRune(c)
		}
		b.WriteByte('"')
	}
	b.WriteByte(']')
	return b.String()
}

func decodeStrings(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "[]" {
		return []string{}
	}
	raw = strings.TrimPrefix(raw, "[")
	raw = strings.TrimSuffix(raw, "]")
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		p = strings.Trim(p, `"`)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseIntDefault(v string, def int) int {
	if v == "" {
		return def
	}
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return def
		}
		n = n*10 + int(c-'0')
	}
	return n
}

var _ = biztime.Now
var _ = quota.IsPeak
