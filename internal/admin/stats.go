package admin

import (
	"context"

	"database/sql"
	"fmt"
	"golang.org/x/sync/errgroup"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/quota"
)

// Section keys accepted by GET /api/stats, mirroring the legacy handler so the
// dashboard can lazily load one workspace at a time.
var statsSectionKeys = map[string][]string{
	"overview":             {"users", "daily", "models", "hourly", "dailyModels", "dailyClients", "hourlyModels", "profileDaily", "profiles", "profileView", "protocolView", "upstream", "egress"},
	"profile-daily-models": {"profiles", "profileDailyModels"},
	"users":                {"users", "daily", "profileDaily", "profiles", "userQuotaMatrix", "userQuotas", "userQuotaEff", "profileQuota", "profileView", "protocolView"},
	"clients":              {"users", "dailyClients", "profileView", "protocolView"},
	"detail":               {"users", "daily", "profileView", "protocolView"},
	"profiles":             {"profiles", "profileSummaries", "profileDaily", "profileView", "protocolView"},
	"rates":                {"profiles", "modelRateBoard", "profileView", "protocolView"},
	"errors":               {"errors", "profileView", "protocolView"},
}

type statsUser struct {
	Name                string `json:"name"`
	TotalInputTokens    int64  `json:"totalInputTokens"`
	TotalOutputTokens   int64  `json:"totalOutputTokens"`
	TotalRequests       int64  `json:"totalRequests"`
	CacheCreationTokens int64  `json:"cacheCreationTokens"`
	CacheReadTokens     int64  `json:"cacheReadTokens"`
	LastActive          string `json:"lastActive,omitempty"`
}

type statsDaily struct {
	InputTokens         int64 `json:"inputTokens"`
	OutputTokens        int64 `json:"outputTokens"`
	Requests            int64 `json:"requests"`
	CacheCreationTokens int64 `json:"cacheCreationTokens"`
	CacheReadTokens     int64 `json:"cacheReadTokens"`
}

type statsModelTokens struct {
	Tokens   int64 `json:"tokens,omitempty"`
	Requests int64 `json:"requests"`
}

type statsHourly struct {
	Requests            int64 `json:"requests"`
	InputTokens         int64 `json:"inputTokens"`
	OutputTokens        int64 `json:"outputTokens"`
	CacheCreationTokens int64 `json:"cacheCreationTokens"`
	CacheReadTokens     int64 `json:"cacheReadTokens"`
}

type statsModelDay struct {
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
	Requests     int64 `json:"requests"`
}

type statsError struct {
	ID         int64  `json:"id"`
	Time       string `json:"time"`
	User       string `json:"user"`
	StatusCode int64  `json:"statusCode"`
	Error      string `json:"error"`
	Path       string `json:"path"`
	Model      string `json:"model"`
}

type statsQuotaCell struct {
	Limit        int64   `json:"limit"`
	Used         int64   `json:"used"`
	Remaining    int64   `json:"remaining"`
	Pct          int64   `json:"pct"`
	Bonus        int64   `json:"bonus"`
	ResetApplied bool    `json:"resetApplied"`
	RawUsed      int64   `json:"rawUsed"`
	Rate         float64 `json:"rate"`
	Source       string  `json:"source"`
	PoolLabel    string  `json:"poolLabel"`
	PoolProfiles int     `json:"poolProfiles"`
}

