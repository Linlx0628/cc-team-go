package admin

// misc_routes.go —— admin 第五波只读端点：会话使用情况、明细下钻小时分布、
// 并发监控、团队排行榜、站内信管理。
//
// 这些端点对应旧 Node 服务 server.mjs 中 /api/sessions、/api/user-hours、
// /api/concurrency、/api/leaderboard、/api/notifications* 的实现。旧实现全部在
// 内存里折叠（lib/sessions.mjs、lib/leaderboard.mjs、lib/concurrency.mjs），
// 迁移到 Go 后直接读聚合表：
//   · usage_session            —— 会话维度（保留 90 天）
//   · usage_daily_hourly       —— 半小时粒度（保留 7 天）
//   · usage_daily_model        —— 按模型（保留 400 天）
//   · usage_daily             —— 按方案 / 按人（永久）
//   · concurrency_minute       —— 并发分钟桶（保留 30 天，minute 为 epoch 毫秒）
//   · notifications            —— 站内信草稿 / 发布
//   · notification_reads       —— 已读人数
//
// 口径约定（与旧版一致）：
//   · 日期一律北京日期串（YYYY-MM-DD）；
//   · usage_daily.input_tokens 自 2026-09-18 起不含缓存读，所以
//     「单轮新增」= input_tokens / requests，「缓存率」= cache_read / (cache_read + input)；
//   · 展示用 user key 一律掩码（前 8 位 + ****），下钻参数接受原串或掩码串；
//   · 空数据返回 [] 而不是 null。
//
// 挂载：admin.Register 内加一行 `s.RegisterMisc(mux)`（见 NOTES.md 接线补丁）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

// legacyThresholds 与 lib/sessions.mjs / wiki/metrics-reference.md 保持同一组阈值。
var legacyThresholds = map[string]any{
	"cache_rate_good": 0.9,
	"cache_rate_warn": 0.8,
	"fail_rate_good":  0.1,
	"fail_rate_bad":   0.3,
	"new_input_good":  3000,
	"new_input_bad":   8000,
	// ≤2 轮算碎片会话：开完就弃，缓存还没热就结束。
	"fragment_max_requests": 2,
}

// RegisterMisc mounts the fifth-wave read endpoints. Call it from
// admin.Register after the existing routes.
func (s *Server) RegisterMisc(mux *http.ServeMux) {
	mux.Handle("GET /api/sessions", s.adminRead(s.handleSessions))
	mux.Handle("GET /api/user-hours", s.adminRead(s.handleUserHours))
	mux.Handle("GET /api/concurrency", s.adminRead(s.handleConcurrency))
	mux.Handle("GET /api/leaderboard", s.adminRead(s.handleLeaderboard))
	mux.Handle("GET /api/notifications", s.adminRead(s.handleNotificationsList))

	mux.Handle("POST /api/notifications/create", s.adminWrite(s.handleNotificationCreate))
	mux.Handle("POST /api/notifications/update", s.adminWrite(s.handleNotificationUpdate))
	mux.Handle("POST /api/notifications/publish", s.adminWrite(s.handleNotificationPublish))
	mux.Handle("POST /api/notifications/unpublish", s.adminWrite(s.handleNotificationUnpublish))
	mux.Handle("POST /api/notifications/delete", s.adminWrite(s.handleNotificationDelete))
}

// ───────────────────────────── 公共小工具 ─────────────────────────────

var miscDateRe = statsDateRe

// beijingRange resolves the dashboard range keyword into inclusive Beijing
// dates. Mirrors production.mjs rangeFromTo: today=1 day, 30d=30 days, else 7.
func (s *Server) beijingRange(raw string) (string, string) {
	today := s.today()
	switch strings.TrimSpace(raw) {
	case "today":
		return today, today
	case "30d":
		return miscAddDate(today, -29), today
	case "90d":
		return miscAddDate(today, -89), today
	case "week":
		return biztime.Date(biztime.WeekStart(s.now())), today
	case "month":
		return biztime.Date(biztime.MonthStart(s.now())), today
	case "all":
		return "1970-01-01", today
	default:
		return miscAddDate(today, -6), today
	}
}

// miscAddDate shifts a Beijing date string by days.
func miscAddDate(date string, days int) string {
	t, err := biztime.ParseDate(date)
	if err != nil {
		return date
	}
	return biztime.Date(t.AddDate(0, 0, days))
}

// miscRangeParams honours explicit from/to (also start/end) and otherwise
// falls back to the range keyword.
func (s *Server) miscRangeParams(r *http.Request, defaultRange string) (string, string, bool) {
	q := r.URL.Query()
	from := strings.TrimSpace(q.Get("from"))
	if from == "" {
		from = strings.TrimSpace(q.Get("start"))
	}
	to := strings.TrimSpace(q.Get("to"))
	if to == "" {
		to = strings.TrimSpace(q.Get("end"))
	}
	if from == "" && to == "" {
		from, to = s.beijingRange(q.Get("range"))
		if defaultRange != "" {
			defFrom, defTo := s.beijingRange(defaultRange)
			if strings.TrimSpace(q.Get("range")) == "" {
				from, to = defFrom, defTo
			}
		}
		return from, to, true
	}
	if from == "" {
		from = to
	}
	if to == "" {
		to = from
	}
	if !miscDateRe.MatchString(from) || !miscDateRe.MatchString(to) {
		return "", "", false
	}
	if from > to {
		from, to = to, from
	}
	return from, to, true
}

// miscProfileClause resolves profile/protocol into a SQL fragment on the
// `profile` column. Returns ("", nil, "", true) for the all-profiles view.
func (s *Server) miscProfileClause(cfg *config.Config, r *http.Request) (string, []any, string, bool) {
	profileParam := strings.TrimSpace(r.URL.Query().Get("profile"))
	protocol := strings.TrimSpace(r.URL.Query().Get("protocol"))
	if profileParam != "" && profileParam != "all" {
		p, ok := statsResolveProfile(cfg, profileParam)
		if !ok {
			return "", nil, "", false
		}
		return "profile IN (?)", []any{profileSuffix(p)}, profileSuffix(p), true
	}
	suffixes, _, ok := statsProtocolFilter(cfg, protocol)
	if !ok {
		return "", nil, "", false
	}
	if suffixes == nil {
		return "", nil, "", true
	}
	if len(suffixes) == 0 {
		return "1=0", nil, "all", true
	}
	ph := make([]string, len(suffixes))
	binds := make([]any, len(suffixes))
	for i, sfx := range suffixes {
		ph[i] = "?"
		binds[i] = sfx
	}
	return "profile IN (" + strings.Join(ph, ",") + ")", binds, "all", true
}

