package admin

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
	"cc-team-go/internal/store"
)

// pointPeriods are the accepted points budget periods.
var pointPeriods = map[string]bool{"day": true, "week": true, "month": true}

// normalizePointPeriodValue returns the canonical period or "" when invalid.
func normalizePointPeriodValue(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if pointPeriods[value] {
		return value
	}
	return ""
}

// defaultPointPeriod resolves the configured fallback period.
func defaultPointPeriod(cfg *config.Config) string {
	if period := normalizePointPeriodValue(cfg.PointSettings.DefaultPeriod); period != "" {
		return period
	}
	return "month"
}

// usernameFor returns the display name of a global member.
func usernameFor(cfg *config.Config, key string) string {
	if user := cfg.Users[key]; user != nil && strings.TrimSpace(user.Username) != "" {
		return user.Username
	}
	return key
}

// pointUsageBucket renders the points usage of one calendar period.
func (s *Server) pointUsageBucket(ctx context.Context, userKey, period string) map[string]any {
	start, _ := points.PeriodBounds(period, s.now())
	bucket := biztime.Date(start)
	totals, err := s.store.SumPointUsage(ctx, userKey, period, bucket, bucket)
	if err != nil {
		return map[string]any{"period": period, "points": float64(0), "requests": int64(0)}
	}
	return map[string]any{
		"period":   period,
		"points":   pointsRounded(totals.BillingWeightedTokens),
		"requests": totals.Requests,
	}
}

// pointBudgetUsage computes the effective points budget of one member.
func (s *Server) pointBudgetUsage(ctx context.Context, cfg *config.Config, userKey string, budget *config.PointBudget) map[string]any {
	period := normalizePointPeriodValue(budget.Period)
	if period == "" {
		period = defaultPointPeriod(cfg)
	}
	at := s.now()
	start, end := points.PeriodBounds(period, at)
	bucket := biztime.Date(start)
	windowStart := start
	if strings.TrimSpace(budget.StartsAt) != "" {
		if parsed, err := biztime.ParseDate(strings.TrimSpace(budget.StartsAt)); err == nil && parsed.After(start) {
			windowStart = parsed
		}
	}

	var (
		totals store.PointUsageTotals
		err    error
	)
	if biztime.Date(windowStart) == bucket {
		totals, err = s.store.SumPointUsage(ctx, userKey, period, bucket, bucket)
	} else {
		totals, err = s.store.SumPointUsage(ctx, userKey, store.PointGranularityDay, biztime.Date(windowStart), s.today())
	}
	if err != nil {
		totals = store.PointUsageTotals{}
	}

	baseline := int64(0)
	if ops, found, err := s.store.GetPointPeriodOps(ctx, userKey, bucket); err == nil && found {
		baseline = ops.ResetBaselineWeighted
	}
	usedWeighted := quota.Used(totals.BillingWeightedTokens, baseline)
	grants := int64(0)
	if sum, err := s.store.SumActivePointGrants(ctx, userKey, s.nowISO()); err == nil {
		grants = sum
	}
	limitPoints := int64(0)
	if budget.Enabled {
		limitPoints = budget.BudgetPoints
	}
	limitWeighted := points.ToBilling(limitPoints + grants)
	remaining := limitWeighted - usedWeighted
	pct := float64(0)
	if limitWeighted > 0 {
		pct = math.Min(100, math.Round(float64(usedWeighted)/float64(limitWeighted)*10000)/100)
	}
	return map[string]any{
		"user":             userKey,
		"username":         usernameFor(cfg, userKey),
		"preferred":        preferredProfileLabels(cfg, s, ctx, userKey),
		"enabled":          budget.Enabled,
		"budgetPoints":     budget.BudgetPoints,
		"period":           period,
		"startsAt":         budget.StartsAt,
		"note":             budget.Note,
		"billingFactor":    budget.BillingFactor,
		"periodStart":      bucket,
		"periodEnd":        biztime.Date(end),
		"windowStart":      biztime.Date(windowStart),
		"limitPoints":      points.FromBilling(limitWeighted),
		"grantPoints":      float64(grants),
		"usedPoints":       pointsRounded(usedWeighted),
		"usedPointsExact":  pointsExact(usedWeighted),
		"remainingPoints":  pointsRounded(remaining),
		"usedWeighted":     usedWeighted,
		"limitWeighted":    limitWeighted,
		"baselineWeighted": baseline,
		"rawWeighted":      totals.BillingWeightedTokens,
		"exhausted":        limitWeighted > 0 && usedWeighted >= limitWeighted,
		"pct":              pct,
	}
}

