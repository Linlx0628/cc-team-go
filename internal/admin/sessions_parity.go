package admin

// sessions_parity.go —— 「会话使用情况」的旧版口径实现。
//
// 旧版是 token-monitor/lib/sessions.mjs（getSessions / foldSessions /
// decorate / foldUsers / summarize），本文件逐条移植：
//
//   · 同一 (user, session) 跨 profile 折叠 token 与缓存，工具调用来自
//     tool_events，失败率分母是该会话的全部工具调用；
//   · cache_rate = cache_read / (cache_read + new_input)；
//   · new_input_per_turn = t.input / requests（input 不含缓存读）；
//   · fail_rate = errors / tool_calls；
//   · 分档阈值与文案见 legacyThresholds；
//   · totals 取 usage_daily 原始量，attributed 取折叠后的会话量，
//     unattributed = max(0, totals - attributed)。
//
// 与旧版唯一的差异：title 需要读客户端本机会话文件，服务端拿不到，恒为
// null 并在 notes 说明。

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/production"
	"cc-team-go/internal/store"
)

const (
	cacheRateGood = 0.9
	cacheRateWarn = 0.8
	failRateGood  = 0.10
	failRateBad   = 0.30
	newInputGood  = 3000
	newInputBad   = 8000
	fragmentMax   = 2

	automationKeyPrefix = "jx-review-"
	automationClient    = "open-code-review"
)

var gradeOrder = map[string]int{"bad": 0, "warn": 1, "good": 2}

var gradeLabel = map[string]string{"good": "优", "warn": "良", "bad": "需注意"}

// ───────────────────────────── 分档 ─────────────────────────────

type sessGrades struct {
	CacheRate string
	FailRate  string
	NewInput  string
}

func gradeCacheRate(v *float64) string {
	if v == nil {
		return ""
	}
	switch {
	case *v >= cacheRateGood:
		return "good"
	case *v >= cacheRateWarn:
		return "warn"
	default:
		return "bad"
	}
}

func gradeFailRate(v *float64) string {
	if v == nil {
		return ""
	}
	switch {
	case *v < failRateGood:
		return "good"
	case *v < failRateBad:
		return "warn"
	default:
		return "bad"
	}
}

func gradeNewInput(v *float64) string {
	if v == nil {
		return ""
	}
	switch {
	case *v <= newInputGood:
		return "good"
	case *v <= newInputBad:
		return "warn"
	default:
		return "bad"
	}
}

// totalGrade 取已判定项里最差的一档；没有任何一项时为 null。
func totalGrade(grades ...string) string {
	worst := ""
	for _, g := range grades {
		if g == "" {
			continue
		}
		if worst == "" || gradeOrder[g] < gradeOrder[worst] {
			worst = g
		}
	}
	return worst
}

func (g sessGrades) values() map[string]any {
	return map[string]any{
		"cache_rate": nullableGrade(g.CacheRate),
		"fail_rate":  nullableGrade(g.FailRate),
		"new_input":  nullableGrade(g.NewInput),
	}
}

func nullableGrade(g string) any {
	if g == "" {
		return nil
	}
	return g
}

func (g sessGrades) total(hasToken bool) (any, any) {
	if !hasToken {
		return nil, nil
	}
	worst := totalGrade(g.CacheRate, g.FailRate, g.NewInput)
	if worst == "" {
		return nil, nil
	}
	return worst, gradeLabel[worst]
}

var metricAdvice = []struct {
	key   string
	label string
	warn  string
	bad   string
}{
	{"cache_rate", "缓存命中率",
		"缓存命中率一般:同一个任务尽量在一个会话里做完,少开新会话",
		"缓存命中率偏低:这个会话在反复重建上下文,长会话连续用能显著省 token"},
	{"fail_rate", "工具失败率",
		"有一些工具失败,留意是否在绕同一个坑",
		"工具失败率偏高:会话里有较多重试或报错,建议换一种做法再继续"},
	{"new_input", "单轮新增上下文",
		"单轮新增上下文偏大:注意别反复粘贴大段文件,让模型自己读",
		"单轮新增上下文过大:每轮都在重发大量内容,缓存基本没起作用"},
}