// memberKeys returns every known virtual key: global users plus users assigned
// to a profile.
func miscMemberKeys(cfg *config.Config) []string {
	set := map[string]bool{}
	for k := range cfg.Users {
		set[k] = true
	}
	for _, p := range cfg.Profiles {
		for k := range p.Users {
			set[k] = true
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// miscResolveUserKeys expands a raw user key (or masked "xxxxxxxx****" form,
// or a legacy 12-char stub) into the set of keys that can hold usage rows.
func miscResolveUserKeys(cfg *config.Config, raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := []string{raw}
	seen := map[string]bool{raw: true}
	add := func(k string) {
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	keys := miscMemberKeys(cfg)
	if strings.HasSuffix(raw, "****") {
		for _, k := range keys {
			if maskUserKey(k) == raw {
				add(k)
				if len(k) > 12 {
					add(k[:12])
				}
			}
		}
		return out
	}
	if len(raw) >= 8 && len(raw) <= 12 {
		for _, k := range keys {
			if len(k) >= len(raw) && k[:len(raw)] == raw && k != raw {
				add(k)
			}
		}
	}
	return out
}

// miscUserName resolves a display name: config first, then the users table
// snapshot, finally a masked placeholder.
func miscUserName(ctx context.Context, s *Server, cfg *config.Config, key string) string {
	if u, ok := cfg.Users[key]; ok && u != nil && u.Username != "" {
		return u.Username
	}
	var name string
	err := s.db.QueryRowContext(ctx,
		s.d.Rebind(`SELECT name FROM users WHERE user_key = ? ORDER BY profile LIMIT 1`), key).Scan(&name)
	if err == nil && strings.TrimSpace(name) != "" {
		return name
	}
	return "未知(" + maskUserKey(key) + ")"
}

func miscRound(value float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(value*p) / p
}

func miscRatio(num, den int64) any {
	if den <= 0 {
		return nil
	}
	return miscRound(float64(num)/float64(den), 4)
}

func miscInt(v int64) int64 { return v }

// miscQuery is a small helper for read-only queries that always closes rows.
func miscQuery(ctx context.Context, s *Server, query string, binds ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.d.Rebind(query), binds...)
}

// ───────────────────────────── /api/sessions ─────────────────────────────

type sessionItem struct {
	UserKey  string
	UserName string
	Session  string
	Client   any
	Date     string
	First    string
	Last     string
	Days     int64
	Requests int64
	Input    int64
	Output   int64
	CacheW   int64
	CacheR   int64
	Total    int64
	NewInput int64
	NewPer   any
	CacheRt  any
}

func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	ctx := r.Context()
	from, to, ok := s.miscRangeParams(r, "7d")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_range", "from/to must be Beijing dates (YYYY-MM-DD)")
		return
	}
	profileWhere, profileBinds, _, ok := s.miscProfileClause(cfg, r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_profile", "unknown profile suffix or protocol")
		return
	}
	userParam := strings.TrimSpace(r.URL.Query().Get("user"))
	limit := miscLimit(r.URL.Query().Get("limit"), 100, 500)

	where := []string{"date BETWEEN ? AND ?"}
	binds := []any{from, to}
	if profileWhere != "" {
		where = append(where, profileWhere)
		binds = append(binds, profileBinds...)
	}
	if userParam != "" {
		keys := miscResolveUserKeys(cfg, userParam)
		if len(keys) == 0 {
			writeJSON(w, http.StatusOK, s.sessionsPayload(from, to, nil, 0, false, "未找到匹配的用户"))
			return
		}
		ph := make([]string, len(keys))
		for i, k := range keys {
			ph[i] = "?"
			binds = append(binds, k)
		}
		where = append(where, "user_key IN ("+strings.Join(ph, ",")+")")
	}
	// MAX(client) 取会话里出现过的客户端信号（迁移前的旧行可能是 NULL）。
	query := `SELECT user_key, session, MAX(client), MIN(first_seen), MAX(last_seen), COUNT(DISTINCT date),
		COALESCE(SUM(requests),0), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0)
		FROM usage_session WHERE ` + strings.Join(where, " AND ") + `
		GROUP BY user_key, session ORDER BY MAX(last_seen) DESC LIMIT 5001`
	rows, err := miscQuery(ctx, s, query, binds...)
	if err != nil {
		s.log.Error("sessions query", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read sessions")
		return
	}
	defer rows.Close()

	var items []sessionItem
	for rows.Next() {
		var it sessionItem
		var client sql.NullString
		var first, last, lastDate sql.NullString
		if err := rows.Scan(&it.UserKey, &it.Session, &client, &first, &last, &it.Days,
			&it.Requests, &it.Input, &it.Output, &it.CacheW, &it.CacheR); err != nil {
			s.log.Error("sessions scan", "err", err)
			writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read sessions")
			return
		}
		it.First, it.Last = first.String, last.String
		it.Date = lastDate.String
		if it.Last != "" && len(it.Last) >= 10 {
			it.Date = it.Last[:10]
		}
		if client.Valid {
			it.Client = client.String
		}
		it.Total = it.Input + it.Output
		it.NewInput = it.Input
		if it.Requests > 0 {
			it.NewPer = miscRound(float64(it.Input)/float64(it.Requests), 1)
		}
		it.CacheRt = miscRatio(it.CacheR, it.CacheR+it.Input)
		it.UserName = miscUserName(ctx, s, cfg, it.UserKey)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("sessions rows", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read sessions")
		return
	}
	truncated := len(items) > 5000
	if truncated {
		items = items[:5000]
	}
	note := "会话明细来自 usage_session（保留 90 天）；旧数据没有工具失败率时该字段为空。"
	if truncated {
		note += " 结果超过 5000 行，仅返回最近 5000 条。"
	}
	writeJSON(w, http.StatusOK, s.sessionsPayload(from, to, s.sessionsItems(items), limit, truncated, note))
}

// sessionsItems converts structs into the JSON-friendly ordering used by the API.
func (s *Server) sessionsItems(items []sessionItem) []map[string]any {
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"userKey":            maskUserKey(it.UserKey),
			"user_key":           maskUserKey(it.UserKey),
			"userName":           it.UserName,
			"user_name":          it.UserName,
			"session":            it.Session,
			"client":             it.Client,
			"date":               it.Date,
			"firstSeen":          it.First,
			"first_seen":         it.First,
			"lastSeen":           it.Last,
			"last_seen":          it.Last,
			"days":               it.Days,
			"requests":           it.Requests,
			"inputTokens":        it.Input,
			"input_tokens":       it.Input,
			"outputTokens":       it.Output,
			"output_tokens":      it.Output,
			"cacheCreation":      it.CacheW,
			"cache_creation":     it.CacheW,
			"cacheRead":          it.CacheR,
			"cache_read":         it.CacheR,
			"total":              it.Total,
			"newInput":           it.NewInput,
			"newInputPerRequest": it.NewPer,
			"new_input_per_turn": it.NewPer,
			"cacheRate":          it.CacheRt,
			"cache_rate":         it.CacheRt,
			"token_data":         true,
		})
	}
	return out
}