// handleStats serves GET /api/stats. The payload mirrors the legacy shapes so
// the Vue dashboard can be ported without a translation layer.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	cfg := s.cfg.Current()
	now := s.now()
	q := r.URL.Query()
	profileParam := strings.TrimSpace(q.Get("profile"))
	if profileParam == "" {
		profileParam = "all"
	}
	section := strings.TrimSpace(q.Get("section"))
	if section != "" {
		if _, ok := statsSectionKeys[section]; !ok {
			writeError(w, http.StatusBadRequest, "bad_section", "unknown stats section: "+section)
			return
		}
	}
	protocol := strings.TrimSpace(q.Get("protocol"))
	protoSuffixes, protoView, ok := statsProtocolFilter(cfg, protocol)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_protocol", "protocol must be anthropic or responses")
		return
	}
	wideFloor := hourlyChartFloor(now)
	if start := strings.TrimSpace(q.Get("start")); statsDateRe.MatchString(start) {
		wideFloor = start
	}
	endDate := ""
	if end := strings.TrimSpace(q.Get("end")); statsDateRe.MatchString(end) {
		endDate = end
	}
	userKey := strings.TrimSpace(q.Get("user"))
	if userKey == "all" {
		userKey = ""
	}

	data := map[string]any{
		"generatedAt": now.UTC().Format(time.RFC3339Nano),
		"egress":      map[string]any{},
	}
	var suffixFilter []string // nil = all profiles
	if profileParam == "all" {
		suffixFilter = protoSuffixes
		data["profileView"] = "all"
		data["protocolView"] = protoView
	} else {
		profile, ok := statsResolveProfile(cfg, profileParam)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("Unknown profile suffix %q", profileParam)})
			return
		}
		suffixFilter = []string{profileSuffix(profile)}
		data["profileView"] = profileName(profile)
		data["profileSuffix"] = profileSuffix(profile)
		data["upstream"] = sanitizeUpstream(profile.Upstream)
		poolName, pool := resolvePool(cfg, profile)
		data["quotaPool"] = poolName
		data["profileQuota"] = poolLimit(pool)
	}

	needs := statsNeedsFor(section)
	allowQuotas := section == "" || section == "users"
	wantPDM := section == "" || section == "profile-daily-models"

	ctx := r.Context()
	var (
		agg          map[string]any
		aggErr       error
		pd           map[string]map[string]statsDaily
		pdm          map[string]map[string]map[string]statsModelDay
		pdErr        error
		hm           map[string]map[string]map[string]statsModelDay
		hmErr        error
		matrix       map[string]any
		userQuotas   map[string]int64
		userQuotaEff map[string]map[string]any
		summary      []map[string]any
		rateBoard    []map[string]any
	)
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(4)
	group.Go(func() error {
		agg, aggErr = s.aggregateStats(gctx, statsFilter{suffixFilter: suffixFilter, userKey: userKey, from: wideFloor, to: endDate}, needs)
		return nil
	})
	if section == "" || section == "overview" {
		group.Go(func() error {
			hm, hmErr = s.hourlyModels(gctx, statsFilter{suffixFilter: suffixFilter, userKey: userKey, from: hourlyChartFloor(now), to: endDate})
			return nil
		})
	}
	needPD := section == "" || section == "overview" || section == "users" || section == "profiles" || wantPDM
	if needPD {
		group.Go(func() error {
			pd, pdm, pdErr = s.profileDaily(gctx, statsFilter{suffixFilter: suffixFilter, userKey: userKey, from: wideFloor, to: endDate}, wantPDM)
			return nil
		})
	}
	if allowQuotas {
		group.Go(func() error {
			if profileParam != "all" {
				profile, _ := statsResolveProfile(cfg, profileParam)
				userQuotas, userQuotaEff = s.singleProfileQuotas(gctx, cfg, profile)
			} else {
				matrix = s.quotaMatrix(gctx, cfg, now)
			}
			return nil
		})
	}
	if section == "" || section == "profiles" {
		group.Go(func() error {
			summary = s.profileSummaries(gctx, cfg, now)
			return nil
		})
	}
	if section == "" || section == "rates" {
		group.Go(func() error {
			rateBoard = s.modelRateBoard(gctx, cfg, now)
			return nil
		})
	}
	_ = group.Wait()
	if aggErr != nil {
		s.log.Error("stats aggregate", "err", aggErr)
		writeError(w, http.StatusInternalServerError, "stats_failed", "failed to aggregate usage")
		return
	}
	for k, v := range agg {
		data[k] = v
	}
	if allowQuotas {
		if profileParam != "all" {
			data["userQuotas"], data["userQuotaEff"] = userQuotas, userQuotaEff
		} else if matrix != nil {
			data["userQuotaMatrix"] = matrix
		}
	}
	data["profiles"] = listProfilesData(cfg)
	if summary != nil {
		data["profileSummaries"] = summary
	}
	if rateBoard != nil {
		data["modelRateBoard"] = rateBoard
	}
	if hmErr != nil {
		s.log.Warn("stats hourly models", "err", hmErr)
	} else if hm != nil {
		data["hourlyModels"] = hm
	}
	if pdErr != nil {
		s.log.Warn("stats profile daily", "err", pdErr)
	} else if pd != nil {
		data["profileDaily"] = pd
		if wantPDM && pdm != nil {
			data["profileDailyModels"] = pdm
		}
	}

	if section != "" {
		keep := statsSectionKeys[section]
		allowed := make(map[string]bool, len(keep))
		for _, k := range keep {
			allowed[k] = true
		}
		for k := range data {
			if !allowed[k] {
				delete(data, k)
			}
		}
	}
	w.Header().Set("Server-Timing", fmt.Sprintf("stats;dur=%.1f", float64(time.Since(started).Microseconds())/1000))
	writeJSON(w, http.StatusOK, data)
}

var statsDateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// hourlyChartFloor mirrors lib/stats.mjs: Jan 1 of the Beijing year minus 14
// days, absorbing the cross-year week window.
func hourlyChartFloor(now time.Time) string {
	y := biztime.In(now).Year()
	return time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -14).Format("2006-01-02")
}

// aggregateStats runs the same GROUP BY queries as the legacy reader. A nil
// suffixFilter means "all profiles"; an empty non-nil slice matches nothing.
type statsNeeds struct {
	users        bool
	daily        bool
	models       bool
	hourly       bool
	dailyModels  bool
	clients      bool
	hourlyByUser bool
	errors       bool
}

// statsNeedsFor avoids running every aggregate query when a workspace only
// needs one slice of the snapshot; the legacy endpoint always computed all of
// them, which multiplied remote-DB round trips per page.
func statsNeedsFor(section string) statsNeeds {
	all := statsNeeds{true, true, true, true, true, true, true, true}
	switch section {
	case "":
		return all
	case "overview":
		return statsNeeds{users: true, daily: true, models: true, hourly: true, dailyModels: true, clients: true}
	case "users":
		return statsNeeds{users: true, daily: true}
	case "clients":
		return statsNeeds{users: true, clients: true}
	case "detail":
		return statsNeeds{users: true, daily: true}
	case "profiles":
		return statsNeeds{}
	case "rates":
		return statsNeeds{}
	case "errors":
		return statsNeeds{errors: true}
	case "profile-daily-models":
		return statsNeeds{}
	}
	return all
}