// handlePointBudgets serves GET /api/point-budgets.
func (s *Server) handlePointBudgets(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	ctx := r.Context()
	budgets := make([]map[string]any, 0, len(cfg.PointBudgets))
	for _, userKey := range sortedKeys(cfg.PointBudgets) {
		budget := cfg.PointBudgets[userKey]
		if budget == nil {
			continue
		}
		view := s.pointBudgetUsage(ctx, cfg, userKey, budget)
		view["usage"] = map[string]any{
			"today": s.pointUsageBucket(ctx, userKey, "day"),
			"week":  s.pointUsageBucket(ctx, userKey, "week"),
			"month": s.pointUsageBucket(ctx, userKey, "month"),
		}
		if grants, err := s.store.ListPointGrants(ctx, store.PointGrantFilter{UserKey: userKey, ActiveAt: s.nowISO(), Limit: 100}); err == nil {
			view["grants"] = grants
		}
		budgets = append(budgets, view)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"budgets":         budgets,
		"settings":        toMap(cfg.PointSettings),
		"unitTokens":      points.Unit,
		"maxBudgetPoints": points.MaxBudget,
		"configVersion":   s.cfg.Version(),
	})
}

// applyPointBudgetFields merges the writable budget fields from body.
func (s *Server) applyPointBudgetFields(budget *config.PointBudget, body map[string]any, created bool, defaultPeriod string) error {
	if raw, ok := body["enabled"]; ok {
		flag, parsed := parseBoolValue(raw)
		if !parsed {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "enabled must be a boolean")
		}
		budget.Enabled = flag
	}
	if raw, ok := body["budgetPoints"]; ok {
		value, valid := numberInt64(raw)
		if !valid || value < 0 || value > points.MaxBudget {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "budgetPoints must be an integer between 0 and %d", points.MaxBudget)
		}
		budget.BudgetPoints = value
	}
	if raw, ok := body["period"]; ok {
		period := normalizePointPeriodValue(fmt.Sprint(raw))
		if period == "" {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "period must be day, week or month")
		}
		budget.Period = period
	}
	if raw, ok := body["startsAt"]; ok {
		text := strings.TrimSpace(fmt.Sprint(raw))
		if text != "" {
			if !validDate(text) {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "startsAt must be a YYYY-MM-DD calendar date")
			}
			if text > s.today() {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "startsAt must not be in the future")
			}
		}
		budget.StartsAt = text
	}
	if raw, ok := body["note"]; ok {
		note := strings.TrimSpace(fmt.Sprint(raw))
		if len([]rune(note)) > 200 {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "note must be at most 200 characters")
		}
		budget.Note = note
	}
	if raw, ok := body["billingFactor"]; ok {
		value, valid := numberFloat(raw)
		if !valid {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "billingFactor must be a number")
		}
		if value <= 0 {
			value = 1
		}
		if value < points.MinFactor {
			value = points.MinFactor
		}
		if value > points.MaxFactor {
			value = points.MaxFactor
		}
		budget.BillingFactor = value
	}
	if created {
		if budget.Period == "" {
			budget.Period = defaultPeriod
		}
		if budget.BillingFactor == 0 {
			budget.BillingFactor = 1
		}
		if budget.StartsAt == "" {
			budget.StartsAt = s.today()
		}
	}
	return nil
}