func (s *Server) sessionsPayload(from, to string, items []map[string]any, limit int, truncated bool, note string) map[string]any {
	if items == nil {
		items = []map[string]any{}
	}
	total := len(items)
	shown := total
	if limit > 0 && shown > limit {
		shown = limit
	}
	rows := items
	if shown < total {
		rows = items[:shown]
	}
	users := map[string]bool{}
	var requests, tokens int64
	for _, it := range items {
		if key, ok := it["user_key"].(string); ok {
			users[key] = true
		}
		if v, ok := it["requests"].(int64); ok {
			requests += v
		}
		if v, ok := it["total"].(int64); ok {
			tokens += v
		}
	}
	return map[string]any{
		"from":        from,
		"to":          to,
		"range":       from + "~" + to,
		"items":       rows,
		"rows":        rows,
		"truncated":   truncated || shown < total,
		"limit":       limit,
		"summary":     map[string]any{"users": len(users), "sessions": total, "requests": requests, "tokens": tokens},
		"thresholds":  legacyThresholds,
		"note":        note,
		"generatedAt": s.now().UTC().Format(time.RFC3339Nano),
	}
}

func miscLimit(raw string, def, max int) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		n = def
	}
	if n > max {
		n = max
	}
	return n
}

// ───────────────────────────── /api/user-hours ─────────────────────────────