func (s *Server) aggregateStats(ctx context.Context, filter statsFilter, needs statsNeeds) (map[string]any, error) {
	out := map[string]any{
		// 24h 图表桶宽：15 分钟（前端据此区分新版 96 槽与旧版半小时数据）。
		"bucketMinutes": biztime.QuarterHourMinutes,
		"users":         map[string]statsUser{},
		"daily":         map[string]map[string]statsDaily{},
		"models":        map[string]statsModelTokens{},
		"hourly":        map[string]map[string]statsHourly{},
		"dailyModels":   map[string]map[string]map[string]statsModelDay{},
		"dailyClients":  map[string]map[string]map[string]statsModelDay{},
		"dailyHourly":   map[string]map[string]map[string]statsHourly{},
		"errors":        []statsError{},
	}
	where, binds, skip := statsWhereFilter(filter)
	if skip {
		return out, nil
	}
	q := func(sqlText, extraCond string, extraArgs ...any) *sql.Rows {
		preds := []string{}
		args := []any{}
		if where != "" {
			preds = append(preds, where)
			args = append(args, binds...)
		}
		if extraCond != "" {
			preds = append(preds, extraCond)
			args = append(args, extraArgs...)
		}
		repl := ""
		if len(preds) > 0 {
			repl = "WHERE " + strings.Join(preds, " AND ")
		}
		full := s.d.Rebind(strings.Replace(sqlText, "__WHERE__", repl, 1))
		rows, err := s.db.QueryContext(ctx, full, args...)
		if err != nil {
			s.log.Warn("stats query failed", "err", err)
			return nil
		}
		return rows
	}

	if needs.users {
		if rows := q(`SELECT user_key, COALESCE(MAX((SELECT name FROM users u WHERE u.user_key = usage_daily.user_key AND u.profile = usage_daily.profile)), ''), SUM(input_tokens), SUM(output_tokens), SUM(requests), SUM(cache_creation), SUM(cache_read), COALESCE(MAX((SELECT NULLIF(u.last_active, '') FROM users u WHERE u.user_key = usage_daily.user_key AND u.profile = usage_daily.profile)), '') FROM usage_daily __WHERE__ GROUP BY user_key`, "", nil...); rows != nil {
			for rows.Next() {
				var key, name, last string
				var ti, to, tr, cc, cr int64
				var lastNull sql.NullString
				if err := rows.Scan(&key, &name, &ti, &to, &tr, &cc, &cr, &lastNull); err != nil {
					break
				}
				last = lastNull.String
				_ = last
				out["users"].(map[string]statsUser)[maskUserKey(key)] = statsUser{Name: name, TotalInputTokens: ti, TotalOutputTokens: to, TotalRequests: tr, CacheCreationTokens: cc, CacheReadTokens: cr, LastActive: lastNull.String}
			}
			rows.Close()
		}

	}
	if needs.daily {
		if rows := q(`SELECT date, user_key, SUM(input_tokens), SUM(output_tokens), SUM(requests), SUM(cache_creation), SUM(cache_read) FROM usage_daily __WHERE__ GROUP BY date, user_key`, "", nil...); rows != nil {
			daily := out["daily"].(map[string]map[string]statsDaily)
			for rows.Next() {
				var date, key string
				var ti, to, tr, cc, cr int64
				if err := rows.Scan(&date, &key, &ti, &to, &tr, &cc, &cr); err != nil {
					break
				}
				mk := maskUserKey(key)
				if daily[date] == nil {
					daily[date] = map[string]statsDaily{}
				}
				daily[date][mk] = statsDaily{InputTokens: ti, OutputTokens: to, Requests: tr, CacheCreationTokens: cc, CacheReadTokens: cr}
			}
			rows.Close()
		}

	}
	if needs.models {
		if rows := q(`SELECT model, SUM(input_tokens + output_tokens), SUM(requests) FROM usage_daily_model __WHERE__ GROUP BY model`, "", nil...); rows != nil {
			models := out["models"].(map[string]statsModelTokens)
			for rows.Next() {
				var model string
				var tokens, reqs int64
				if err := rows.Scan(&model, &tokens, &reqs); err != nil {
					break
				}
				models[model] = statsModelTokens{Tokens: tokens, Requests: reqs}
			}
			rows.Close()
		}

	}
	if needs.hourly {
		if rows := q(`SELECT date, hour, SUM(requests), SUM(input_tokens), SUM(output_tokens), SUM(cache_creation), SUM(cache_read) FROM usage_daily_hourly __WHERE__ GROUP BY date, hour`, "", nil...); rows != nil {
			hourly := out["hourly"].(map[string]map[string]statsHourly)
			count := 0
			_ = count
			for rows.Next() {
				var date, hour string
				var rq, ti, to, cc, cr int64
				if err := rows.Scan(&date, &hour, &rq, &ti, &to, &cc, &cr); err != nil {
					break
				}
				if hourly[date] == nil {
					hourly[date] = map[string]statsHourly{}
				}
				hourly[date][hour] = statsHourly{Requests: rq, InputTokens: ti, OutputTokens: to, CacheCreationTokens: cc, CacheReadTokens: cr}
			}
			rows.Close()
		}

	}
	if needs.dailyModels {
		if rows := q(`SELECT date, user_key, model, SUM(input_tokens), SUM(output_tokens), SUM(requests) FROM usage_daily_model __WHERE__ GROUP BY date, user_key, model`, "", nil...); rows != nil {
			dm := out["dailyModels"].(map[string]map[string]map[string]statsModelDay)
			for rows.Next() {
				var date, key, model string
				var ti, to, tr int64
				if err := rows.Scan(&date, &key, &model, &ti, &to, &tr); err != nil {
					break
				}
				mk := maskUserKey(key)
				if dm[date] == nil {
					dm[date] = map[string]map[string]statsModelDay{}
				}
				if dm[date][mk] == nil {
					dm[date][mk] = map[string]statsModelDay{}
				}
				dm[date][mk][model] = statsModelDay{InputTokens: ti, OutputTokens: to, Requests: tr}
			}
			rows.Close()
		}

	}
	if needs.clients {
		if rows := q(`SELECT date, user_key, client, SUM(input_tokens), SUM(output_tokens), SUM(requests) FROM usage_daily_client __WHERE__ GROUP BY date, user_key, client`, "", nil...); rows != nil {
			dc := out["dailyClients"].(map[string]map[string]map[string]statsModelDay)
			for rows.Next() {
				var date, key, client string
				var ti, to, tr int64
				if err := rows.Scan(&date, &key, &client, &ti, &to, &tr); err != nil {
					break
				}
				mk := maskUserKey(key)
				if dc[date] == nil {
					dc[date] = map[string]map[string]statsModelDay{}
				}
				if dc[date][mk] == nil {
					dc[date][mk] = map[string]statsModelDay{}
				}
				dc[date][mk][client] = statsModelDay{InputTokens: ti, OutputTokens: to, Requests: tr}
			}
			rows.Close()
		}

	}
	if needs.hourlyByUser {
		if rows := q(`SELECT date, user_key, hour, SUM(requests), SUM(input_tokens), SUM(output_tokens), SUM(cache_creation), SUM(cache_read) FROM usage_daily_hourly __WHERE__ GROUP BY date, user_key, hour`, "", nil...); rows != nil {
			dh := out["dailyHourly"].(map[string]map[string]map[string]statsHourly)
			for rows.Next() {
				var date, key, hour string
				var rq, ti, to, cc, cr int64
				if err := rows.Scan(&date, &key, &hour, &rq, &ti, &to, &cc, &cr); err != nil {
					break
				}
				mk := maskUserKey(key)
				if dh[date] == nil {
					dh[date] = map[string]map[string]statsHourly{}
				}
				if dh[date][mk] == nil {
					dh[date][mk] = map[string]statsHourly{}
				}
				dh[date][mk][hour] = statsHourly{Requests: rq, InputTokens: ti, OutputTokens: to, CacheCreationTokens: cc, CacheReadTokens: cr}
			}
			rows.Close()
		}

	}
	if needs.errors {
		errPreds := []string{}
		errArgs := []any{}
		if where != "" {
			errPreds = append(errPreds, strings.ReplaceAll(where, "date", "substr(time,1,10)"))
			errArgs = append(errArgs, binds...)
		}
		errSQL := `SELECT id, time, user_name, status_code, error, path, model FROM errors`
		if len(errPreds) > 0 {
			errSQL += " WHERE " + strings.Join(errPreds, " AND ")
		}
		errSQL += ` ORDER BY id DESC LIMIT 200`
		if rows, err := s.db.QueryContext(ctx, s.d.Rebind(errSQL), errArgs...); err == nil {
			errs := out["errors"].([]statsError)
			for rows.Next() {
				var e statsError
				var id int64
				var ts sql.NullString
				if err := rows.Scan(&id, &ts, &e.User, &e.StatusCode, &e.Error, &e.Path, &e.Model); err != nil {
					break
				}
				e.ID = id
				e.Time = ts.String
				errs = append(errs, e)
			}
			out["errors"] = errs
			rows.Close()
		} else {
			s.log.Warn("stats errors query", "err", err)
		}
	}
	return out, nil
}

