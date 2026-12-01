// Package member implements the member self-service HTTP API.
//
// It is the Go port of the legacy Node endpoints under /api/my-*, /api/checkin,
// /api/quota-request and /api/my-preferred-profile. Everything here is a thin
// transport layer: authentication resolves a virtual key to a member session,
// the payload builders read from internal/store + internal/config and the
// mutation handlers reuse the existing store methods (no new tables).
//
// Design notes:
//   - Member requests authenticate with the virtual key itself (Bearer /
//     x-api-key / ?key=); there is no admin cookie or CSRF token involved.
//   - Legacy member endpoints returned {"error": "..."} with 400 for business
//     failures and 401/403 for authentication failures. We keep that contract
//     and additionally expose {"ok": false, "reason": "..."} on the mutating
//     endpoints (the task acceptance asks for it).
//   - Every business date is a Beijing calendar date (biztime), matching the
//     rest of the new backend.
package member

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net/http"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
	"cc-team-go/internal/store"
)

// Options wires the member server to the shared runtime objects.
type Options struct {
	Config *config.Manager
	Store  *store.Store
	Logger *slog.Logger
	// InvalidatePreferred drops any routing-side cache for the member after the
	// preferred profile changes. Optional.
	InvalidatePreferred func(userKey string)
}

// Server is the member API mux owner.
type Server struct {
	cfg            *config.Manager
	st             *store.Store
	log            *slog.Logger
	invalidatePref func(userKey string)
}

// New builds a member Server. Config and Store are required.
func New(opts Options) *Server {
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Server{cfg: opts.Config, st: opts.Store, log: log, invalidatePref: opts.InvalidatePreferred}
}

// Handler returns the member API handler (its own ServeMux).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.Register(mux)
	return mux
}

// Register mounts the member endpoints on the supplied mux.
//
// The paths intentionally mirror the legacy Node contract so the existing
// frontend can be ported without a translation layer. Note that
// GET /api/quota-requests is the admin listing in legacy; here it only serves
// the member's own rows (?mine=1) and must not be mounted together with the
// admin route for the same pattern.
func (s *Server) Register(mux *http.ServeMux) {
	get := func(pattern string, h http.HandlerFunc) { mux.HandleFunc("GET "+pattern, s.auth(h)) }
	post := func(pattern string, h http.HandlerFunc) { mux.HandleFunc("POST "+pattern, s.auth(h)) }

	get("/api/my-usage", s.handleMyUsage)
	get("/api/my-usage/requests", s.handleMyUsageRequests)
	get("/api/my-activity", s.handleMyActivity)
	get("/api/checkin/status", s.handleCheckinStatus)
	post("/api/checkin", s.handleCheckin)
	get("/api/quota-request", s.handleQuotaRequestGet) // status alias
	post("/api/quota-request", s.handleQuotaRequestPost)
	get("/api/quota-requests", s.handleQuotaRequestsGet)
	get("/api/my-notify", s.handleMyNotifyGet)
	post("/api/my-notify", s.handleMyNotifySave)
	post("/api/my-notify/save", s.handleMyNotifySave)
	post("/api/my-notify/test", s.handleMyNotifyTest)
	get("/api/my-notifications", s.handleMyNotifications)
	post("/api/my-notifications/read", s.handleMyNotificationsRead)
	get("/api/my-preferred-profile", s.handlePreferredProfileGet)
	post("/api/my-preferred-profile", s.handlePreferredProfilePost)
	get("/api/my-review", s.handleMyReviewList)
	get("/api/my-review/run", s.handleMyReviewRun)
	post("/api/my-review/resolve", s.handleMyReviewResolve)
	post("/api/my-review/comment/dismiss", s.handleMyReviewDismiss)
	post("/api/my-review/seen", s.handleMyReviewSeen)
	get("/api/production/me", s.handleProductionMe)
}

// --- authentication -------------------------------------------------------