// handlePointBudgetSave serves POST /api/point-budget/save.
func (s *Server) handlePointBudgetSave(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	userKey := stringField(body, "user", "userKey", "user_key", "key")
	if userKey == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "user is required")
		return
	}
	if s.cfg.Current().Users[userKey] == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("unknown member %q", userKey))
		return
	}
	var view map[string]any
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		budget := next.PointBudgets[userKey]
		created := budget == nil
		if created {
			budget = &config.PointBudget{Enabled: true}
		}
		if err := s.applyPointBudgetFields(budget, body, created, defaultPointPeriod(next)); err != nil {
			return err
		}
		if next.PointBudgets == nil {
			next.PointBudgets = map[string]*config.PointBudget{}
		}
		next.PointBudgets[userKey] = budget
		view = s.pointBudgetUsage(r.Context(), next, userKey, budget)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "pointbudget.save", userKey, fmt.Sprintf("points=%d period=%s", view["budgetPoints"], view["period"]))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "budget": view, "configVersion": s.cfg.Version()})
}

// handlePointBudgetBulk serves POST /api/point-budget/bulk.
func (s *Server) handlePointBudgetBulk(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	rawUsers, hasUsers := body["users"]
	if !hasUsers {
		rawUsers = body["keys"]
	}
	if rawUsers == nil {
		rawUsers = body["memberKeys"]
	}
	users, err := stringList(rawUsers)
	if err != nil || len(users) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "users must be a non-empty list of member keys")
		return
	}
	if len(users) > 500 {
		writeError(w, http.StatusBadRequest, "invalid_request", "users supports at most 500 entries")
		return
	}
	err = s.cfg.Update(r.Context(), func(next *config.Config) error {
		for _, userKey := range users {
			if next.Users[userKey] == nil {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "unknown member %q", userKey)
			}
			budget := next.PointBudgets[userKey]
			created := budget == nil
			if created {
				budget = &config.PointBudget{Enabled: true}
			}
			if err := s.applyPointBudgetFields(budget, body, created, defaultPointPeriod(next)); err != nil {
				return err
			}
			if next.PointBudgets == nil {
				next.PointBudgets = map[string]*config.PointBudget{}
			}
			next.PointBudgets[userKey] = budget
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "pointbudget.bulk", fmt.Sprintf("%d users", len(users)), strings.Join(users, ","))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "saved": len(users), "users": users, "configVersion": s.cfg.Version()})
}

// handlePointBudgetSettings serves POST /api/point-budget/settings.
func (s *Server) handlePointBudgetSettings(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		settings := &next.PointSettings
		if raw, ok := body["defaultPeriod"]; ok {
			period := normalizePointPeriodValue(fmt.Sprint(raw))
			if period == "" {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "defaultPeriod must be day, week or month")
			}
			settings.DefaultPeriod = period
		}
		if raw, ok := body["allowSelfSelect"]; ok {
			flag, parsed := parseBoolValue(raw)
			if !parsed {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "allowSelfSelect must be a boolean")
			}
			settings.AllowSelfSelect = flag
		}
		for _, item := range []struct {
			key string
			dst *float64
		}{
			{"cacheReadFactor", &settings.CacheReadFactor},
			{"cacheWriteFactor", &settings.CacheWriteFactor},
		} {
			raw, ok := body[item.key]
			if !ok {
				continue
			}
			value, valid := numberFloat(raw)
			if !valid || value < 0 || value > 1 {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "%s must be a number between 0 and 1", item.key)
			}
			*item.dst = value
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "pointbudget.settings", "pointSettings", fmt.Sprintf("defaultPeriod=%s allowSelfSelect=%v", s.cfg.Current().PointSettings.DefaultPeriod, s.cfg.Current().PointSettings.AllowSelfSelect))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": toMap(s.cfg.Current().PointSettings), "configVersion": s.cfg.Version()})
}