// statsFilter narrows every stats query by profile, user and date window.
type statsFilter struct {
	suffixFilter []string
	userKey      string
	from         string
	to           string
}

// statsWhereFilter builds the shared predicate. A nil suffixFilter means all
// profiles; an empty non-nil slice matches nothing.
func statsWhereFilter(f statsFilter) (where string, binds []any, skip bool) {
	parts := []string{}
	if f.suffixFilter != nil {
		if len(f.suffixFilter) == 0 {
			return "", nil, true
		}
		ph := make([]string, len(f.suffixFilter))
		for i, sfx := range f.suffixFilter {
			ph[i] = "?"
			binds = append(binds, sfx)
		}
		parts = append(parts, "profile IN ("+strings.Join(ph, ",")+")")
	}
	if f.userKey != "" {
		if strings.HasSuffix(f.userKey, "****") {
			parts = append(parts, "user_key LIKE ?")
			binds = append(binds, strings.TrimSuffix(f.userKey, "****")+"%")
		} else {
			parts = append(parts, "user_key = ?")
			binds = append(binds, f.userKey)
		}
	}
	if f.from != "" {
		parts = append(parts, "date >= ?")
		binds = append(binds, f.from)
	}
	if f.to != "" {
		parts = append(parts, "date <= ?")
		binds = append(binds, f.to)
	}
	return strings.Join(parts, " AND "), binds, false
}

func maskUserKey(key string) string {
	if len(key) <= 8 {
		return key + "****"
	}
	return key[:8] + "****"
}

func profileName(p *config.Profile) string {
	if p.Name != "" {
		return p.Name
	}
	return p.Suffix
}

func profileSuffix(p *config.Profile) string {
	if p.Suffix != "" {
		return p.Suffix
	}
	return p.Name
}

