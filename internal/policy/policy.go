// Package policy implements the data-plane quota and points gates of the
// legacy CC Team server: per-member points budgets, shared pool daily token
// quotas and per-profile point caps. It implements gateway.Policy and
// gateway.RateSelector so one value can be wired into the gateway deps.
//
// The package is deliberately read-mostly: it never mutates config or usage
// rows. Accounting is written by the store's async recorder after a request
// completes, exactly like the old server wrote at the end of the stream.
package policy

import (
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
	"cc-team-go/internal/store"
)

// Period names match the legacy config schema.
const (
	periodDay   = "day"
	periodWeek  = "week"
	periodMonth = "month"
)

// Engine evaluates policy against the live config snapshot and the accounting
// store. Safe for concurrent use.
type Engine struct {
	cfgFn func() *config.Config
	st    *store.Store
	log   *slog.Logger
	now   func() time.Time
}

// New builds an engine. cfgFn is called on every check so hot config reloads
// take effect immediately; st may be nil for config-only rate checks.
func New(cfgFn func() *config.Config, st *store.Store, log *slog.Logger) *Engine {
	if log == nil {
		log = slog.Default()
	}
	return &Engine{cfgFn: cfgFn, st: st, log: log, now: time.Now}
}

// SetClock overrides the clock (tests).
func (e *Engine) SetClock(fn func() time.Time) {
	if fn != nil {
		e.now = fn
	}
}

func (e *Engine) config() *config.Config {
	if e.cfgFn != nil {
		if c := e.cfgFn(); c != nil {
			return c
		}
	}
	return config.Default()
}

func (e *Engine) nowTime() time.Time { return e.now() }

// --- gateway.RateSelector --------------------------------------------------

// PointsMode reports whether the member is billed through the points budget.
// The legacy server derived this solely from the member's budget entry.
func (e *Engine) PointsMode(userKey string) bool {
	return e.pointBudget(userKey).Enabled
}

// QuotaRate returns the quota multiplier of the next request on this profile.
func (e *Engine) QuotaRate(p *config.Profile, model string, at time.Time) float64 {
	rate, _ := quota.Rate(p, model, at, nil)
	return rate
}

// CacheReadQuotaRate returns the share of cache reads that counts as quota.
func (e *Engine) CacheReadQuotaRate(p *config.Profile) float64 {
	if p == nil {
		return 0
	}
	return p.CacheReadQuotaRate
}

// PointRate returns the points multiplier of the next request on this profile.
func (e *Engine) PointRate(p *config.Profile, model string, at time.Time) float64 {
	rate, _ := points.Rate(p, model, at, nil)
	return rate
}

// Factor returns the combined user x plan billing factor, clamped like the old
// server (each factor in [0.1,10], product capped at 100).
func (e *Engine) Factor(userKey string, p *config.Profile) float64 {
	userFactor := 1.0
	if b := e.pointBudget(userKey); b.BillingFactor > 0 {
		userFactor = b.BillingFactor
	}
	planFactor := 1.0
	if p != nil && p.PointsBillingFactor > 0 {
		planFactor = p.PointsBillingFactor
	}
	return clampFactors(userFactor, planFactor)
}

// ReadFactor is the points weight of cache-read tokens.
func (e *Engine) ReadFactor() float64 {
	f := e.config().PointSettings.CacheReadFactor
	if f <= 0 {
		f = 0.1
	}
	return f
}

// WriteFactor is the points weight of cache-write tokens.
func (e *Engine) WriteFactor() float64 {
	f := e.config().PointSettings.CacheWriteFactor
	if f <= 0 {
		f = 0.01
	}
	return f
}

// --- pool resolution (legacy buildPoolResolver semantics) ------------------

// resolvePool returns the pool name and definition for a profile. A profile
// without a valid pool falls back to a synthetic empty pool named after the
// profile (unlimited), exactly like the legacy resolver — but without writing
// the fallback back into config, which would surprise the admin UI.
func (e *Engine) resolvePool(p *config.Profile, cfg *config.Config) (string, *config.QuotaPool) {
	if p == nil {
		return "", nil
	}
	name := normalizePoolName(p.QuotaPool)
	if name != "" {
		if pool, ok := cfg.QuotaPools[name]; ok {
			return name, pool
		}
	}
	fallback := normalizePoolName(p.Name)
	if fallback == "" {
		fallback = "pool"
	}
	if pool, ok := cfg.QuotaPools[fallback]; ok {
		return fallback, pool
	}
	return fallback, nil
}