func (s *Server) handleUserHours(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	ctx := r.Context()
	q := r.URL.Query()
	start := strings.TrimSpace(q.Get("start"))
	if start == "" {
		start = strings.TrimSpace(q.Get("from"))
	}
	end := strings.TrimSpace(q.Get("end"))
	if end == "" {
		end = strings.TrimSpace(q.Get("to"))
	}
	if start == "" {
		start = s.today()
	}
	if end == "" {
		end = start
	}
	if !miscDateRe.MatchString(start) || !miscDateRe.MatchString(end) {
		writeError(w, http.StatusBadRequest, "invalid_range", "start/end must be Beijing dates (YYYY-MM-DD)")
		return
	}
	if start > end {
		start, end = end, start
	}
	granularity := strings.TrimSpace(q.Get("granularity"))
	switch granularity {
	case "", "halfhour", "hour":
		granularity = "halfhour"
	case "model", "plan":
	default:
		writeError(w, http.StatusBadRequest, "bad_granularity", "granularity must be halfhour, model or plan")
		return
	}
	profileWhere, profileBinds, _, ok := s.miscProfileClause(cfg, r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_profile", "unknown profile suffix or protocol")
		return
	}

	resp := map[string]any{
		"start":          start,
		"end":            end,
		"from":           start,
		"to":             end,
		"range":          start + "~" + end,
		"granularity":    granularity,
		"hours":          map[string]any{},
		"rows":           []map[string]any{},
		"models":         []map[string]any{},
		"profiles":       []map[string]any{},
		"retentionStart": miscAddDate(s.today(), -7),
		"myActivity":     false,
		"note":           "小时明细来自 usage_daily_hourly，仅保留 7 天；更早时段按模型/方案口径仍有数据。",
		"generatedAt":    s.now().UTC().Format(time.RFC3339Nano),
	}

	userParam := strings.TrimSpace(q.Get("user"))
	keys := miscResolveUserKeys(cfg, userParam)
	if len(keys) == 0 {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	userWhere := "user_key IN (" + strings.Repeat("?,", len(keys)-1) + "?)"
	userBinds := make([]any, len(keys))
	for i, k := range keys {
		userBinds[i] = k
	}

	baseWhere := "date BETWEEN ? AND ? AND " + userWhere
	baseBinds := append([]any{start, end}, userBinds...)
	if profileWhere != "" {
		baseWhere += " AND " + profileWhere
		baseBinds = append(baseBinds, profileBinds...)
	}

	// 半小时粒度：hours 是 map 供明细弹层直接按小时取用，rows 是同一份数据的数组。
	hours := map[string]any{}
	hrows, err := miscQuery(ctx, s, `SELECT hour, COALESCE(SUM(requests),0), COALESCE(SUM(input_tokens),0),
		COALESCE(SUM(output_tokens),0), COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0)
		FROM usage_daily_hourly WHERE `+baseWhere+` GROUP BY hour ORDER BY hour`, baseBinds...)
	if err != nil {
		s.log.Error("user-hours query", "err", err)
		writeError(w, http.StatusInternalServerError, "user_hours_failed", "failed to read hourly usage")
		return
	}
	hourRows := []map[string]any{}
	for hrows.Next() {
		var hour string
		var requests, input, output, cacheW, cacheR int64
		if err := hrows.Scan(&hour, &requests, &input, &output, &cacheW, &cacheR); err != nil {
			hrows.Close()
			s.log.Error("user-hours scan", "err", err)
			writeError(w, http.StatusInternalServerError, "user_hours_failed", "failed to read hourly usage")
			return
		}
		cell := map[string]any{
			"requests": requests, "inputTokens": input, "outputTokens": output,
			"cacheCreationTokens": cacheW, "cacheReadTokens": cacheR,
		}
		hours[hour] = cell
		row := map[string]any{"hour": hour}
		for k, v := range cell {
			row[k] = v
		}
		hourRows = append(hourRows, row)
	}
	if err := hrows.Err(); err != nil {
		hrows.Close()
		s.log.Error("user-hours rows", "err", err)
		writeError(w, http.StatusInternalServerError, "user_hours_failed", "failed to read hourly usage")
		return
	}
	hrows.Close()
	resp["hours"] = hours

	// 按模型横切面（usage_daily_model 保留 400 天，比小时表久）。
	modelWhere := "date BETWEEN ? AND ? AND " + userWhere
	modelBinds := append([]any{start, end}, userBinds...)
	if profileWhere != "" {
		modelWhere += " AND " + profileWhere
		modelBinds = append(modelBinds, profileBinds...)
	}
	mrows, err := miscQuery(ctx, s, `SELECT model, COALESCE(SUM(requests),0), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0)
		FROM usage_daily_model WHERE `+modelWhere+` GROUP BY model ORDER BY SUM(requests) DESC LIMIT 200`, modelBinds...)
	if err != nil {
		s.log.Warn("user-hours models", "err", err)
	} else {
		models := []map[string]any{}
		for mrows.Next() {
			var model string
			var requests, input, output int64
			if err := mrows.Scan(&model, &requests, &input, &output); err != nil {
				s.log.Warn("user-hours model scan", "err", err)
				break
			}
			models = append(models, map[string]any{"model": model, "requests": requests, "inputTokens": input, "outputTokens": output})
		}
		mrows.Close()
		resp["models"] = models
	}

	// 按方案横切面（usage_daily 永久保留）。
	planWhere := "date BETWEEN ? AND ? AND " + userWhere
	planBinds := append([]any{start, end}, userBinds...)
	if profileWhere != "" {
		planWhere += " AND " + profileWhere
		planBinds = append(planBinds, profileBinds...)
	}
	prows, err := miscQuery(ctx, s, `SELECT profile, COALESCE(SUM(requests),0), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_creation),0), COALESCE(SUM(cache_read),0)
		FROM usage_daily WHERE `+planWhere+` GROUP BY profile ORDER BY SUM(requests) DESC LIMIT 200`, planBinds...)
	if err != nil {
		s.log.Warn("user-hours profiles", "err", err)
	} else {
		profiles := []map[string]any{}
		for prows.Next() {
			var suffix string
			var requests, input, output, cacheW, cacheR int64
			if err := prows.Scan(&suffix, &requests, &input, &output, &cacheW, &cacheR); err != nil {
				s.log.Warn("user-hours profile scan", "err", err)
				break
			}
			profiles = append(profiles, map[string]any{
				"suffix": suffix, "name": suffix, "requests": requests,
				"inputTokens": input, "outputTokens": output,
				"cacheCreationTokens": cacheW, "cacheReadTokens": cacheR,
			})
		}
		prows.Close()
		resp["profiles"] = profiles
	}
	// rows 跟随 granularity：明细下钻的调用方按 rows 直接渲染表格，
	// hours 只用于 24 小时分布图。
	switch granularity {
	case "model":
		resp["rows"] = resp["models"]
	case "plan":
		resp["rows"] = resp["profiles"]
	default:
		if hourRows == nil {
			hourRows = []map[string]any{}
		}
		resp["rows"] = hourRows
	}
	writeJSON(w, http.StatusOK, resp)
}

// ───────────────────────────── /api/concurrency ─────────────────────────────

// concurrencyWindowMs maps the dashboard window keyword to milliseconds.
func concurrencyWindowMs(window string, now time.Time) (int64, int64, string) {
	nowMs := now.UnixMilli()
	switch window {
	case "today":
		return biztime.DayStart(now).UnixMilli(), nowMs, "today"
	case "7d":
		return nowMs - 7*86400_000, nowMs, "7d"
	case "30d":
		return nowMs - 30*86400_000, nowMs, "30d"
	case "2h":
		return nowMs - 2*3600_000, nowMs, "2h"
	case "30m":
		return nowMs - 30*60_000, nowMs, "30m"
	case "5m":
		return nowMs - 5*60_000, nowMs, "5m"
	default:
		return nowMs - 5*60_000, nowMs, "5m"
	}
}

func (s *Server) handleConcurrency(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	window := strings.TrimSpace(q.Get("window"))
	granularityParam := strings.TrimSpace(q.Get("granularity"))
	granularity := "minute"
	if granularityParam == "second" {
		granularity = "minute" // 秒级内存环未迁移；见 note。
	}
	// 旧版默认窗口：秒级 5m、分钟级 2h。本端点只出分钟桶，但缺省仍按请求
	// 粒度对齐旧语义（前端总会显式传 window，这里只是兜底）。
	if window == "" && granularityParam == "minute" {
		window = "2h"
	}
	fromMs, toMs, window := concurrencyWindowMs(window, s.now())
	const bucketMs = int64(60_000)

	rows, err := miscQuery(ctx, s, `SELECT minute, active_ms, peak, requests FROM concurrency_minute
		WHERE minute BETWEEN ? AND ? ORDER BY minute`, fromMs, toMs)
	if err != nil {
		s.log.Error("concurrency query", "err", err)
		writeError(w, http.StatusInternalServerError, "concurrency_failed", "failed to read concurrency buckets")
		return
	}
	defer rows.Close()

	type rawPoint struct {
		t        int64
		activeMs int64
		peak     int64
		requests int64
	}
	var raw []rawPoint
	for rows.Next() {
		var p rawPoint
		if err := rows.Scan(&p.t, &p.activeMs, &p.peak, &p.requests); err != nil {
			s.log.Error("concurrency scan", "err", err)
			writeError(w, http.StatusInternalServerError, "concurrency_failed", "failed to read concurrency buckets")
			return
		}
		raw = append(raw, p)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "concurrency_failed", "failed to read concurrency buckets")
		return
	}

	// 与旧 snapshotMinute 一致：超过 900 点时按等宽合并，activeMs/denomMs 求和、
	// peak 取最大、requests 求和。
	const maxPoints = 900
	step := 1
	if len(raw) > maxPoints {
		step = int(math.Ceil(float64(len(raw)) / maxPoints))
	}
	points := make([]map[string]any, 0, len(raw)/step+1)
	var totalActive, totalDenom, totalRequests, peak int64
	avgs := make([]float64, 0, len(raw)/step+1)
	for i := 0; i < len(raw); i += step {
		end := i + step
		if end > len(raw) {
			end = len(raw)
		}
		var activeMs, pointPeak, requests int64
		start := raw[i].t
		var denom int64
		for _, p := range raw[i:end] {
			activeMs += p.activeMs
			requests += p.requests
			if p.peak > pointPeak {
				pointPeak = p.peak
			}
			segStart := p.t
			if segStart < fromMs {
				segStart = fromMs
			}
			segEnd := p.t + bucketMs
			if segEnd > toMs {
				segEnd = toMs
			}
			if segEnd > segStart {
				denom += segEnd - segStart
			}
		}
		avg := 0.0
		if denom > 0 {
			avg = float64(activeMs) / float64(denom)
		}
		points = append(points, map[string]any{
			"t":        time.UnixMilli(start).UTC().Format(time.RFC3339),
			"ts":       start,
			"tMs":      start,
			"activeMs": activeMs,
			"denomMs":  denom,
			"avg":      miscRound(avg, 2),
			"peak":     pointPeak,
			"max":      pointPeak,
			"active":   pointPeak,
			"requests": requests,
		})
		totalActive += activeMs
		totalDenom += denom
		totalRequests += requests
		if pointPeak > peak {
			peak = pointPeak
		}
		avgs = append(avgs, avg)
	}
	sort.Float64s(avgs)
	p95 := 0.0
	if len(avgs) > 0 {
		idx := int(math.Ceil(0.95*float64(len(avgs)))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= len(avgs) {
			idx = len(avgs) - 1
		}
		p95 = avgs[idx]
	}
	current := 0.0
	if len(points) > 0 {
		if last, ok := points[len(points)-1]["peak"].(int64); ok {
			current = float64(last)
		}
	}
	// 旧版 summary.avg = 窗口内总在途时长 / 墙钟窗口长度（含无数据分钟）。
	avg := 0.0
	rangeMs := toMs - fromMs
	if rangeMs > 0 {
		avg = float64(totalActive) / float64(rangeMs)
	} else if totalDenom > 0 {
		avg = float64(totalActive) / float64(totalDenom)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"window":      window,
		"granularity": granularity,
		"bucketMs":    bucketMs * int64(step),
		"from":        time.UnixMilli(fromMs).UTC().Format(time.RFC3339),
		"to":          time.UnixMilli(toMs).UTC().Format(time.RFC3339),
		"fromMs":      fromMs,
		"toMs":        toMs,
		"current":     current,
		"points":      points,
		"summary": map[string]any{
			"max": peak, "peak": peak, "avg": miscRound(avg, 2),
			"p95": miscRound(p95, 2), "requests": totalRequests,
		},
		"secondRetentionHours": 6,
		"minuteRetentionDays":  30,
		"note":                 "并发读端点直接读 concurrency_minute；秒级内存环（旧进程 6 小时）未迁移，granularity 统一按分钟桶返回。current 取最近一分钟峰值近似，网关内存态接线后可替换。",
	})
}