func statsResolveProfile(cfg *config.Config, param string) (*config.Profile, bool) {
	if p, ok := cfg.ProfileBySuffix(param); ok {
		return p, true
	}
	if p, ok := cfg.ProfileBySuffix(strings.TrimSpace(param)); ok {
		return p, true
	}
	return nil, false
}

func statsProtocolFilter(cfg *config.Config, protocol string) ([]string, string, bool) {
	protocol = strings.TrimSpace(protocol)
	switch protocol {
	case "":
		return nil, "", true
	case "anthropic", "responses":
	default:
		return nil, "", false
	}
	suffixes := []string{}
	for _, p := range sortedProfiles(cfg) {
		if string(p.Protocol) == protocol {
			suffixes = append(suffixes, profileSuffix(p))
		}
	}
	sort.Strings(suffixes)
	return suffixes, protocol, true
}

func resolvePool(cfg *config.Config, p *config.Profile) (string, *config.QuotaPool) {
	if p.QuotaPool != "" {
		if pool, ok := cfg.QuotaPools[p.QuotaPool]; ok {
			return p.QuotaPool, pool
		}
		return p.QuotaPool, nil
	}
	name := strings.TrimSpace(profileName(p))
	pool, ok := cfg.QuotaPools[name]
	if !ok {
		return name, nil
	}
	return name, pool
}

func poolLimit(pool *config.QuotaPool) int64 {
	if pool == nil || pool.DailyTokenLimit == nil {
		return 0
	}
	return *pool.DailyTokenLimit
}

func poolSuffixes(cfg *config.Config, poolName string) []string {
	out := []string{}
	for _, p := range sortedProfiles(cfg) {
		name, _ := resolvePool(cfg, p)
		if name == poolName {
			out = append(out, profileSuffix(p))
		}
	}
	sort.Strings(out)
	return out
}

// singleProfileQuotas returns the masked user quota maps for one profile view.
func (s *Server) singleProfileQuotas(ctx context.Context, cfg *config.Config, p *config.Profile) (map[string]int64, map[string]map[string]any) {
	limits := map[string]int64{}
	eff := map[string]map[string]any{}
	poolName, pool := resolvePool(cfg, p)
	_ = poolName
	for key, u := range p.Users {
		if u == nil || u.Disabled {
			continue
		}
		limit := int64(0)
		if u.DailyTokenLimit > 0 {
			limit = u.DailyTokenLimit
		} else if pool != nil {
			limit = userPoolLimit(pool, key)
			if limit <= 0 {
				limit = poolLimit(pool)
			}
		}
		if limit <= 0 {
			continue
		}
		mk := maskUserKey(key)
		limits[mk] = limit
	}
	if len(limits) == 0 {
		return nil, nil
	}
	// used per masked key from usage_daily (weighted tokens), current Beijing day.
	today := biztime.Date(s.now())
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(`SELECT user_key, SUM(weighted_tokens) FROM usage_daily WHERE date = ? GROUP BY user_key`), today)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var key string
			var used int64
			if rows.Scan(&key, &used) == nil {
				mk := maskUserKey(key)
				limit, ok := limits[mk]
				if !ok {
					continue
				}
				remaining := limit - used
				if remaining < 0 {
					remaining = 0
				}
				eff[mk] = map[string]any{"limit": limit, "used": used, "remaining": remaining}
			}
		}
	}
	return limits, eff
}

func userPoolLimit(pool *config.QuotaPool, key string) int64 {
	if pool == nil {
		return 0
	}
	if u, ok := pool.Users[key]; ok && u != nil && u.DailyTokenLimit != nil && *u.DailyTokenLimit > 0 {
		return *u.DailyTokenLimit
	}
	return 0
}

// quotaMatrix builds the per-user × per-pool matrix for the all-profiles view.
func (s *Server) quotaMatrix(ctx context.Context, cfg *config.Config, now time.Time) map[string]any {
	matrix := map[string]map[string]statsQuotaCell{}
	pools := []map[string]any{}
	today := biztime.Date(now)
	poolNames := make([]string, 0, len(cfg.QuotaPools))
	for name := range cfg.QuotaPools {
		poolNames = append(poolNames, name)
	}
	sort.Strings(poolNames)
	for _, poolName := range poolNames {
		pool := cfg.QuotaPools[poolName]
		if pool == nil {
			continue
		}
		members := poolSuffixes(cfg, poolName)
		if len(members) == 0 {
			continue
		}
		usage := s.poolUsageByUser(ctx, today, members)
		ops := s.quotaOpsByUser(ctx, poolName, today)
		profiles := []string{}
		protocol := ""
		billingType := ""
		for _, p := range sortedProfiles(cfg) {
			name, _ := resolvePool(cfg, p)
			if name == poolName {
				profiles = append(profiles, profileName(p))
				if protocol == "" {
					protocol = string(p.Protocol)
				}
				if billingType == "" {
					billingType = string(p.BillingType)
				}
			}
		}
		for _, p := range sortedProfiles(cfg) {
			name, _ := resolvePool(cfg, p)
			if name != poolName {
				continue
			}
			for key, u := range p.Users {
				if u == nil || u.Disabled {
					continue
				}
				// 点数计费成员不参与额度池：个人额度由点数预算控制，
				// 这里不再生成额度池单元格，避免后台显示误导性的占用比例。
				if pointsMemberForKey(cfg, key) {
					continue
				}
				limit := u.DailyTokenLimit
				if limit <= 0 {
					limit = userPoolLimit(pool, key)
				}
				if limit <= 0 {
					limit = poolLimit(pool)
				}
				if limit <= 0 {
					continue
				}
				op := ops[key]
				bonus := op.bonus
				used := usage[key] - op.baseline
				if used < 0 {
					used = 0
				}
				limit += bonus
				mk := maskUserKey(key)
				if matrix[mk] == nil {
					matrix[mk] = map[string]statsQuotaCell{}
				}
				pct := int64(0)
				if limit > 0 {
					pct = used * 100 / limit
					if pct > 100 {
						pct = 100
					}
				}
				matrix[mk][poolName] = statsQuotaCell{
					Limit:        limit,
					Used:         used,
					Remaining:    maxInt64(0, limit-used),
					Pct:          pct,
					Bonus:        bonus,
					ResetApplied: op.baseline > 0,
					RawUsed:      used,
					Rate:         1,
					Source:       "额度池配额",
					PoolLabel:    pool.Label,
					PoolProfiles: len(members),
				}
			}
		}
		pools = append(pools, map[string]any{
			"key":         poolName,
			"name":        poolName,
			"label":       pool.Label,
			"billingType": billingType,
			"protocol":    protocol,
			"memberNames": profiles,
			"memberCount": len(profiles),
		})
	}
	return map[string]any{"matrix": matrix, "pools": pools}
}