// poolSuffixes lists every profile suffix drawing from the pool.
func poolSuffixes(cfg *config.Config, poolName string) []string {
	if poolName == "" {
		return nil
	}
	out := make([]string, 0, 8)
	for name, p := range cfg.Profiles {
		if p == nil {
			continue
		}
		_ = name
		pool := normalizePoolName(p.QuotaPool)
		if pool != poolName {
			// Fallback pools are named after the profile.
			if pool != "" {
				continue
			}
			if normalizePoolName(p.Name) != poolName {
				continue
			}
		}
		suffix := p.Suffix
		if suffix == "" {
			suffix = p.Name
		}
		if suffix != "" {
			out = append(out, suffix)
		}
	}
	sort.Strings(out)
	return out
}

// poolAllResponses reports whether every member of the pool is a Responses
// profile (legacy: only then may cache reads be excluded from the quota basis).
func poolAllResponses(cfg *config.Config, suffixes []string) bool {
	if len(suffixes) == 0 {
		return false
	}
	for _, suffix := range suffixes {
		p := profileBySuffix(cfg, suffix)
		if p == nil || p.Protocol != config.ProtocolResponses {
			return false
		}
	}
	return true
}

func profileBySuffix(cfg *config.Config, suffix string) *config.Profile {
	for _, p := range cfg.Profiles {
		if p == nil {
			continue
		}
		if p.Suffix == suffix || (p.Suffix == "" && p.Name == suffix) {
			return p
		}
	}
	return nil
}

func normalizePoolName(v string) string {
	return strings.TrimSpace(v)
}

func userPoolQuota(pool *config.QuotaPool, userKey string) int64 {
	if pool == nil {
		return 0
	}
	if u, ok := pool.Users[userKey]; ok && u != nil && u.DailyTokenLimit != nil && *u.DailyTokenLimit > 0 {
		return *u.DailyTokenLimit
	}
	return 0
}

func poolQuota(pool *config.QuotaPool) int64 {
	if pool == nil || pool.DailyTokenLimit == nil || *pool.DailyTokenLimit <= 0 {
		return 0
	}
	return *pool.DailyTokenLimit
}

// profileSuffixName resolves the db profile column (usage_daily.profile stores
// the suffix, not the display name).
func profileSuffixName(p *config.Profile, fallback string) string {
	if p == nil {
		return fallback
	}
	if p.Suffix != "" {
		return p.Suffix
	}
	if p.Name != "" {
		return p.Name
	}
	return fallback
}

// --- shared formatting helpers --------------------------------------------

func periodLabel(period string) string {
	switch period {
	case periodDay:
		return "日"
	case periodWeek:
		return "周"
	case periodMonth:
		return "月"
	}
	return "日"
}

// fmtInt renders integers with thousands separators like toLocaleString.
func fmtInt(v int64) string {
	neg := v < 0
	if neg {
		v = -v
	}
	s := strconv.FormatInt(v, 10)
	var b strings.Builder
	for i, ch := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	out := b.String()
	if neg {
		return "-" + out
	}
	return out
}

// fmtFloat trims to at most two decimals without scientific notation.
func fmtFloat(v float64) string {
	if math.IsInf(v, 0) {
		return "∞"
	}
	rounded := math.Round(v*100) / 100
	if rounded == math.Trunc(rounded) {
		return strconv.FormatInt(int64(rounded), 10)
	}
	return strconv.FormatFloat(rounded, 'f', 2, 64)
}

func secondsUntil(t, now time.Time) int {
	d := t.Sub(now)
	if d <= 0 {
		return 0
	}
	return int(math.Ceil(d.Seconds()))
}

func roundTo(v float64, decimals int) float64 {
	p := math.Pow10(decimals)
	return math.Round(v*p) / p
}

func clampFactors(user, plan float64) float64 {
	user = clampFactor(user)
	plan = clampFactor(plan)
	return math.Min(user*plan, 100)
}

func clampFactor(f float64) float64 {
	if f <= 0 {
		return 1
	}
	if f < 0.1 {
		return 0.1
	}
	if f > 10 {
		return 10
	}
	return f
}

// fmtErr renders a compact error note for logs.
func fmtErr(op string, err error) string {
	return fmt.Sprintf("%s: %v", op, err)
}