// ───────────────────────────── /api/leaderboard ─────────────────────────────

type leaderboardDim struct {
	key       string
	label     string
	unit      string
	direction string
	hint      string
	minSample int64
	sampleKey string
	supported bool
}

var leaderboardDims = map[string]leaderboardDim{
	"tokens": {key: "tokens", label: "token 用量", unit: "token", direction: "desc",
		hint: "输入（不含缓存读）+ 输出。这是消耗量，不等于效率。", supported: true},
	"requests": {key: "requests", label: "请求数", unit: "次", direction: "desc",
		hint: "请求数反映参与频率，不反映产出质量。", supported: true},
	"cacheRate": {key: "cacheRate", label: "缓存率", unit: "%", direction: "desc",
		hint:      "缓存读 / (缓存读 + 输入)。越高说明上下文复用越充分。本期请求 ≥50 次才参与排名。",
		minSample: 50, sampleKey: "requests", supported: true},
	"contextHealth": {key: "contextHealth", label: "上下文健康度", unit: "token/次", direction: "asc",
		hint:      "平均单轮新增上下文 = 未命中缓存的输入 token / 请求数。越低越省。本期请求 ≥50 次才参与排名。",
		minSample: 50, sampleKey: "requests", supported: true},
	"code_quality": {key: "code_quality", label: "代码质量", unit: "分", direction: "desc",
		hint:      "净产出行质量分：100×(0.5×(1-改动失败率)+0.3×验证密度+0.2×(1-重写率))。本期编辑 ≥10 次才参与排名。",
		minSample: 10, sampleKey: "edits", supported: true},
	"code_lines": {key: "code_lines", label: "代码行数", unit: "行", direction: "desc",
		hint: "净产出行数 = 新增行 - 删除行（仅代码文件，排除文档）。", supported: true},
	"efficiency": {key: "efficiency", label: "效率比", unit: "token/行", direction: "asc",
		hint: "每个净产出行的输出 token：越低越省。", minSample: 1, sampleKey: "lines", supported: true},
}

func leaderboardDimOf(raw string) leaderboardDim {
	raw = strings.TrimSpace(raw)
	aliases := map[string]string{
		"": "cacheRate", "cache_rate": "cacheRate", "cache": "cacheRate",
		"context_health": "contextHealth", "context": "contextHealth",
		"activity": "requests", "tokens": "tokens", "requests": "requests",
	}
	if key, ok := aliases[raw]; ok {
		return leaderboardDims[key]
	}
	if dim, ok := leaderboardDims[raw]; ok {
		return dim
	}
	return leaderboardDims["cacheRate"]
}