type memberCtxKey struct{}

// memberSession is the authenticated caller derived from the virtual key.
type memberSession struct {
	Key   string
	Name  string
	Super bool
	// BaseURL is the request origin (scheme://host), used to render the
	// per-plan direct-connect address in the preferred-plan picker.
	BaseURL string
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw := auth.ExtractVirtualKey(r)
		if raw == "" {
			writeError(w, http.StatusUnauthorized, "member_unauthorized", memberAuthError)
			return
		}
		cfg := s.cfg.Current()
		key := resolveUserKey(cfg, raw)
		m, ok := auth.AuthenticateMember(cfg, key)
		if !ok || m == nil {
			if u := cfg.Users[key]; u != nil {
				if u.Disabled {
					writeError(w, http.StatusForbidden, "member_disabled", "该虚拟Key已被禁用")
					return
				}
				if u.ExpiresAt != nil && *u.ExpiresAt != "" {
					if t, err := time.Parse(time.RFC3339, *u.ExpiresAt); err == nil && t.Before(time.Now()) {
						writeError(w, http.StatusForbidden, "member_expired", "该虚拟Key已过期")
						return
					}
				}
			}
			writeError(w, http.StatusUnauthorized, "member_unauthorized", memberAuthError)
			return
		}
		ctx := context.WithValue(r.Context(), memberCtxKey{}, &memberSession{Key: key, Name: m.Name, Super: m.Super, BaseURL: requestBaseURL(r)})
		next(w, r.WithContext(ctx))
	}
}

const memberAuthError = "认证失败：请提供有效的虚拟Key (Authorization: Bearer jx-...)"

// requestBaseURL recovers the public origin, honouring the reverse-proxy
// headers this deployment sets (X-Forwarded-Proto / X-Forwarded-Host).
func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if v := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); v != "" {
		if i := strings.IndexByte(v, ','); i >= 0 {
			v = v[:i]
		}
		if v = strings.ToLower(strings.TrimSpace(v)); v != "" {
			scheme = v
		}
	}
	host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host"))
	if host == "" {
		host = r.Host
	}
	if host == "" {
		return ""
	}
	return scheme + "://" + host
}

func memberOf(r *http.Request) *memberSession {
	m, _ := r.Context().Value(memberCtxKey{}).(*memberSession)
	return m
}

// resolveUserKey accepts the full virtual key and, for compatibility with old
// short-key links, a unique prefix of at least 8 characters.
func resolveUserKey(cfg *config.Config, raw string) string {
	if _, ok := cfg.Users[raw]; ok {
		return raw
	}
	if len(raw) < 8 {
		return raw
	}
	var match string
	n := 0
	for k := range cfg.Users {
		if strings.HasPrefix(k, raw) {
			match = k
			n++
		}
	}
	if n == 1 {
		return match
	}
	return raw
}

// --- config / profile helpers ---------------------------------------------

