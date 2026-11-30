package member

import (
	"context"
	"math"

	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/store"
)

// compatExtras mirrors the legacy /api/my-usage payload: the old Node handler
// always rode member extras (points / checkin / quotaRequest / preferredProfiles)
// along with every response, and the Vue member page reads those top-level keys.
// Keep the shape for 1:1 compatibility instead of making the SPA fire four extra
// requests per poll.
func (s *Server) compatExtras(ctx context.Context, cfg *config.Config, m *memberSession) map[string]any {
	out := map[string]any{}
	if p, err := s.pointsPayload(ctx, cfg, m); err == nil {
		out["points"] = legacyPoints(cfg, p)
	}
	if ci, err := s.checkinStatus(ctx, cfg, m); err == nil {
		out["checkin"] = ci
	}
	if qr, err := s.quotaRequestStatus(ctx, cfg, m); err == nil {
		out["quotaRequest"] = qr
	}
	out["preferredProfiles"] = s.legacyPreferredProfiles(ctx, cfg, m)
	return out
}

// legacyPoints reshapes pointsPayload into the fields lib/personal-usage.mjs
// normalizePoints() produced (budget/used/remaining/pct/period/unit/factors).
func legacyPoints(cfg *config.Config, p map[string]any) map[string]any {
	enabled, _ := p["enabled"].(bool)
	budgetPoints := asInt64(p["budgetPoints"])
	usedPoints := asFloat(p["usedPoints"])
	totalPoints := asFloat(p["totalPoints"])
	remaining := asFloat(p["remainingPoints"])
	if !enabled {
		return map[string]any{"enabled": false}
	}
	period := ""
	if b, ok := p["budget"].(map[string]any); ok {
		period, _ = b["period"].(string)
	}
	start, end := "", ""
	if pr, ok := p["period"].(map[string]string); ok {
		start, end = pr["start"], pr["end"]
	} else if pr, ok := p["period"].(map[string]any); ok {
		start, _ = pr["start"].(string)
		end, _ = pr["end"].(string)
	}
	pct := any(nil)
	if totalPoints > 0 {
		pct = math.Min(1000, math.Round(usedPoints/totalPoints*1000)/10)
	}
	grant := asFloat(p["grantPoints"])
	checkin := 0.0
	if ci, ok := p["checkin"].(map[string]any); ok {
		checkin = asFloat(ci["totalPoints"])
	}
	return map[string]any{
		"enabled":              true,
		"period":               period,
		"periodStart":          start,
		"periodEnd":            end,
		"startsAt":             "",
		"budgetPoints":         totalPoints,
		"baseBudgetPoints":     budgetPoints,
		"bonusPoints":          grant + checkin,
		"checkinPoints":        checkin,
		"tempPoints":           grant,
		"usedPoints":           usedPoints,
		"usedPointsExact":      usedPoints,
		"remainingPoints":      remaining,
		"remainingPointsExact": remaining,
		"overPoints":           math.Max(0, usedPoints-totalPoints),
		"overPointsExact":      math.Max(0, usedPoints-totalPoints),
		"pct":                  pct,
		"exhausted":            totalPoints > 0 && usedPoints >= totalPoints,
		"unitTokens":           points.Unit,
		"cacheReadFactor":      pointFactor(cfg.PointSettings.CacheReadFactor, 0.1),
		"cacheWriteFactor":     pointFactor(cfg.PointSettings.CacheWriteFactor, 0.01),
		"projectedExhaustDate": nil,
		"avgDailyPoints":       0,
	}
}

func pointFactor(v, def float64) float64 {
	if v <= 0 {
		return def
	}
	return v
}

// legacyPreferredProfiles returns {anthropic,responses,selfSelect} in the old
// shape ({suffix,name,active}) that the member page binds to.
func (s *Server) legacyPreferredProfiles(ctx context.Context, cfg *config.Config, m *memberSession) map[string]any {
	pref, ok, _ := s.st.GetMemberPreference(ctx, m.Key)
	if !ok {
		pref = store.MemberPreference{}
	}
	item := func(suffix string) map[string]any {
		if suffix == "" {
			return map[string]any{"suffix": "", "name": "", "active": true}
		}
		name := suffix
		for _, p := range s.profilesFor(cfg, m, "") {
			if p.Suffix == suffix {
				name = p.Name
				break
			}
		}
		return map[string]any{"suffix": suffix, "name": name, "active": true}
	}
	return map[string]any{
		"anthropic":       item(pref.PreferredAnthropic),
		"responses":       item(pref.PreferredResponses),
		"selfSelect":      pointsMode(cfg, m.Key) && cfg.PointSettings.AllowSelfSelect,
		"pointsMode":      pointsMode(cfg, m.Key),
		"allowSelfSelect": cfg.PointSettings.AllowSelfSelect,
	}
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func asFloat(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float64:
		return n
	}
	return 0
}