func (s *Server) handleLeaderboard(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	ctx := r.Context()
	q := r.URL.Query()
	dim := leaderboardDimOf(q.Get("dimension"))
	now := s.now()
	var from, to string
	switch strings.TrimSpace(q.Get("window")) {
	case "today":
		from, to = s.today(), s.today()
	case "30d":
		from, to = miscAddDate(s.today(), -29), s.today()
	case "month":
		from, to = biztime.Date(biztime.MonthStart(now)), s.today()
	default:
		from, to = biztime.Date(biztime.WeekStart(now)), s.today()
	}

	keys := miscMemberKeys(cfg)
	base := map[string]any{
		"dimension":      dim.key,
		"dimensionLabel": dim.label,
		"unit":           dim.unit,
		"direction":      dim.direction,
		"hint":           dim.hint,
		"window":         strings.TrimSpace(q.Get("window")),
		"from":           from,
		"to":             to,
		"rows":           []map[string]any{},
		"cohort":         map[string]any{"active": 0, "qualified": 0, "total": len(keys), "listed": 0},
		"generatedAt":    s.now().UTC().Format(time.RFC3339Nano),
	}
	if base["window"] == "" {
		base["window"] = "week"
	}
	type prodMetric struct {
		netLines   int64
		edits      int64
		value      float64
		tokenLines float64
		hasValue   bool
	}
	prod := map[string]prodMetric{}
	if dim.key == "code_quality" || dim.key == "code_lines" || dim.key == "efficiency" {
		if svc, err := s.productionService(); err == nil {
			if summ, err := svc.Summary(ctx, from, to); err == nil {
				for _, row := range summ.Rows {
					m := prodMetric{netLines: row.NetLines, edits: row.EditCount}
					switch dim.key {
					case "code_quality":
						if row.FailRate != nil && row.RewriteRate != nil && row.VerifyDensity != nil && row.EditCount >= 10 {
							score := 100 * (0.5*(1-*row.FailRate) + 0.3*miscMinFloat(*row.VerifyDensity, 1) + 0.2*(1-*row.RewriteRate))
							if score < 0 {
								score = 0
							}
							if score > 100 {
								score = 100
							}
							m.value = miscRound(score, 1)
							m.hasValue = true
						}
					case "code_lines":
						m.value = float64(row.NetLines)
						m.hasValue = true
					case "efficiency":
						if row.TokenPerLine != nil && row.NetLines > 0 {
							m.value = miscRound(*row.TokenPerLine, 1)
							m.tokenLines = *row.TokenPerLine
							m.hasValue = true
						}
					}
					prod[row.UserKey] = m
				}
			} else {
				s.log.Warn("leaderboard production summary", "err", err)
			}
		}
	}

	profileWhere, profileBinds, _, ok := s.miscProfileClause(cfg, r)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_profile", "unknown profile suffix or protocol")
		return
	}
	where := []string{"date BETWEEN ? AND ?"}
	binds := []any{from, to}
	if profileWhere != "" {
		where = append(where, profileWhere)
		binds = append(binds, profileBinds...)
	}
	query := `SELECT user_key, COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(requests),0), COALESCE(SUM(cache_read),0), COUNT(DISTINCT date),
		(SELECT MAX(name) FROM users u WHERE u.user_key = usage_daily.user_key)
		FROM usage_daily WHERE ` + strings.Join(where, " AND ") + `
		GROUP BY user_key`
	rows, err := miscQuery(ctx, s, query, binds...)
	if err != nil {
		s.log.Error("leaderboard query", "err", err)
		writeError(w, http.StatusInternalServerError, "leaderboard_failed", "failed to aggregate leaderboard")
		return
	}
	defer rows.Close()

	type entry struct {
		key      string
		name     string
		input    int64
		output   int64
		requests int64
		cacheR   int64
		days     int64
	}
	acc := map[string]*entry{}
	ensure := func(key string) *entry {
		if a, ok := acc[key]; ok {
			return a
		}
		a := &entry{key: key}
		acc[key] = a
		return a
	}
	for rows.Next() {
		var key string
		var input, output, requests, cacheR, days int64
		var name sql.NullString
		if err := rows.Scan(&key, &input, &output, &requests, &cacheR, &days, &name); err != nil {
			s.log.Error("leaderboard scan", "err", err)
			writeError(w, http.StatusInternalServerError, "leaderboard_failed", "failed to aggregate leaderboard")
			return
		}
		a := ensure(key)
		a.input += input
		a.output += output
		a.requests += requests
		a.cacheR += cacheR
		if days > a.days {
			a.days = days
		}
		if name.Valid && a.name == "" {
			a.name = name.String
		}
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "leaderboard_failed", "failed to aggregate leaderboard")
		return
	}

	// 12 字符桩并回完整 key（resolveUserKey 对未知 key 只留前 12 位）。
	stubToFull := map[string]string{}
	for _, k := range keys {
		if len(k) > 12 {
			stubToFull[k[:12]] = k
		}
	}
	for key, a := range acc {
		full, ok := stubToFull[key]
		if !ok || full == key {
			continue
		}
		t := ensure(full)
		t.input += a.input
		t.output += a.output
		t.requests += a.requests
		t.cacheR += a.cacheR
		if a.days > t.days {
			t.days = a.days
		}
		if t.name == "" {
			t.name = a.name
		}
		delete(acc, key)
	}

	type valueRow struct {
		entity entry
		value  any
		tier   string
	}
	rowsOut := make([]valueRow, 0, len(acc))
	for _, a := range acc {
		var value any
		switch dim.key {
		case "tokens":
			// 统一用 float64：排序阶段只能做 float64 比较，int64 会退化成按请求数排序。
			value = float64(a.input + a.output)
		case "requests":
			value = float64(a.requests)
		case "cacheRate":
			if a.cacheR+a.input > 0 {
				value = miscRound(float64(a.cacheR)/float64(a.cacheR+a.input)*100, 1)
			}
		case "contextHealth":
			if a.requests > 0 {
				value = miscRound(float64(a.input)/float64(a.requests), 1)
			}
		case "code_quality", "code_lines", "efficiency":
			if m, ok := prod[a.key]; ok && m.hasValue {
				value = m.value
			}
		}
		tier := "ok"
		if dim.minSample > 0 {
			sample := a.requests
			switch dim.sampleKey {
			case "requests":
				sample = a.requests
			case "edits":
				sample = prod[a.key].edits
			case "lines":
				if prod[a.key].netLines > 0 {
					sample = 1
				} else {
					sample = 0
				}
			}
			if value != nil && sample < dim.minSample {
				tier = "low"
			}
		}
		if value == nil && dim.minSample > 0 {
			tier = "none"
		}
		rowsOut = append(rowsOut, valueRow{entity: *a, value: value, tier: tier})
	}
	tierOrder := map[string]int{"ok": 0, "low": 1, "none": 2}
	sort.SliceStable(rowsOut, func(i, j int) bool {
		a, b := rowsOut[i], rowsOut[j]
		if tierOrder[a.tier] != tierOrder[b.tier] {
			return tierOrder[a.tier] < tierOrder[b.tier]
		}
		av, aok := a.value.(float64)
		bv, bok := b.value.(float64)
		if aok && bok && av != bv {
			if dim.direction == "asc" {
				return av < bv
			}
			return av > bv
		}
		if a.entity.requests != b.entity.requests {
			return a.entity.requests > b.entity.requests
		}
		return a.entity.key < b.entity.key
	})

	meKeys := miscResolveUserKeys(cfg, strings.TrimSpace(q.Get("key")))
	rowsJSON := make([]map[string]any, 0, len(rowsOut))
	qualified, active := 0, 0
	var meRow map[string]any
	for i, r := range rowsOut {
		if r.value != nil {
			active++
		}
		if r.tier == "ok" && r.value != nil {
			qualified++
		}
		isMe := false
		for _, k := range meKeys {
			if k == r.entity.key {
				isMe = true
				break
			}
		}
		name := r.entity.name
		if name == "" {
			name = miscUserName(ctx, s, cfg, r.entity.key)
		}
		row := map[string]any{
			"rank":       i + 1,
			"userKey":    maskUserKey(r.entity.key),
			"user_key":   maskUserKey(r.entity.key),
			"name":       name,
			"userName":   name,
			"value":      r.value,
			"isMe":       isMe,
			"sampleOk":   r.tier == "ok",
			"tier":       r.tier,
			"low_sample": r.tier == "low",
			"detail": map[string]any{
				"requests": r.entity.requests, "tokens": r.entity.input + r.entity.output,
				"cacheRead": r.entity.cacheR, "inputTokens": r.entity.input, "activeDays": r.entity.days,
			},
		}
		rowsJSON = append(rowsJSON, row)
		if isMe {
			meRow = row
		}
	}

	cohort := map[string]any{"active": active, "qualified": qualified, "total": len(keys), "listed": len(rowsJSON)}
	note := ""
	if dim.minSample > 0 && qualified == 0 && len(rowsJSON) > 0 {
		note = fmt.Sprintf("本期无人达到样本门槛（请求数 ≥ %d），以下按原始数值排序，仅供参考", dim.minSample)
	}
	out := map[string]any{
		"dimension":      dim.key,
		"dimensionLabel": dim.label,
		"unit":           dim.unit,
		"direction":      dim.direction,
		"hint":           dim.hint,
		"window":         base["window"],
		"from":           from,
		"to":             to,
		"dimensions":     leaderboardDimensionList(),
		"cohort":         cohort,
		"rows":           rowsJSON,
		"me":             meRow,
		"note":           note,
		"generatedAt":    s.now().UTC().Format(time.RFC3339Nano),
	}
	writeJSON(w, http.StatusOK, out)
}