type poolOp struct {
	bonus    int64
	baseline int64
}

func (s *Server) poolUsageByUser(ctx context.Context, date string, profiles []string) map[string]int64 {
	out := map[string]int64{}
	if len(profiles) == 0 {
		return out
	}
	ph := make([]string, len(profiles))
	args := []any{date}
	for i, p := range profiles {
		ph[i] = "?"
		args = append(args, p)
	}
	q := s.d.Rebind(`SELECT user_key, SUM(weighted_tokens) FROM usage_daily WHERE date = ? AND profile IN (` + strings.Join(ph, ",") + `) GROUP BY user_key`)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var used int64
		if rows.Scan(&key, &used) == nil {
			out[key] = used
		}
	}
	return out
}

func (s *Server) quotaOpsByUser(ctx context.Context, pool, date string) map[string]poolOp {
	out := map[string]poolOp{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(`SELECT user_key, bonus, reset_baseline FROM quota_daily_ops WHERE pool = ? AND date = ?`), pool, date)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var bonus, baseline int64
		if rows.Scan(&key, &bonus, &baseline) == nil {
			out[key] = poolOp{bonus: bonus, baseline: baseline}
		}
	}
	return out
}

// hourlyModels loads the 24h per-model chart source (hourlyChartFloor bound).
func (s *Server) hourlyModels(ctx context.Context, filter statsFilter) (map[string]map[string]map[string]statsModelDay, error) {
	out := map[string]map[string]map[string]statsModelDay{}
	where, binds, skip := statsWhereFilter(filter)
	if skip {
		return out, nil
	}
	q := "SELECT date, hour, model, SUM(input_tokens), SUM(output_tokens), SUM(requests) FROM usage_hourly_model " + statsPred(where) + " GROUP BY date, hour, model"
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(q), binds...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var date, hour, model string
		var ti, to, tr int64
		if err := rows.Scan(&date, &hour, &model, &ti, &to, &tr); err != nil {
			return nil, err
		}
		if out[date] == nil {
			out[date] = map[string]map[string]statsModelDay{}
		}
		if out[date][hour] == nil {
			out[date][hour] = map[string]statsModelDay{}
		}
		out[date][hour][model] = statsModelDay{InputTokens: ti, OutputTokens: to, Requests: tr}
	}
	return out, rows.Err()
}

// profileDaily / profileDailyModels power the per-profile stacked charts.
func (s *Server) profileDaily(ctx context.Context, filter statsFilter, includeModels bool) (map[string]map[string]statsDaily, map[string]map[string]map[string]statsModelDay, error) {
	daily := map[string]map[string]statsDaily{}
	dailyModels := map[string]map[string]map[string]statsModelDay{}
	where, binds, skip := statsWhereFilter(filter)
	if skip {
		return daily, dailyModels, nil
	}
	q1 := `SELECT profile, date, SUM(input_tokens), SUM(output_tokens), SUM(requests), SUM(cache_creation), SUM(cache_read) FROM usage_daily __WHERE__ GROUP BY profile, date`
	full1 := strings.Replace(q1, "__WHERE__", statsPred(where), 1)
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(full1), binds...)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var profile, date string
		var ti, to, tr, cc, cr int64
		if err := rows.Scan(&profile, &date, &ti, &to, &tr, &cc, &cr); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if daily[profile] == nil {
			daily[profile] = map[string]statsDaily{}
		}
		daily[profile][date] = statsDaily{InputTokens: ti, OutputTokens: to, Requests: tr, CacheCreationTokens: cc, CacheReadTokens: cr}
	}
	rows.Close()
	if !includeModels {
		return daily, dailyModels, nil
	}

	q2 := `SELECT profile, date, model, SUM(input_tokens), SUM(output_tokens), SUM(requests) FROM usage_daily_model ` + statsPred(where) + ` GROUP BY profile, date, model`
	args := binds
	rows2, err := s.db.QueryContext(ctx, s.d.Rebind(q2), args...)
	if err != nil {
		return daily, nil, err
	}
	defer rows2.Close()
	for rows2.Next() {
		var profile, date, model string
		var ti, to, tr int64
		if err := rows2.Scan(&profile, &date, &model, &ti, &to, &tr); err != nil {
			return daily, nil, err
		}
		if dailyModels[profile] == nil {
			dailyModels[profile] = map[string]map[string]statsModelDay{}
		}
		if dailyModels[profile][date] == nil {
			dailyModels[profile][date] = map[string]statsModelDay{}
		}
		dailyModels[profile][date][model] = statsModelDay{InputTokens: ti, OutputTokens: to, Requests: tr}
	}
	return daily, dailyModels, nil
}