func (s *Server) profilesFor(cfg *config.Config, m *memberSession, proto string) []*config.Profile {
	protos := []config.Protocol{config.ProtocolAnthropic, config.ProtocolResponses}
	if proto != "" {
		protos = []config.Protocol{config.Protocol(proto)}
	}
	var out []*config.Profile
	for _, p := range protos {
		out = append(out, cfg.AccessibleProfiles(m.Key, m.Super, p)...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func suffixesOf(profiles []*config.Profile) []string {
	out := make([]string, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, p.Suffix)
	}
	return out
}

func profileNames(profiles []*config.Profile) []map[string]any {
	out := make([]map[string]any, 0, len(profiles))
	for _, p := range profiles {
		out = append(out, map[string]any{
			"suffix":      p.Suffix,
			"name":        p.Name,
			"protocol":    string(p.Protocol),
			"billingType": p.BillingType,
			"isDefault":   p.IsDefault,
		})
	}
	return out
}

// profileForSuffix returns the requested profile if the member may see it.
func (s *Server) profileForSuffix(cfg *config.Config, m *memberSession, suffix string) (*config.Profile, bool) {
	for _, p := range s.profilesFor(cfg, m, "") {
		if p.Suffix == suffix {
			return p, true
		}
	}
	return nil, false
}

// memberPools returns the de-duplicated quota pools behind the member's
// accessible profiles, sorted by name.
func memberPools(cfg *config.Config, profiles []*config.Profile) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range profiles {
		if p.QuotaPool == "" || seen[p.QuotaPool] {
			continue
		}
		seen[p.QuotaPool] = true
		out = append(out, p.QuotaPool)
	}
	sort.Strings(out)
	return out
}

func poolLabel(cfg *config.Config, name string) string {
	if qp := cfg.QuotaPools[name]; qp != nil && strings.TrimSpace(qp.Label) != "" {
		return qp.Label
	}
	return name
}

// poolLimited reports whether a pool imposes a daily token limit on the member.
func poolLimited(cfg *config.Config, pool, key string) bool {
	qp := cfg.QuotaPools[pool]
	if qp == nil {
		return false
	}
	if pu := qp.Users[key]; pu != nil && pu.DailyTokenLimit != nil && *pu.DailyTokenLimit > 0 {
		return true
	}
	return qp.DailyTokenLimit != nil && *qp.DailyTokenLimit > 0
}

func poolLimitFor(cfg *config.Config, pool, key string) int64 {
	qp := cfg.QuotaPools[pool]
	if qp == nil {
		return 0
	}
	if pu := qp.Users[key]; pu != nil && pu.DailyTokenLimit != nil && *pu.DailyTokenLimit > 0 {
		return *pu.DailyTokenLimit
	}
	if qp.DailyTokenLimit != nil && *qp.DailyTokenLimit > 0 {
		return *qp.DailyTokenLimit
	}
	return 0
}

func profileLimit(p *config.Profile, key string) int64 {
	if pu := p.Users[key]; pu != nil && pu.DailyTokenLimit > 0 {
		return pu.DailyTokenLimit
	}
	return p.DailyTokenLimit
}

// --- quota snapshot -------------------------------------------------------

type poolQuota struct {
	Name      string `json:"name"`
	Label     string `json:"label"`
	Limit     int64  `json:"limit"`
	Used      int64  `json:"used"`
	Remaining int64  `json:"remaining"`
	Unlimited bool   `json:"unlimited"`
}

type quotaSnapshot struct {
	Unlimited bool        `json:"unlimited"`
	Limit     int64       `json:"limit"`
	Used      int64       `json:"used"`
	Remaining int64       `json:"remaining"`
	Pct       float64     `json:"pct"`
	Pools     []poolQuota `json:"pools"`
	// Today's raw (unweighted) token volume and cache reads; the difference to
	// Used is what the weighted conversion added or discounted.
	RawUsed   int64  `json:"rawUsed"`
	CacheRead int64  `json:"cacheRead"`
	Bonus     int64  `json:"bonus,omitempty"`
	ResetAt   string `json:"resetAt,omitempty"`
	// ResetApplied reports an admin reset within today (quota judged from zero).
	ResetApplied bool `json:"resetApplied,omitempty"`
}

// quotaView aggregates today's quota usage across the member's pools. A profile
// that is not in a pool is grouped under the synthetic "（无额度池）" bucket.
func (s *Server) quotaView(ctx context.Context, cfg *config.Config, m *memberSession, profiles []*config.Profile) (quotaSnapshot, error) {
	out := quotaSnapshot{Pools: []poolQuota{}}
	byPool := map[string][]*config.Profile{}
	var noPool []*config.Profile
	for _, p := range profiles {
		if p.QuotaPool != "" {
			byPool[p.QuotaPool] = append(byPool[p.QuotaPool], p)
		} else {
			noPool = append(noPool, p)
		}
	}
	poolNames := make([]string, 0, len(byPool))
	for name := range byPool {
		poolNames = append(poolNames, name)
	}
	sort.Strings(poolNames)
	used := int64(0)
	limit := int64(0)
	if len(noPool) > 0 {
		usage, err := s.st.PoolUsage(ctx, todayDate(), m.Key, suffixesOf(noPool))
		if err != nil {
			return out, err
		}
		groupLimit := int64(0)
		for _, p := range noPool {
			groupLimit += profileLimit(p, m.Key)
		}
		out.RawUsed += usage.Raw
		out.CacheRead += usage.CacheRead
		s.collectQuotaOps(ctx, m.Key, "", &out)
		pq := poolQuota{Name: "", Label: "（无额度池）", Limit: groupLimit, Used: usage.Used, Unlimited: groupLimit <= 0}
		if !pq.Unlimited {
			limit += groupLimit
			used += usage.Used
			pq.Remaining = maxInt64(0, groupLimit-usage.Used)
			out.Pools = append(out.Pools, pq)
		} else {
			out.Unlimited = true
		}
	}
	for _, name := range poolNames {
		ps := byPool[name]
		usage, err := s.st.PoolUsage(ctx, todayDate(), m.Key, suffixesOf(ps))
		if err != nil {
			return out, err
		}
		out.RawUsed += usage.Raw
		out.CacheRead += usage.CacheRead
		s.collectQuotaOps(ctx, m.Key, name, &out)
		pq := poolQuota{Name: name, Label: poolLabel(cfg, name), Limit: poolLimitFor(cfg, name, m.Key), Used: usage.Used}
		if pq.Limit <= 0 {
			pq.Unlimited = true
			out.Unlimited = true
		} else {
			limit += pq.Limit
			used += usage.Used
			pq.Remaining = maxInt64(0, pq.Limit-usage.Used)
		}
		out.Pools = append(out.Pools, pq)
	}
	if out.Unlimited {
		// Legacy contract: once any pool is unlimited the aggregate collapses to
		// limit=0/remaining=0/unlimited=true; the per-pool rows keep real numbers.
		out.Limit = 0
		out.Used = used
		out.Remaining = 0
	} else {
		out.Limit = limit
		out.Used = used
		out.Remaining = maxInt64(0, limit-used)
		if limit > 0 {
			out.Pct = round2(float64(used) / float64(limit) * 100)
		}
	}
	return out, nil
}

// collectQuotaOps folds today's temporary bonus and admin reset into the
// snapshot. A reset is reported when the pool recorded a reset timestamp for
// today; the latest timestamp wins.
func (s *Server) collectQuotaOps(ctx context.Context, userKey, pool string, out *quotaSnapshot) {
	ops, ok, err := s.st.GetQuotaDailyOps(ctx, pool, userKey, todayDate())
	if err != nil || !ok {
		return
	}
	out.Bonus += ops.Bonus
	if strings.TrimSpace(ops.ResetTime) != "" {
		out.ResetApplied = true
		if ops.ResetTime > out.ResetAt {
			out.ResetAt = ops.ResetTime
		}
	}
}

// --- points helpers -------------------------------------------------------

func pointBudgetFor(cfg *config.Config, key string) *config.PointBudget {
	return cfg.PointBudgets[key]
}

func pointsMode(cfg *config.Config, key string) bool {
	b := pointBudgetFor(cfg, key)
	return b != nil && b.Enabled
}

func pointPeriod(cfg *config.Config, b *config.PointBudget) string {
	period := ""
	if b != nil {
		period = b.Period
	}
	if period == "" {
		period = cfg.PointSettings.DefaultPeriod
	}
	if period == "" {
		period = "month"
	}
	return period
}

// pointWindow resolves the current budget period bounds and returns the
// inclusive first/last Beijing dates of the window.
func pointWindow(period string) (startDate, endDate string) {
	start, end := biztime.PeriodBounds(period, biztime.Now())
	startDate = biztime.Date(start)
	endDate = biztime.Date(end.Add(-time.Second))
	return startDate, endDate
}

// --- time helpers ---------------------------------------------------------

func todayDate() string { return biztime.Date(biztime.Now()) }

// daysBetween returns the whole-day distance b-a (0 when either date is bad).
func daysBetween(a, b string) int {
	ta, err := biztime.ParseDate(a)
	if err != nil {
		return 0
	}
	tb, err := biztime.ParseDate(b)
	if err != nil {
		return 0
	}
	return int(tb.Sub(ta).Hours() / 24)
}

func addDays(date string, n int) string {
	t, err := biztime.ParseDate(date)
	if err != nil {
		return date
	}
	return biztime.Date(t.AddDate(0, 0, n))
}

// isoMillis formats timestamps exactly like store.isoMillis (UTC, milliseconds,
// Z suffix) so string comparisons against persisted event columns are sound.
func isoMillis(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// dayStartISO returns the RFC3339-millis instant of a Beijing date's midnight.
func dayStartISO(date string) string {
	t, err := biztime.ParseDate(date)
	if err != nil {
		return ""
	}
	return isoMillis(t)
}

// weekStartISO returns the instant of this week's Monday 00:00 Beijing.
func weekStartISO(now time.Time) string {
	return isoMillis(biztime.WeekStart(now))
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func randBetween(min, max int64) int64 {
	if max <= min {
		return min
	}
	return min + rand.Int64N(max-min+1)
}

// --- HTTP helpers ---------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(v); err != nil {
		// The connection is already committed; nothing else to do.
		return
	}
}

type errorBody struct {
	Error  string `json:"error"`
	Code   string `json:"code,omitempty"`
	OK     *bool  `json:"ok,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody{Error: msg, Code: code})
}

// writeActionError is the legacy business-failure shape: {"error": "..."} plus
// the explicit {"ok": false, "reason": "..."} requested by the new contract.
func writeActionError(w http.ResponseWriter, status int, code, msg string) {
	f := false
	writeJSON(w, status, errorBody{Error: msg, Code: code, OK: &f, Reason: msg})
}

// readJSON decodes the request body (bounded to 1 MiB).
func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	if r.Body == nil {
		return errors.New("请求体为空")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("请求格式错误: %w", err)
	}
	return nil
}

// readRawJSON returns the body as a raw-field map so callers can distinguish
// "absent" (keep) from "null"/"" (clear).
func readRawJSON(w http.ResponseWriter, r *http.Request) (map[string]json.RawMessage, error) {
	var body map[string]json.RawMessage
	if err := readJSON(w, r, &body); err != nil {
		return nil, err
	}
	if body == nil {
		body = map[string]json.RawMessage{}
	}
	return body, nil
}

// audit appends a member action to the audit log. Failures are logged but never
// fail the request (legacy behaviour).
func (s *Server) audit(ctx context.Context, r *http.Request, m *memberSession, action, target, detail string) {
	if m == nil {
		return
	}
	entry := store.AuditEntry{
		Time:     isoMillis(time.Now()),
		Actor:    m.Key,
		Action:   action,
		Target:   target,
		Detail:   detail,
		IP:       auth.ClientIP(r, false),
		Category: "member",
	}
	if err := s.st.InsertAudit(ctx, entry); err != nil {
		s.log.Warn("member audit insert failed", "action", action, "error", err)
	}
}

// db helpers used by the direct-SQL queries.
func (s *Server) rebind(q string) string { return s.st.D.Rebind(q) }

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func (s *Server) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.st.DB.ExecContext(ctx, s.rebind(q), args...)
}

// ensure interfaces referenced in usage.go compile with the same helper names.
var (
	_ = context.Background
	_ = sql.ErrNoRows
	_ = points.Unit
	_ = quota.Clamp
)