func leaderboardDimensionList() []map[string]any {
	order := []string{"tokens", "requests", "cacheRate", "contextHealth", "code_quality", "code_lines", "efficiency"}
	out := make([]map[string]any, 0, len(order))
	for _, key := range order {
		d := leaderboardDims[key]
		item := map[string]any{
			"key": d.key, "label": d.label, "unit": d.unit, "direction": d.direction,
			"available": d.supported,
		}
		if d.minSample > 0 {
			item["minSample"] = map[string]any{"field": d.sampleKey, "min": d.minSample}
		} else {
			item["minSample"] = nil
		}
		out = append(out, item)
	}
	return out
}

func miscMinFloat(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// ───────────────────────────── /api/notifications ─────────────────────────────

func miscParseTargets(raw string) []string {
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return []string{}
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if strings.TrimSpace(k) != "" {
			out = append(out, k)
		}
	}
	return out
}

func (s *Server) notificationRow(ctx context.Context, id int64) (map[string]any, error) {
	var (
		title, content, noticeType, targetType, targetKeys, status string
		createdAt, createdBy                                       string
		publishedAt                                                sql.NullString
	)
	err := s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT title, content, notice_type, target_type, target_keys, status, created_at, published_at, COALESCE(created_by,'')
		FROM notifications WHERE id = ?`), id).Scan(&title, &content, &noticeType, &targetType, &targetKeys, &status, &createdAt, &publishedAt, &createdBy)
	if err != nil {
		return nil, err
	}
	var readCount int64
	_ = s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT COUNT(*) FROM notification_reads WHERE notification_id = ?`), id).Scan(&readCount)
	row := map[string]any{
		"id": id, "title": title, "content": content, "body": content,
		"noticeType": noticeType, "notice_type": noticeType, "kind": noticeType, "category": noticeType,
		"targetType": targetType, "target_type": targetType,
		"targetKeys": miscParseTargets(targetKeys), "target_keys": miscParseTargets(targetKeys),
		"status": status, "published": status == "published",
		"createdAt": createdAt, "created_at": createdAt,
		"createdBy": createdBy, "created_by": createdBy,
		"readCount": readCount, "read_count": readCount,
	}
	if publishedAt.Valid {
		row["publishedAt"] = publishedAt.String
		row["published_at"] = publishedAt.String
	} else {
		row["publishedAt"] = nil
		row["published_at"] = nil
	}
	return row, nil
}

func (s *Server) handleNotificationsList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	limit := miscLimit(q.Get("limit"), 50, 200)
	offset := 0
	if n, err := strconv.Atoi(strings.TrimSpace(q.Get("offset"))); err == nil && n > 0 {
		offset = n
	}
	all := q.Get("all") == "1" || strings.EqualFold(q.Get("all"), "true")
	if all {
		limit = 2000
		offset = 0
	}
	rows, err := miscQuery(ctx, s, `SELECT id, title, content, notice_type, target_type, target_keys, status, created_at, published_at, COALESCE(created_by,''),
		(SELECT COUNT(*) FROM notification_reads nr WHERE nr.notification_id = notifications.id)
		FROM notifications ORDER BY id DESC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		s.log.Error("notifications list", "err", err)
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to list notifications")
		return
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var (
			id                                                         int64
			title, content, noticeType, targetType, targetKeys, status string
			createdAt, createdBy                                       string
			publishedAt                                                sql.NullString
			readCount                                                  int64
		)
		if err := rows.Scan(&id, &title, &content, &noticeType, &targetType, &targetKeys, &status, &createdAt, &publishedAt, &createdBy, &readCount); err != nil {
			s.log.Error("notifications scan", "err", err)
			writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to list notifications")
			return
		}
		item := map[string]any{
			"id": id, "title": title, "content": content, "body": content,
			"noticeType": noticeType, "notice_type": noticeType, "kind": noticeType, "category": noticeType,
			"targetType": targetType, "target_type": targetType,
			"targetKeys": miscParseTargets(targetKeys), "target_keys": miscParseTargets(targetKeys),
			"status": status, "published": status == "published",
			"createdAt": createdAt, "created_at": createdAt,
			"createdBy": createdBy, "created_by": createdBy,
			"readCount": readCount, "read_count": readCount,
		}
		if publishedAt.Valid {
			item["publishedAt"] = publishedAt.String
			item["published_at"] = publishedAt.String
		} else {
			item["publishedAt"] = nil
			item["published_at"] = nil
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to list notifications")
		return
	}
	var total int64
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications`).Scan(&total)
	cfg := s.cfg.Current()
	users := make([]map[string]any, 0, len(cfg.Users))
	for k, u := range cfg.Users {
		name := ""
		if u != nil {
			name = u.Username
		}
		users = append(users, map[string]any{"key": k, "username": name})
	}
	sort.Slice(users, func(i, j int) bool { return fmt.Sprint(users[i]["key"]) < fmt.Sprint(users[j]["key"]) })
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "rows": items, "items": items, "users": users,
		"total": total, "limit": limit, "offset": offset, "all": all,
		"generatedAt": s.now().UTC().Format(time.RFC3339Nano),
	})
}

// notificationInput normalises the create/update body. It accepts both the
// legacy field names (content/noticeType/targetType/targetKeys) and the
// shorter ones used by the new admin UI (body/category/kind).
type notificationInput struct {
	Title      string
	Content    string
	NoticeType string
	TargetType string
	TargetKeys []string
	Published  bool
	HasPublish bool
}