func statsPred(where string) string {
	if where == "" {
		return ""
	}
	return "WHERE " + where
}

// profileSummaries combines config with today's usage per profile.
// groupPos reports whether name is in group and its 1-based position.
func groupPos(group []string, name string) (bool, int) {
	for i, member := range group {
		if member == name {
			return true, i + 1
		}
	}
	return false, 0
}

func (s *Server) profileSummaries(ctx context.Context, cfg *config.Config, now time.Time) []map[string]any {
	today := biztime.Date(now)
	todayTokens := map[string]int64{}
	todayRequests := map[string]int64{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(`SELECT profile, SUM(input_tokens + output_tokens), SUM(requests) FROM usage_daily WHERE date = ? GROUP BY profile`), today)
	if err == nil {
		for rows.Next() {
			var profile string
			var tokens, reqs int64
			if rows.Scan(&profile, &tokens, &reqs) == nil {
				todayTokens[profile] = tokens
				todayRequests[profile] = reqs
			}
		}
		rows.Close()
	}
	lastActive := map[string]string{}
	laRows, err := s.db.QueryContext(ctx, s.d.Rebind(`SELECT profile, MAX(last_active) FROM users GROUP BY profile`))
	if err == nil {
		for laRows.Next() {
			var profile, at string
			if laRows.Scan(&profile, &at) == nil {
				lastActive[profile] = at
			}
		}
		laRows.Close()
	}
	const activeWindow = 5 * time.Minute
	out := []map[string]any{}
	for _, p := range sortedProfiles(cfg) {
		if p == nil {
			continue
		}
		sfx := profileSuffix(p)
		last := lastActive[sfx]
		active := false
		if last != "" {
			if t, err := time.Parse("2006-01-02T15:04:05.000Z", last); err == nil {
				active = now.Sub(t) <= activeWindow
			}
		}
		inflight := 0
		breakerState := "closed"
		cooldown := 0
		if s.runtime != nil {
			inflight, breakerState, cooldown = s.runtime.ProfileRuntime(sfx)
		}
		inGroup, groupOrder := groupPos(cfg.DefaultProfileGroup, profileName(p))
		inRespGroup, respGroupOrder := groupPos(cfg.ResponsesProfileGroup, profileName(p))
		out = append(out, map[string]any{
			"name":                     profileName(p),
			"suffix":                   sfx,
			"protocol":                 string(p.Protocol),
			"isDefault":                p.IsDefault,
			"isResponsesDefault":       p.Protocol == config.ProtocolResponses && p.IsDefault,
			"billingType":              string(p.BillingType),
			"upstream":                 sanitizeUpstream(p.Upstream),
			"userCount":                len(p.Users),
			"pointsEligible":           p.PointsEligible,
			"allowDirectConnect":       p.AllowDirectConnect,
			"pointTags":                p.PointTags,
			"peakHours":                p.PeakHours,
			"peakQuotaRate":            p.PeakQuotaRate,
			"offPeakQuotaRate":         p.OffPeakQuotaRate,
			"modelQuotaRates":          p.ModelQuotaRates,
			"inDefaultGroup":           inGroup,
			"groupOrder":               groupOrder,
			"inResponsesGroup":         inRespGroup,
			"responsesGroupOrder":      respGroupOrder,
			"todayTokens":              todayTokens[sfx],
			"todayRequests":            todayRequests[sfx],
			"lastActive":               last,
			"active":                   active,
			"inflight":                 inflight,
			"breakerState":             breakerState,
			"breakerCooldownRemaining": cooldown,
		})
	}
	return out
}

// sortedProfiles returns config profiles in stable (suffix, name) order.
// Go map iteration is randomised; every API response that mirrors a profile
// list must sort so payloads are byte-stable (ETag/304 caching and a calm UI).
func sortedProfiles(cfg *config.Config) []*config.Profile {
	out := make([]*config.Profile, 0, len(cfg.Profiles))
	for _, p := range cfg.Profiles {
		if p != nil {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		si, sj := profileSuffix(out[i]), profileSuffix(out[j])
		if si != sj {
			return si < sj
		}
		return profileName(out[i]) < profileName(out[j])
	})
	return out
}

// listProfilesData returns the config-only profile listing used by selectors.
func listProfilesData(cfg *config.Config) []map[string]any {
	out := []map[string]any{}
	for _, p := range sortedProfiles(cfg) {
		if p == nil {
			continue
		}
		users := 0
		for _, u := range p.Users {
			if u != nil && !u.Disabled && strings.TrimSpace(u.Key) != "" {
				users++
			}
		}
		out = append(out, map[string]any{
			"name":               profileName(p),
			"suffix":             profileSuffix(p),
			"protocol":           p.Protocol,
			"isDefault":          p.IsDefault,
			"billingType":        p.BillingType,
			"upstream":           p.Upstream,
			"userCount":          users,
			"quotaPool":          p.QuotaPool,
			"pointsEligible":     p.PointsEligible,
			"allowDirectConnect": p.AllowDirectConnect,
			"allowedModels":      p.AllowedModels,
			"peakHours":          p.PeakHours,
			"peakQuotaRate":      p.PeakQuotaRate,
			"offPeakQuotaRate":   p.OffPeakQuotaRate,
			"modelQuotaRates":    p.ModelQuotaRates,
		})
	}
	return out
}

