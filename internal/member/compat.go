package member

import (
	"context"
	"math"
	"sort"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
	"cc-team-go/internal/schedule"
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
		"usedWeightedTokens":   asInt64(p["usedWeightedTokens"]),
		"projectedExhaustDate": p["projectedExhaustDate"],
		"avgDailyPoints":       asFloat(p["avgDailyPoints"]),
		"periodElapsedDays":    asInt64(p["periodElapsedDays"]),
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
	plans := s.preferredPlans(cfg, m)
	return map[string]any{
		"anthropic":       item(pref.PreferredAnthropic),
		"responses":       item(pref.PreferredResponses),
		"selfSelect":      pointsMode(cfg, m.Key) && cfg.PointSettings.AllowSelfSelect,
		"pointsMode":      pointsMode(cfg, m.Key),
		"allowSelfSelect": cfg.PointSettings.AllowSelfSelect,
		"plans":           plans,
		"auto":            preferredAuto(cfg, time.Now()),
	}
}

// preferredPlans lists the selectable plans per protocol with the display
// name, the peak/off-peak multipliers, the limit and the direct-connect URL so
// the member picker never has to show a bare suffix.
func (s *Server) preferredPlans(cfg *config.Config, m *memberSession) map[string][]map[string]any {
	now := time.Now()
	pointsOn := pointsMode(cfg, m.Key)
	out := map[string][]map[string]any{
		string(config.ProtocolAnthropic): {},
		string(config.ProtocolResponses): {},
	}
	groupMembers := map[config.Protocol]map[string]bool{}
	members := func(protocol config.Protocol) map[string]bool {
		if set, ok := groupMembers[protocol]; ok {
			return set
		}
		group, _ := schedule.Resolve(cfg, protocol, now)
		set := map[string]bool{}
		for _, name := range schedule.GroupMembers(cfg, protocol, group) {
			set[name] = true
			// Group members are config profile keys; older configs may carry a
			// display name distinct from the key, so accept both spellings.
			if p := cfg.Profiles[name]; p != nil && p.Name != "" {
				set[p.Name] = true
			}
		}
		groupMembers[protocol] = set
		return set
	}
	for _, p := range s.profilesFor(cfg, m, "") {
		if pointsOn && !p.PointsEligible {
			continue
		}
		peak, offPeak := p.PeakQuotaRate, p.OffPeakQuotaRate
		if peak <= 0 {
			peak = 1
		}
		if offPeak <= 0 {
			offPeak = 1
		}
		pointPeak, pointOffPeak := p.PointPeakRate, p.PointOffPeakRate
		if pointPeak <= 0 {
			pointPeak = 1
		}
		if pointOffPeak <= 0 {
			pointOffPeak = 1
		}
		direct := ""
		if m.BaseURL != "" && p.Suffix != "" {
			direct = m.BaseURL + "/" + p.Suffix
		}
		row := map[string]any{
			"suffix":             p.Suffix,
			"name":               p.Name,
			"protocol":           string(p.Protocol),
			"isDefault":          p.IsDefault,
			"billingType":        p.BillingType,
			"pointsEligible":     p.PointsEligible,
			"peak":               peak,
			"offPeak":            offPeak,
			"pointPeak":          pointPeak,
			"pointOffPeak":       pointOffPeak,
			"cacheReadQuotaRate": p.CacheReadQuotaRate,
			"limit":              poolLimitFor(cfg, p.QuotaPool, m.Key),
			"userLimit":          profileLimit(p, m.Key),
			"quotaPool":          p.QuotaPool,
			"quotaPoolLabel":     poolLabel(cfg, p.QuotaPool),
			"inPeak":             quota.IsPeak(p.PeakHours, now),
			"tags":               p.PointTags,
			"directUrl":          direct,
			// inGroup: this plan is a member of the protocol's effective group
			// right now (so the suffix-less group entry reaches it).
			"inGroup": members(p.Protocol)[p.Name],
			// directConnect mirrors the plan's config flag: the direct /<suffix>
			// URL becomes usable for points-billing members when this is true.
			"directConnect": p.AllowDirectConnect,
		}
		if pointsOn {
			// Points members are never gated by quota pools (policy.checkPoolQuota
			// returns early for them), so the pool limit would be a number that is
			// never enforced. Hide it and surface what does gate the member: the
			// per-plan point cap (if any) and the per-model point multipliers that
			// billing actually resolves (points.Rate: model > profile default).
			row["limit"] = int64(0)
			row["userLimit"] = int64(0)
			row["pointCap"] = profilePointCapFor(cfg, p, m.Key)
			row["modelRates"] = pointModelRates(p)
			row["pointDefault"] = map[string]any{
				"peak":    p.PointPeakRate,
				"offPeak": p.PointOffPeakRate,
				"set":     p.PointPeakRate > 0 || p.PointOffPeakRate > 0,
			}
		}
		key := string(p.Protocol)
		out[key] = append(out[key], row)
	}
	return out
}