func (g sessGrades) advice() []string {
	out := make([]string, 0, 3)
	levels := map[string]string{"cache_rate": g.CacheRate, "fail_rate": g.FailRate, "new_input": g.NewInput}
	for _, m := range metricAdvice {
		switch levels[m.key] {
		case "warn":
			out = append(out, m.warn)
		case "bad":
			out = append(out, m.bad)
		}
	}
	return out
}

// ───────────────────────────── 折叠 ─────────────────────────────

type sessionAgg struct {
	userKey   string // normalized, raw key (masked only when rendered)
	session   string
	tokenData bool

	input, output, requests, cacheCreation, cacheRead int64
	client                                            string
	hasClient                                         bool
	firstSeen, lastSeen                               string
	days                                              int64

	toolCalls, edits, files, linesAdd, linesDel, errors int64
	hasTools                                            bool
	firstTool, lastTool                                 string

	project    production.SessionProject
	hasProject bool
}

func sessionAggKey(user, session string) string { return user + "\x00" + session }

// normalizeKey 把 12 字符的历史桩 key 认领回已知完整 key（旧 normalizeKey）。
func normalizeSessionKey(cfg *config.Config, key string) string {
	key = strings.TrimSpace(key)
	if len(key) < 12 {
		return key
	}
	stub := key[:12]
	full := ""
	for _, known := range miscMemberKeys(cfg) {
		if len(known) > 12 && known[:12] == stub {
			full = known
			break
		}
	}
	if full != "" {
		return full
	}
	return key
}

// foldSessions 把 usage_session 行与 tool_events 行折叠成会话集合。
func foldSessions(cfg *config.Config, usage []store.SessionUsageRow, tools []store.SessionToolStat) map[string]*sessionAgg {
	byKey := make(map[string]*sessionAgg, len(usage)+len(tools))
	for _, r := range usage {
		user := normalizeSessionKey(cfg, r.UserKey)
		key := sessionAggKey(user, r.Session)
		a := byKey[key]
		if a == nil {
			a = &sessionAgg{userKey: user, session: r.Session, tokenData: true, firstSeen: r.FirstSeen, lastSeen: r.LastSeen}
			byKey[key] = a
		}
		a.input += r.Input
		a.output += r.Output
		a.requests += r.Requests
		a.cacheCreation += r.CacheCreation
		a.cacheRead += r.CacheRead
		if r.Days > a.days {
			a.days = r.Days
		}
		if r.HasClient && (!a.hasClient || r.Client < a.client) {
			a.client, a.hasClient = r.Client, true
		}
		if r.FirstSeen != "" && (a.firstSeen == "" || r.FirstSeen < a.firstSeen) {
			a.firstSeen = r.FirstSeen
		}
		if r.LastSeen > a.lastSeen {
			a.lastSeen = r.LastSeen
		}
	}
	for _, t := range tools {
		user := normalizeSessionKey(cfg, t.UserKey)
		key := sessionAggKey(user, t.Session)
		a := byKey[key]
		if a == nil {
			a = &sessionAgg{userKey: user, session: t.Session, firstSeen: t.FirstTime, lastSeen: t.LastTime}
			byKey[key] = a
		}
		a.hasTools = true
		a.toolCalls += t.ToolCalls
		a.edits += t.Edits
		a.linesAdd += t.LinesAdd
		a.linesDel += t.LinesDel
		a.files += t.Files
		a.errors += t.Errors
		if a.firstTool == "" || t.FirstTime < a.firstTool {
			a.firstTool = t.FirstTime
		}
		if t.LastTime > a.lastTool {
			a.lastTool = t.LastTime
		}
	}
	return byKey
}