// modelRateBoard lists every model reachable through aliases/rate tables with
// its peak and off-peak quota rate.
func (s *Server) modelRateBoard(ctx context.Context, cfg *config.Config, now time.Time) []map[string]any {
	type row struct {
		peak, offPeak float64
		profiles      []string
	}
	seen := map[string]*row{}
	add := func(model string, p *config.Profile) {
		if strings.TrimSpace(model) == "" {
			return
		}
		r, ok := seen[model]
		if !ok {
			r = &row{}
			seen[model] = r
		}
		peakRate, _ := quota.Rate(p, model, now, nil)
		if peakRate > 0 && (r.peak == 0 || peakRate > r.peak) {
			r.peak = peakRate
		}
		off := p.OffPeakQuotaRate
		if rate, ok := p.ModelQuotaRates[model]; ok {
			off = rate.OffPeak
			if rate.Peak > 0 {
				r.peak = rate.Peak
			}
		}
		if off <= 0 {
			off = 1
		}
		if r.offPeak == 0 {
			r.offPeak = off
		}
		r.profiles = append(r.profiles, profileName(p))
	}
	for _, p := range sortedProfiles(cfg) {
		if p == nil {
			continue
		}
		for _, m := range p.AllowedModels {
			add(m, p)
		}
		for _, m := range p.ModelAliases {
			add(m, p)
		}
		for m := range p.ModelQuotaRates {
			add(m, p)
		}
		for m := range p.PointModelRates {
			add(m, p)
		}
	}
	models := make([]string, 0, len(seen))
	for m := range seen {
		models = append(models, m)
	}
	sort.Strings(models)
	// Today's usage per model (raw/weighted/requests) from the model wide table.
	todayRaw := map[string]int64{}
	todayWeighted := map[string]int64{}
	todayRequests := map[string]int64{}
	if rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		`SELECT model, SUM(input_tokens + output_tokens), SUM(weighted_tokens), SUM(requests) FROM usage_daily_model WHERE date = ? GROUP BY model`), biztime.Date(now)); err == nil {
		for rows.Next() {
			var model string
			var raw, weighted, reqs int64
			if rows.Scan(&model, &raw, &weighted, &reqs) == nil {
				todayRaw[model], todayWeighted[model], todayRequests[model] = raw, weighted, reqs
			}
		}
		rows.Close()
	}
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		r := seen[m]
		peakRate, _ := quota.Rate(firstProfileForModel(cfg, m), m, now, nil)
		rows := make([]map[string]any, 0, len(r.profiles))
		pointPeak := float64(0)
		pointOffPeak := float64(0)
		pointConfigured := false
		for _, p := range sortedProfiles(cfg) {
			if p == nil || !profileHasModel(p, m) {
				continue
			}
			pr := map[string]any{
				"profile":  profileName(p),
				"suffix":   profileSuffix(p),
				"protocol": string(p.Protocol),
				"rate":     peakRate,
				"peak":     r.peak,
				"offPeak":  r.offPeak,
			}
			if rate, ok := p.PointModelRates[m]; ok {
				pr["pointPeak"] = rate.Peak
				pr["pointOffPeak"] = rate.OffPeak
				pr["pointCustom"] = true
				pointConfigured = true
				if rate.Peak > pointPeak {
					pointPeak = rate.Peak
				}
				if rate.OffPeak > pointOffPeak {
					pointOffPeak = rate.OffPeak
				}
			} else {
				pr["pointPeak"] = p.PointPeakRate
				pr["pointOffPeak"] = p.PointOffPeakRate
				pr["pointCustom"] = false
			}
			pr["planPointsFactor"] = p.PointsBillingFactor
			pr["todayRequests"] = int64(0)
			rows = append(rows, pr)
		}
		out = append(out, map[string]any{
			"model":           m,
			"peak":            r.peak,
			"offPeak":         r.offPeak,
			"rate":            peakRate,
			"profiles":        r.profiles,
			"profileRows":     rows,
			"pointPeak":       pointPeak,
			"pointOffPeak":    pointOffPeak,
			"pointConfigured": pointConfigured,
			"todayRaw":        todayRaw[m],
			"todayWeighted":   todayWeighted[m],
			"todayRequests":   todayRequests[m],
		})
	}
	return out
}

func firstProfileForModel(cfg *config.Config, model string) *config.Profile {
	for _, p := range sortedProfiles(cfg) {
		if p != nil && profileHasModel(p, model) {
			return p
		}
	}
	return &config.Profile{}
}

func profileHasModel(p *config.Profile, model string) bool {
	for _, m := range p.AllowedModels {
		if m == model {
			return true
		}
	}
	for _, m := range p.ModelAliases {
		if m == model {
			return true
		}
	}
	if _, ok := p.ModelQuotaRates[model]; ok {
		return true
	}
	if _, ok := p.PointModelRates[model]; ok {
		return true
	}
	return false
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// sanitizeUpstream removes credentials from an upstream URL before exposing
// it in the stats payload (the legacy payload never carried real keys).
func sanitizeUpstream(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	q := u.Query()
	changed := false
	for k := range q {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "key") || strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "password") {
			q.Set(k, "***")
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return u.String()
}