// handleProfilePointLimitsSave serves POST /api/profile-point-limits/save.
func (s *Server) handleProfilePointLimitsSave(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	raw, present := body["limits"]
	if !present {
		raw, present = body["profilePointLimits"]
	}
	if !present {
		raw, present = body["profiles"]
	}
	if !present || raw == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "limits is required")
		return
	}
	var limits map[string]*config.ProfilePointLimit
	if err := unmarshalInto(raw, &limits); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid profile point limits payload")
		return
	}
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		merged := map[string]*config.ProfilePointLimit{}
		for name, existing := range next.ProfilePointLimits {
			merged[name] = existing
		}
		for profileName, limit := range limits {
			if limit == nil {
				delete(merged, profileName)
				continue
			}
			if next.Profiles[profileName] == nil {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "unknown profile %q", profileName)
			}
			if prev := merged[profileName]; prev != nil {
				if limit.Users == nil {
					limit.Users = prev.Users
				}
				if limit.Total == nil {
					limit.Total = prev.Total
				}
			}
			for userKey, cap := range limit.Users {
				if cap == nil {
					delete(limit.Users, userKey)
					continue
				}
				if next.Users[userKey] == nil {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "unknown member %q", userKey)
				}
				if period := normalizePointPeriodValue(cap.Period); cap.Period != "" {
					if period == "" {
						return apiErrorf(http.StatusBadRequest, "invalid_request", "profile point limit period must be day, week or month")
					}
					cap.Period = period
				}
				if cap.StartsAt != "" && !validDate(cap.StartsAt) {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "startsAt must be a YYYY-MM-DD calendar date")
				}
				if cap.Points < 0 || cap.Points > float64(points.MaxBudget) {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "points must be between 0 and %d", points.MaxBudget)
				}
				if cap.Enabled && cap.Points <= 0 {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "an enabled profile point limit requires points > 0")
				}
			}
			merged[profileName] = limit
		}
		next.ProfilePointLimits = merged
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "profilepoints.save", fmt.Sprintf("%d profiles", len(limits)), "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "limits": toAny(s.cfg.Current().ProfilePointLimits), "configVersion": s.cfg.Version()})
}

// handlePointBudgetGrant serves POST /api/point-budget/grant.
func (s *Server) handlePointBudgetGrant(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	userKey := stringField(body, "user", "userKey", "user_key", "key")
	if userKey == "" || s.cfg.Current().Users[userKey] == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "a valid member user is required")
		return
	}
	rawPoints, present := body["points"]
	if !present {
		writeError(w, http.StatusBadRequest, "invalid_request", "points is required")
		return
	}
	grantPoints, valid := numberInt64(rawPoints)
	if !valid || grantPoints < 1 || grantPoints > points.MaxBudget {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("points must be an integer between 1 and %d", points.MaxBudget))
		return
	}
	expiresAt := stringField(body, "expiresAt", "expires_at")
	if expiresAt == "" || !validDate(expiresAt) {
		writeError(w, http.StatusBadRequest, "invalid_request", "expiresAt must be a YYYY-MM-DD calendar date")
		return
	}
	startsAt := stringField(body, "startsAt", "starts_at")
	if startsAt == "" {
		startsAt = s.today()
	} else if !validDate(startsAt) {
		writeError(w, http.StatusBadRequest, "invalid_request", "startsAt must be a YYYY-MM-DD calendar date")
		return
	}
	if startsAt > expiresAt {
		writeError(w, http.StatusBadRequest, "invalid_request", "startsAt must not be after expiresAt")
		return
	}
	note := strings.TrimSpace(stringField(body, "note"))
	if len([]rune(note)) > 200 {
		writeError(w, http.StatusBadRequest, "invalid_request", "note must be at most 200 characters")
		return
	}
	id, err := s.store.CreatePointGrant(r.Context(), store.PointGrant{
		UserKey:   userKey,
		Points:    grantPoints,
		StartsAt:  startsAt,
		ExpiresAt: expiresAt,
		Note:      note,
		CreatedAt: s.nowISO(),
		CreatedBy: s.actor(r),
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "pointbudget.grant", userKey, fmt.Sprintf("points=%d expiresAt=%s", grantPoints, expiresAt))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "user": userKey, "points": grantPoints, "startsAt": startsAt, "expiresAt": expiresAt})
}