func ratioPtr(num, den int64) *float64 {
	if den <= 0 {
		return nil
	}
	v := float64(num) / float64(den)
	return &v
}

func perTurnPtr(newInput, input, requests int64) *float64 {
	if requests <= 0 || (newInput <= 0 && input <= 0) {
		return nil
	}
	v := float64(newInput) / float64(requests)
	return &v
}

// isAutoSession 判定自动化账号：设置页当前配置的评审 Key 最优先（换了 Key
// 立刻生效），再退回 jx-review- 前缀与客户端信号（历史行可能只有其中一种）。
func isAutoSession(cfg *config.Config, a *sessionAgg) bool {
	if key := strings.TrimSpace(cfg.CodeReview.ProviderKey); key != "" && a.userKey == key {
		return true
	}
	if strings.HasPrefix(a.userKey, automationKeyPrefix) {
		return true
	}
	return a.hasClient && strings.EqualFold(a.client, automationClient)
}

func parseSessionTime(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

type sessionView struct {
	agg      *sessionAgg
	cache    *float64
	newInput *float64
	failRate *float64
	grades   sessGrades
	grade    any
	label    any
	auto     bool
	advice   []string
	duration *int64
	avgGap   *float64
}

func decorateSession(cfg *config.Config, a *sessionAgg) sessionView {
	v := sessionView{agg: a, auto: isAutoSession(cfg, a)}
	newInput := a.input // input 不含缓存读，等价旧版 denomI
	v.cache = ratioPtr(a.cacheRead, a.cacheRead+newInput)
	v.newInput = perTurnPtr(newInput, a.input, a.requests)
	if a.hasTools {
		v.failRate = ratioPtr(a.errors, a.toolCalls)
	}
	v.grades = sessGrades{
		CacheRate: gradeCacheRate(v.cache),
		FailRate:  gradeFailRate(v.failRate),
		NewInput:  gradeNewInput(v.newInput),
	}
	v.grade, v.label = v.grades.total(a.tokenData)
	v.advice = v.grades.advice()
	if first, ok := parseSessionTime(a.firstSeen); ok {
		if last, ok := parseSessionTime(a.lastSeen); ok {
			ms := last.Sub(first).Milliseconds()
			if ms < 0 {
				ms = 0
			}
			v.duration = &ms
			if a.requests > 1 {
				gap := float64(ms) / float64(a.requests-1)
				v.avgGap = &gap
			}
		}
	}
	return v
}

func (v sessionView) json() map[string]any {
	a := v.agg
	masked := maskUserKey(a.userKey)
	var client any
	if a.hasClient && a.client != "" {
		client = a.client
	}
	var project any
	cross := int64(0)
	if a.hasProject {
		project = a.project.Label
		cross = a.project.Cross
	}
	toolCalls, edits, files, netLines, errors := any(nil), any(nil), any(nil), any(nil), any(nil)
	if a.hasTools {
		toolCalls = a.toolCalls
		edits = a.edits
		files = a.files
		netLines = a.linesAdd - a.linesDel
		errors = a.errors
	}
	date := ""
	if len(a.lastSeen) >= 10 {
		date = a.lastSeen[:10]
	}
	var duration, avgGap any
	if v.duration != nil {
		duration = *v.duration
	}
	if v.avgGap != nil {
		avgGap = round4(*v.avgGap)
	}
	return map[string]any{
		"session":            a.session,
		"title":              nil,
		"userKey":            masked,
		"user_key":           masked,
		"userName":           nil, // 由 payload 回填
		"user_name":          nil,
		"project":            project,
		"client":             client,
		"automation":         v.auto,
		"crossProjects":      cross,
		"cross_projects":     cross,
		"firstSeen":          a.firstSeen,
		"first_seen":         a.firstSeen,
		"lastSeen":           a.lastSeen,
		"last_seen":          a.lastSeen,
		"date":               date,
		"days":               a.days,
		"durationMs":         duration,
		"duration_ms":        duration,
		"avgGapMs":           avgGap,
		"avg_gap_ms":         avgGap,
		"requests":           a.requests,
		"tokens":             a.input + a.output,
		"total":              a.input + a.output,
		"inputTokens":        a.input,
		"input_tokens":       a.input,
		"outputTokens":       a.output,
		"output_tokens":      a.output,
		"cacheRead":          a.cacheRead,
		"cache_read":         a.cacheRead,
		"cacheCreation":      a.cacheCreation,
		"cache_creation":     a.cacheCreation,
		"newInput":           a.input,
		"new_input_tokens":   a.input,
		"newInputPerRequest": ptrValue(v.newInput),
		"newInputPerTurn":    ptrValue(v.newInput),
		"new_input_per_turn": ptrValue(v.newInput),
		"cacheRate":          ptrValue(v.cache),
		"cache_rate":         ptrValue(v.cache),
		"toolCalls":          toolCalls,
		"tool_calls":         toolCalls,
		"toolErrors":         errors,
		"errors":             errors,
		"edits":              edits,
		"files":              files,
		"netLines":           netLines,
		"net_lines":          netLines,
		"failRate":           ptrValue(v.failRate),
		"fail_rate":          ptrValue(v.failRate),
		"fragment":           a.requests > 0 && a.requests <= fragmentMax,
		"grade":              v.grade,
		"gradeLabel":         v.label,
		"grades":             v.grades.values(),
		"advice":             v.advice,
		"token_data":         a.tokenData,
		"tokenData":          a.tokenData,
	}
}

func ptrValue(v *float64) any {
	if v == nil {
		return nil
	}
	return round4(*v)
}

func round4(v float64) float64 {
	return float64(int64(v*10000+0.5)) / 10000
}

// ───────────────────────────── 用户与汇总 ─────────────────────────────

type userAgg struct {
	key                     string // raw, for drill-down
	sessions, requests      int64
	input, output           int64
	cacheRead               int64
	toolCalls, edits, files int64
	netLines, fragments     int64
	errors                  int64
	automationSessions      int64
	firstSeen, lastSeen     string
}

func (u *userAgg) add(v sessionView) {
	a := v.agg
	if v.auto {
		u.automationSessions++
	}
	u.sessions++
	u.requests += a.requests
	u.input += a.input
	u.output += a.output
	u.cacheRead += a.cacheRead
	u.toolCalls += a.toolCalls
	u.edits += a.edits
	u.files += a.files
	u.netLines += a.linesAdd - a.linesDel
	u.errors += a.errors
	if a.requests > 0 && a.requests <= fragmentMax {
		u.fragments++
	}
	if a.firstSeen != "" && (u.firstSeen == "" || a.firstSeen < u.firstSeen) {
		u.firstSeen = a.firstSeen
	}
	if a.lastSeen > u.lastSeen {
		u.lastSeen = a.lastSeen
	}
}

func (u *userAgg) json(cfg *config.Config, ctx context.Context, s *Server, name string) map[string]any {
	tokens := u.input + u.output
	cacheRate := ratioPtr(u.cacheRead, u.cacheRead+u.input)
	newInput := perTurnPtr(u.input, u.input, u.requests)
	failRate := ratioPtr(u.errors, u.toolCalls)
	grades := sessGrades{
		CacheRate: gradeCacheRate(cacheRate),
		FailRate:  gradeFailRate(failRate),
		NewInput:  gradeNewInput(newInput),
	}
	grade, label := grades.total(u.cacheRead > 0 || u.input > 0)
	masked := maskUserKey(u.key)
	var fragmentShare any
	if u.sessions > 0 {
		fragmentShare = round4(float64(u.fragments) / float64(u.sessions))
	}
	return map[string]any{
		"key":                 u.key,
		"userKey":             masked,
		"user_key":            masked,
		"userName":            name,
		"user_name":           name,
		"sessions":            u.sessions,
		"requests":            u.requests,
		"automation":          u.sessions > 0 && u.automationSessions == u.sessions,
		"automationSessions":  u.automationSessions,
		"automation_sessions": u.automationSessions,
		"tokens":              tokens,
		"cacheRead":           u.cacheRead,
		"cache_read":          u.cacheRead,
		"cacheRate":           ptrValue(cacheRate),
		"cache_rate":          ptrValue(cacheRate),
		"newInputPerTurn":     ptrValue(newInput),
		"new_input_per_turn":  ptrValue(newInput),
		"failRate":            ptrValue(failRate),
		"fail_rate":           ptrValue(failRate),
		"toolCalls":           u.toolCalls,
		"tool_calls":          u.toolCalls,
		"edits":               u.edits,
		"files":               u.files,
		"netLines":            u.netLines,
		"net_lines":           u.netLines,
		"fragments":           u.fragments,
		"fragmentShare":       fragmentShare,
		"fragment_share":      fragmentShare,
		"firstSeen":           u.firstSeen,
		"first_seen":          u.firstSeen,
		"lastSeen":            u.lastSeen,
		"last_seen":           u.lastSeen,
		"grade":               grade,
		"gradeLabel":          label,
		"grades":              grades.values(),
	}
}

func summarizeSessions(views []sessionView, userCount int) map[string]any {
	var requests, input, output, cacheRead int64
	var toolCalls, edits, files, netLines, errors int64
	var fragments, autoSessions, autoRequests, autoFragments int64
	for i := range views {
		a := views[i].agg
		requests += a.requests
		input += a.input
		output += a.output
		cacheRead += a.cacheRead
		toolCalls += a.toolCalls
		edits += a.edits
		files += a.files
		netLines += a.linesAdd - a.linesDel
		errors += a.errors
		if a.requests > 0 && a.requests <= fragmentMax {
			fragments++
			if views[i].auto {
				autoFragments++
			}
		}
		if views[i].auto {
			autoSessions++
			autoRequests += a.requests
		}
	}
	cacheRate := ratioPtr(cacheRead, cacheRead+input)
	newInput := perTurnPtr(input, input, requests)
	failRate := ratioPtr(errors, toolCalls)
	gradeSet := sessGrades{
		CacheRate: gradeCacheRate(cacheRate),
		FailRate:  gradeFailRate(failRate),
		NewInput:  gradeNewInput(newInput),
	}
	grade, label := gradeSet.total(cacheRead > 0 || input > 0)
	var fragmentShare any
	if len(views) > 0 {
		fragmentShare = round4(float64(fragments) / float64(len(views)))
	}
	return map[string]any{
		"users":                userCount,
		"sessions":             len(views),
		"requests":             requests,
		"tokens":               input + output,
		"cache_read":           cacheRead,
		"cacheRead":            cacheRead,
		"cache_rate":           ptrValue(cacheRate),
		"cacheRate":            ptrValue(cacheRate),
		"new_input_per_turn":   ptrValue(newInput),
		"newInputPerTurn":      ptrValue(newInput),
		"fail_rate":            ptrValue(failRate),
		"failRate":             ptrValue(failRate),
		"tool_calls":           toolCalls,
		"toolCalls":            toolCalls,
		"edits":                edits,
		"files":                files,
		"net_lines":            netLines,
		"netLines":             netLines,
		"fragments":            fragments,
		"fragment_share":       fragmentShare,
		"fragmentShare":        fragmentShare,
		"automation_sessions":  autoSessions,
		"automationSessions":   autoSessions,
		"automation_requests":  autoRequests,
		"automationRequests":   autoRequests,
		"automation_fragments": autoFragments,
		"automationFragments":  autoFragments,
		"human_sessions":       int64(len(views)) - autoSessions,
		"humanSessions":        int64(len(views)) - autoSessions,
		"human_requests":       requests - autoRequests,
		"humanRequests":        requests - autoRequests,
		"human_fragments":      fragments - autoFragments,
		"humanFragments":       fragments - autoFragments,
		"grade":                grade,
		"gradeLabel":           label,
		"grades":               gradeSet.values(),
	}
}

// ───────────────────────────── 入口 ─────────────────────────────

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

	notes := []string{
		"数据源：usage_session（token/缓存）、tool_events（工具调用/失败/文件净产出）、usage_daily（总量）；工具明细保留 90 天。",
		"没有工具事件的会话，tool_calls/errors/files/net_lines/fail_rate/project 为 null（不补 0、不猜项目）。",
		"会话名来自服务端本机 Claude/Codex 会话文件（CC_CLAUDE_PROJECTS_DIR / CC_CODEX_DIR，可选）；未找到时 title 为空。",
	}
	userKeys := sessionUserKeys(cfg, userParam)
	if userParam != "" && len(userKeys) == 0 {
		writeJSON(w, http.StatusOK, s.sessionsPayload(cfg, ctx, from, to, nil, nil, nil, limit, notes))
		return
	}

	svc, err := s.productionService()
	if err != nil {
		s.log.Error("sessions production service", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read production settings")
		return
	}
	fileTools, err := svc.CodeFileTools(ctx)
	if err != nil {
		s.log.Error("sessions file tools", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read production settings")
		return
	}

	scope := store.SessionScope{
		From: from, To: to,
		ProfileWhere: profileWhere, ProfileBinds: profileBinds,
		FileTools: fileTools, DocExts: production.DocExts,
	}
	if userParam != "" {
		scope.UserKeys = userKeys
	}
	usage, err := s.store.SessionUsageRows(ctx, scope)
	if err != nil {
		s.log.Error("sessions usage", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read sessions")
		return
	}
	tools, err := s.store.SessionToolStats(ctx, scope)
	if err != nil {
		s.log.Error("sessions tools", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read session tools")
		return
	}
	fileRows, err := s.store.SessionFileRows(ctx, scope)
	if err != nil {
		s.log.Error("sessions files", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read session files")
		return
	}
	totals, err := s.store.UsageTotalsByUser(ctx, scope)
	if err != nil {
		s.log.Error("sessions totals", "err", err)
		writeError(w, http.StatusInternalServerError, "sessions_failed", "failed to read usage totals")
		return
	}

	// 项目归属：把文件编辑行归一化 user key 后交给 production 聚类。
	edits := make([]production.SessionFileEdit, 0, len(fileRows))
	for _, f := range fileRows {
		edits = append(edits, production.SessionFileEdit{
			UserKey:  normalizeSessionKey(cfg, f.UserKey),
			Session:  f.Session,
			Path:     f.Path,
			LinesAdd: f.LinesAdd,
			LinesDel: f.LinesDel,
		})
	}
	projects := production.SessionProjectLabels(edits)

	byKey := foldSessions(cfg, usage, tools)
	views := make([]sessionView, 0, len(byKey))
	for key, a := range byKey {
		if p, ok := projects[key]; ok {
			a.project, a.hasProject = p, true
		}
		views = append(views, decorateSession(cfg, a))
	}
	sort.SliceStable(views, func(i, j int) bool {
		if views[i].agg.lastSeen != views[j].agg.lastSeen {
			return views[i].agg.lastSeen > views[j].agg.lastSeen
		}
		if views[i].agg.userKey != views[j].agg.userKey {
			return views[i].agg.userKey < views[j].agg.userKey
		}
		return views[i].agg.session < views[j].agg.session
	})

	// 用户聚合：按原始 key（折叠后）分组。
	usersByKey := map[string]*userAgg{}
	userOrder := make([]*userAgg, 0, 8)
	for i := range views {
		key := views[i].agg.userKey
		u := usersByKey[key]
		if u == nil {
			u = &userAgg{key: key}
			usersByKey[key] = u
			userOrder = append(userOrder, u)
		}
		u.add(views[i])
	}
	sort.SliceStable(userOrder, func(i, j int) bool {
		if userOrder[i].requests != userOrder[j].requests {
			return userOrder[i].requests > userOrder[j].requests
		}
		return userOrder[i].lastSeen > userOrder[j].lastSeen
	})

	writeJSON(w, http.StatusOK, s.sessionsPayload(cfg, ctx, from, to, views, userOrder, totals, limit, notes))
}

// sessionUserKeys expands a drill-down user into every key that may hold rows:
// the raw key, masked forms, the legacy 12-char stub, and for a long raw key
// its own stub (legacy rows were written with the truncated key).
func sessionUserKeys(cfg *config.Config, raw string) []string {
	keys := miscResolveUserKeys(cfg, raw)
	if raw == "" {
		return keys
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(keys)+1)
	add := func(k string) {
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	for _, k := range keys {
		add(k)
		if len(k) > 12 {
			add(k[:12])
		}
	}
	return out
}

func (s *Server) sessionsPayload(cfg *config.Config, ctx context.Context, from, to string,
	views []sessionView, users []*userAgg, totals []store.UsageTotalRow, limit int, notes []string) map[string]any {

	// 上限：旧版 clamp(limit,1,500)，超出部分标记 truncated。
	shown := len(views)
	if limit > 0 && shown > limit {
		shown = limit
	}
	names := map[string]string{}
	nameOf := func(key string) string {
		if name, ok := names[key]; ok {
			return name
		}
		name := miscUserName(ctx, s, cfg, key)
		names[key] = name
		return name
	}
	sessionRows := make([]map[string]any, 0, shown)
	sessIDs := make([]string, 0, shown)
	for i := 0; i < shown; i++ {
		v := views[i]
		m := v.json()
		m["userName"] = nameOf(v.agg.userKey)
		m["user_name"] = m["userName"]
		if id, ok := m["session"].(string); ok && id != "" {
			sessIDs = append(sessIDs, id)
		}
		sessionRows = append(sessionRows, m)
	}
	if titles := s.titles.Lookup(sessIDs); len(titles) > 0 {
		for _, row := range sessionRows {
			if id, ok := row["session"].(string); ok {
				if title, hit := titles[id]; hit {
					row["title"] = title
				}
			}
		}
	}

	userRows := make([]map[string]any, 0, len(users))
	for _, u := range users {
		userRows = append(userRows, u.json(cfg, ctx, s, nameOf(u.key)))
	}
	summary := summarizeSessions(views, len(users))

	var totalReq, totalTokens int64
	for _, t := range totals {
		totalReq += t.Requests
		totalTokens += t.Tokens
	}
	var attrReq, attrTokens int64
	for i := range views {
		attrReq += views[i].agg.requests
		attrTokens += views[i].agg.input + views[i].agg.output
	}
	unattributed := map[string]any{
		"requests": maxInt64(0, totalReq-attrReq),
		"tokens":   maxInt64(0, totalTokens-attrTokens),
	}

	rangeLabel := from + "~" + to
	note := strings.Join(notes, " ")
	if shown < len(views) {
		notes = append(notes, "会话数超过 limit，仅返回最近 "+strconv.Itoa(shown)+" 条。")
		note = strings.Join(notes, " ")
	}
	return map[string]any{
		"from":         from,
		"to":           to,
		"range":        rangeLabel,
		"summary":      summary,
		"users":        userRows,
		"sessions":     sessionRows,
		"items":        sessionRows,
		"rows":         sessionRows,
		"truncated":    shown < len(views),
		"limit":        limit,
		"totals":       map[string]any{"requests": totalReq, "tokens": totalTokens},
		"attributed":   map[string]any{"requests": attrReq, "tokens": attrTokens},
		"unattributed": unattributed,
		"thresholds":   legacyThresholds,
		"note":         note,
		"notes":        notes,
		"generatedAt":  s.now().UTC().Format(time.RFC3339Nano),
	}
}