func miscNotificationInput(body map[string]any) (notificationInput, error) {
	in := notificationInput{
		Title:      strings.TrimSpace(stringField(body, "title")),
		Content:    strings.TrimSpace(stringField(body, "content", "body")),
		NoticeType: strings.TrimSpace(stringField(body, "noticeType", "notice_type", "category", "kind")),
		TargetType: strings.TrimSpace(stringField(body, "targetType", "target_type")),
	}
	if in.NoticeType != "announcement" {
		in.NoticeType = "notice"
	}
	if in.TargetType != "user" {
		in.TargetType = "all"
	}
	if raw, ok := body["targetKeys"]; ok {
		if arr, ok := raw.([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
					in.TargetKeys = append(in.TargetKeys, strings.TrimSpace(s))
				}
			}
		}
	}
	if raw, ok := body["published"]; ok {
		if b, ok := raw.(bool); ok {
			in.Published = b
			in.HasPublish = true
		}
	}
	if in.Title == "" {
		return in, fmt.Errorf("标题不能为空")
	}
	if len([]rune(in.Title)) > 100 {
		return in, fmt.Errorf("标题过长（最多 100 字）")
	}
	if in.Content == "" {
		return in, fmt.Errorf("正文不能为空")
	}
	if len([]rune(in.Content)) > 20000 {
		return in, fmt.Errorf("正文过长（最多 20000 字）")
	}
	if in.TargetType == "user" && len(in.TargetKeys) == 0 {
		return in, fmt.Errorf("定向通知至少选择一位用户")
	}
	return in, nil
}

func (s *Server) notificationID(body map[string]any) (int64, bool) {
	n, ok := numberInt64(body["id"])
	if !ok || n <= 0 {
		return 0, false
	}
	return n, true
}

func (s *Server) handleNotificationCreate(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	in, err := miscNotificationInput(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_notification", err.Error())
		return
	}
	status := "draft"
	var publishedAt any
	now := s.nowISO()
	if in.HasPublish && in.Published {
		status = "published"
		publishedAt = now
	}
	targetJSON, _ := json.Marshal(in.TargetKeys)
	res, err := s.db.ExecContext(r.Context(), s.d.Rebind(`INSERT INTO notifications (title, content, notice_type, target_type, target_keys, status, created_at, published_at, created_by)
		VALUES (?,?,?,?,?,?,?,?,?)`), in.Title, in.Content, in.NoticeType, in.TargetType, string(targetJSON), status, now, publishedAt, s.actor(r))
	if err != nil {
		s.log.Error("notification create", "err", err)
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to create notification")
		return
	}
	id, _ := res.LastInsertId()
	s.auditCategory(r, "admin", "notification.create", fmt.Sprintf("#%d", id), "新建"+miscNoticeLabel(in.NoticeType)+"「"+in.Title+"」")
	row, err := s.notificationRow(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to read notification")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "notification": row})
}

func (s *Server) handleNotificationUpdate(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	id, ok := s.notificationID(body)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	ctx := r.Context()
	cur, err := s.notificationRow(ctx, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "通知不存在")
		return
	}
	if cur["status"] == "published" {
		writeError(w, http.StatusConflict, "published", "只能编辑草稿（已发布的请先撤回）")
		return
	}
	in, err := miscNotificationInput(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_notification", err.Error())
		return
	}
	targetJSON, _ := json.Marshal(in.TargetKeys)
	if _, err := s.db.ExecContext(ctx, s.d.Rebind(`UPDATE notifications SET title=?, content=?, notice_type=?, target_type=?, target_keys=?
		WHERE id=?`), in.Title, in.Content, in.NoticeType, in.TargetType, string(targetJSON), id); err != nil {
		s.log.Error("notification update", "err", err)
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to update notification")
		return
	}
	s.auditCategory(r, "admin", "notification.update", fmt.Sprintf("#%d", id), "编辑通知「"+in.Title+"」")
	row, _ := s.notificationRow(ctx, id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "notification": row})
}

func (s *Server) handleNotificationPublish(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	id, ok := s.notificationID(body)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	ctx := r.Context()
	cur, err := s.notificationRow(ctx, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "通知不存在")
		return
	}
	if cur["status"] == "published" {
		writeError(w, http.StatusConflict, "published", "该通知已是发布状态")
		return
	}
	if _, err := s.db.ExecContext(ctx, s.d.Rebind(`UPDATE notifications SET status='published', published_at=? WHERE id=?`), s.nowISO(), id); err != nil {
		s.log.Error("notification publish", "err", err)
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to publish notification")
		return
	}
	s.auditCategory(r, "admin", "notification.publish", fmt.Sprintf("#%d", id), "发布通知「"+fmt.Sprint(cur["title"])+"」")
	row, _ := s.notificationRow(ctx, id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "notification": row})
}

func (s *Server) handleNotificationUnpublish(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	id, ok := s.notificationID(body)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	ctx := r.Context()
	cur, err := s.notificationRow(ctx, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "通知不存在")
		return
	}
	if cur["status"] != "published" {
		writeError(w, http.StatusConflict, "not_published", "该通知不是发布状态")
		return
	}
	if _, err := s.db.ExecContext(ctx, s.d.Rebind(`UPDATE notifications SET status='draft' WHERE id=?`), id); err != nil {
		s.log.Error("notification unpublish", "err", err)
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to unpublish notification")
		return
	}
	s.auditCategory(r, "admin", "notification.unpublish", fmt.Sprintf("#%d", id), "撤回通知「"+fmt.Sprint(cur["title"])+"」为草稿")
	row, _ := s.notificationRow(ctx, id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "notification": row})
}

func (s *Server) handleNotificationDelete(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	id, ok := s.notificationID(body)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	ctx := r.Context()
	cur, err := s.notificationRow(ctx, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "通知不存在")
		return
	}
	if _, err := s.db.ExecContext(ctx, s.d.Rebind(`DELETE FROM notification_reads WHERE notification_id=?`), id); err != nil {
		s.log.Error("notification delete reads", "err", err)
	}
	if _, err := s.db.ExecContext(ctx, s.d.Rebind(`DELETE FROM notifications WHERE id=?`), id); err != nil {
		s.log.Error("notification delete", "err", err)
		writeError(w, http.StatusInternalServerError, "notifications_failed", "failed to delete notification")
		return
	}
	s.auditCategory(r, "admin", "notification.delete", fmt.Sprintf("#%d", id), "删除通知「"+fmt.Sprint(cur["title"])+"」")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func miscNoticeLabel(noticeType string) string {
	if noticeType == "announcement" {
		return "公告"
	}
	return "通知"
}