// handlePointBudgetGrantRevoke serves POST /api/point-budget/grant/revoke.
func (s *Server) handlePointBudgetGrantRevoke(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	raw, present := body["id"]
	if !present {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	id, valid := numberInt64(raw)
	if !valid || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id must be a positive integer")
		return
	}
	if err := s.store.RevokePointGrant(r.Context(), id, s.nowISO()); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "pointbudget.grant.revoke", fmt.Sprintf("grant %d", id), "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// handlePointBudgetReset serves POST /api/point-budget/reset.
func (s *Server) handlePointBudgetReset(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	userKey := stringField(body, "user", "userKey", "user_key", "key")
	cfg := s.cfg.Current()
	budget := cfg.PointBudgets[userKey]
	if userKey == "" || cfg.Users[userKey] == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "a valid member user is required")
		return
	}
	if budget == nil || !budget.Enabled {
		writeError(w, http.StatusBadRequest, "invalid_request", "points are not enabled for this member")
		return
	}
	period := normalizePointPeriodValue(budget.Period)
	if period == "" {
		period = defaultPointPeriod(cfg)
	}
	start, _ := points.PeriodBounds(period, s.now())
	bucket := biztime.Date(start)
	windowStart := start
	if strings.TrimSpace(budget.StartsAt) != "" {
		if parsed, err := biztime.ParseDate(strings.TrimSpace(budget.StartsAt)); err == nil && parsed.After(start) {
			windowStart = parsed
		}
	}
	var totals store.PointUsageTotals
	var err error
	if biztime.Date(windowStart) == bucket {
		totals, err = s.store.SumPointUsage(r.Context(), userKey, period, bucket, bucket)
	} else {
		totals, err = s.store.SumPointUsage(r.Context(), userKey, store.PointGranularityDay, biztime.Date(windowStart), s.today())
	}
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	now := s.nowMillis()
	ops := store.PointPeriodOps{
		UserKey:               userKey,
		PeriodStart:           bucket,
		ResetBaselineWeighted: totals.BillingWeightedTokens,
		ResetAt:               now,
		UpdatedAt:             now,
	}
	if err := s.store.UpsertPointPeriodOps(r.Context(), []store.PointPeriodOps{ops}); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "pointbudget.reset", userKey, fmt.Sprintf("periodStart=%s baseline=%d", bucket, totals.BillingWeightedTokens))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                    true,
		"user":                  userKey,
		"period":                period,
		"periodStart":           bucket,
		"resetBaselineWeighted": totals.BillingWeightedTokens,
		"resetBaselinePoints":   pointsRounded(totals.BillingWeightedTokens),
		"usedPoints":            float64(0),
	})
}

// handlePointGrants serves GET /api/point-grants.
func (s *Server) handlePointGrants(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := 100
	if value, valid := numberInt64(query.Get("limit")); valid {
		limit = int(value)
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	grants, err := s.store.ListPointGrants(r.Context(), store.PointGrantFilter{UserKey: strings.TrimSpace(query.Get("user")), Limit: limit})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "grants": grants, "count": len(grants)})
}

// preferredProfileLabels returns the member's self-selected preferred profile
// per protocol (member_profile_preference). Missing rows yield empty strings.
func preferredProfileLabels(cfg *config.Config, s *Server, ctx context.Context, userKey string) map[string]any {
	out := map[string]any{"anthropic": "", "responses": ""}
	if s == nil || s.store == nil || userKey == "" {
		return out
	}
	pref, ok, err := s.store.GetMemberPreference(ctx, userKey)
	if err != nil || !ok {
		return out
	}
	out["anthropic"] = pref.PreferredAnthropic
	out["responses"] = pref.PreferredResponses
	return out
}