// pointModelRates lists the per-model point multipliers exactly as billing
// resolves them (points.PeakOffPeak: a configured model entry wins outright and
// its unset side is ×1; the profile default only applies to models with no
// entry), sorted by model so the picker is deterministic.
func pointModelRates(p *config.Profile) []map[string]any {
	if len(p.PointModelRates) == 0 {
		return nil
	}
	models := make([]string, 0, len(p.PointModelRates))
	for model := range p.PointModelRates {
		models = append(models, model)
	}
	sort.Strings(models)
	out := make([]map[string]any, 0, len(models))
	for _, model := range models {
		peak, offPeak := points.PeakOffPeak(p, model)
		out = append(out, map[string]any{"model": model, "peak": peak, "offPeak": offPeak})
	}
	return out
}

// profilePointCapFor returns the point cap that actually gates the member on
// this plan, mirroring policy.normalizeCap (enabled only with a positive amount)
// and policy.checkProfilePoints (the member's own cap wins over the plan-wide
// one). nil means the plan imposes no point cap on this member.
func profilePointCapFor(cfg *config.Config, p *config.Profile, key string) map[string]any {
	name := p.Name
	if name == "" {
		name = p.Suffix
	}
	limits := cfg.ProfilePointLimits[name]
	if limits == nil {
		return nil
	}
	if c := limits.Users[key]; pointCapEnabled(c) {
		return map[string]any{"scope": "user", "points": c.Points, "period": c.Period}
	}
	if pointCapEnabled(limits.Total) {
		return map[string]any{"scope": "total", "points": limits.Total.Points, "period": limits.Total.Period}
	}
	return nil
}

func pointCapEnabled(c *config.PointCap) bool {
	return c != nil && c.Enabled && c.Points > 0
}

// preferredAuto mirrors the legacy buildPreferredProfiles().auto[protocol]
// entry: it describes the group the gateway would use right now (override >
// rule > base) so the member picker can render an "auto" row next to the
// explicit plans. Empty groups degrade to available=false rather than null.
func preferredAuto(cfg *config.Config, now time.Time) map[string]any {
	out := map[string]any{}
	for _, protocol := range []config.Protocol{config.ProtocolAnthropic, config.ProtocolResponses} {
		group, source := schedule.Resolve(cfg, protocol, now)
		entry := map[string]any{
			"groupName":  autoGroupLabel(group),
			"source":     source,
			"available":  false,
			"headSuffix": "",
			"headName":   "",
			"inPeak":     false,
			"candidates": []any{},
		}
		members := schedule.GroupMembers(cfg, protocol, group)
		candidates := make([]any, 0, len(members))
		for _, name := range members {
			p := cfg.Profiles[name]
			if p == nil {
				continue
			}
			candidates = append(candidates, map[string]any{"suffix": p.Suffix, "name": p.Name})
			if len(candidates) == 1 {
				entry["headSuffix"] = p.Suffix
				entry["headName"] = p.Name
				entry["inPeak"] = quota.IsPeak(p.PeakHours, now)
			}
		}
		entry["candidates"] = candidates
		entry["available"] = len(candidates) > 0
		out[string(protocol)] = entry
	}
	return out
}

// autoGroupLabel renders the legacy group label: the base group is shown as
// 「基础组」, named groups keep their name.
func autoGroupLabel(group string) string {
	if group == "" || group == schedule.BaseGroupName {
		return "基础组"
	}
	return group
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
