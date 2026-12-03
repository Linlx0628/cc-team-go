package admin

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"cc-team-go/internal/config"
	"cc-team-go/internal/store"
)

// quotaPoolNameRe is the accepted shape of a quota pool name.
var quotaPoolNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)

// quotaDailyOpBonusMax is the hard upper bound of one daily bonus operation.
const quotaDailyOpBonusMax int64 = 10_000_000_000

// poolProfiles lists the profiles that resolve to a quota pool. A profile
// without an explicit quotaPool implicitly uses a pool named after itself.
func poolProfiles(cfg *config.Config, pool string) []string {
	names := make([]string, 0, len(cfg.Profiles))
	for name, profile := range cfg.Profiles {
		if profile == nil {
			continue
		}
		if profile.QuotaPool == pool || (profile.QuotaPool == "" && name == pool) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// quotaPoolView renders one quota pool for the admin API.
func (s *Server) quotaPoolView(cfg *config.Config, name string, pool *config.QuotaPool) map[string]any {
	view := map[string]any{
		"name":            name,
		"label":           pool.Label,
		"dailyTokenLimit": nil,
		"users":           map[string]any{},
		"profiles":        poolProfiles(cfg, name),
	}
	if pool.DailyTokenLimit != nil {
		view["dailyTokenLimit"] = *pool.DailyTokenLimit
	}
	if len(pool.Users) > 0 {
		view["users"] = toAny(pool.Users)
	}
	return view
}

// handleQuotaPools serves GET /api/quota-pools.
func (s *Server) handleQuotaPools(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	pools := make([]map[string]any, 0, len(cfg.QuotaPools))
	for _, name := range sortedKeys(cfg.QuotaPools) {
		pools = append(pools, s.quotaPoolView(cfg, name, cfg.QuotaPools[name]))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"pools":         pools,
		"count":         len(pools),
		"configVersion": s.cfg.Version(),
	})
}

// parsePoolLimit converts a JSON limit value into the config representation:
// nil/non-positive means unlimited (nil), positive values are kept.
func parsePoolLimit(raw any) (*int64, bool) {
	if raw == nil {
		return nil, true
	}
	value, ok := numberFloat(raw)
	if !ok {
		return nil, false
	}
	if value <= 0 {
		return nil, true
	}
	if value > 1e15 {
		return nil, false
	}
	limit := int64(value)
	return &limit, true
}

// parsePoolUsers decodes the per-member limits of a pool.
func parsePoolUsers(raw any) (map[string]*config.QuotaPoolUser, error) {
	entries := toMap(raw)
	users := make(map[string]*config.QuotaPoolUser, len(entries))
	for key, value := range entries {
		trimmed := strings.TrimSpace(key)
		if trimmed == "" {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "quota pool user keys must not be empty")
		}
		user := &config.QuotaPoolUser{}
		if value != nil {
			fields := toMap(value)
			if rawLimit, ok := fields["dailyTokenLimit"]; ok {
				limit, valid := parsePoolLimit(rawLimit)
				if !valid {
					return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "quota pool user %q has an invalid dailyTokenLimit", trimmed)
				}
				user.DailyTokenLimit = limit
			}
		}
		users[trimmed] = user
	}
	return users, nil
}

// handleQuotaPoolSave serves POST /api/quota-pool/save.
func (s *Server) handleQuotaPoolSave(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	name := stringField(body, "pool", "name")
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "pool is required")
		return
	}
	cfg := s.cfg.Current()
	if cfg.QuotaPools[name] == nil {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("quota pool %q does not exist", name))
		return
	}
	label, hasLabel := body["label"]
	limitRaw, hasLimit := body["dailyTokenLimit"]
	if !hasLimit {
		limitRaw, hasLimit = body["limit"]
	}
	usersRaw, hasUsers := body["users"]

	var updated map[string]any
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		pool := next.QuotaPools[name]
		if pool == nil {
			return apiErrorf(http.StatusNotFound, "not_found", "quota pool %q does not exist", name)
		}
		if hasLabel {
			text := strings.TrimSpace(fmt.Sprint(label))
			if text != "" {
				if len(text) > 40 {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "quota pool label must be at most 40 characters")
				}
				pool.Label = text
			}
		}
		if hasLimit {
			limit, valid := parsePoolLimit(limitRaw)
			if !valid {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "dailyTokenLimit must be a non-negative integer or null")
			}
			pool.DailyTokenLimit = limit
		}
		if hasUsers {
			users, err := parsePoolUsers(usersRaw)
			if err != nil {
				return err
			}
			for key := range users {
				if next.Users[key] == nil {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "unknown member %q", key)
				}
			}
			pool.Users = users
		}
		updated = s.quotaPoolView(next, name, pool)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "quotaPool.save", name, fmt.Sprintf("label=%q limit=%v users=%d", updated["label"], updated["dailyTokenLimit"], len(updated["users"].(map[string]any))))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": updated, "configVersion": s.cfg.Version()})
}

// handleQuotaPoolCreate serves POST /api/quota-pool/create.
func (s *Server) handleQuotaPoolCreate(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	name := stringField(body, "name", "pool")
	label := stringField(body, "label")
	if name == "" {
		name = label
	}
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "name is required")
		return
	}
	if !quotaPoolNameRe.MatchString(name) {
		writeError(w, http.StatusBadRequest, "invalid_request", "name must be 1..40 characters and start with a letter or digit")
		return
	}
	if label == "" {
		label = name
	}
	if len(label) > 40 {
		writeError(w, http.StatusBadRequest, "invalid_request", "label must be at most 40 characters")
		return
	}
	limitRaw, hasLimit := body["dailyTokenLimit"]
	if !hasLimit {
		limitRaw, hasLimit = body["limit"]
	}
	var limit *int64
	if hasLimit {
		parsed, valid := parsePoolLimit(limitRaw)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_request", "dailyTokenLimit must be a number")
			return
		}
		limit = parsed
	}
	users := map[string]*config.QuotaPoolUser{}
	if usersRaw, present := body["users"]; present {
		parsed, err := parsePoolUsers(usersRaw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		users = parsed
	}

	var created map[string]any
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if next.QuotaPools == nil {
			next.QuotaPools = map[string]*config.QuotaPool{}
		}
		if next.QuotaPools[name] != nil {
			return apiErrorf(http.StatusConflict, "conflict", "quota pool %q already exists", name)
		}
		pool := &config.QuotaPool{Label: label, DailyTokenLimit: limit, Users: users}
		next.QuotaPools[name] = pool
		created = s.quotaPoolView(next, name, pool)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "quotaPool.create", name, fmt.Sprintf("label=%q", label))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": created, "configVersion": s.cfg.Version()})
}

// handleQuotaPoolDelete serves POST /api/quota-pool/delete.
func (s *Server) handleQuotaPoolDelete(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	name := stringField(body, "pool", "name")
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "pool is required")
		return
	}
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		if next.QuotaPools[name] == nil {
			return apiErrorf(http.StatusNotFound, "not_found", "quota pool %q does not exist", name)
		}
		if profiles := poolProfiles(next, name); len(profiles) > 0 {
			return apiErrorf(http.StatusBadRequest, "invalid_request",
				"quota pool %q is still used by %d profile(s): %s", name, len(profiles), strings.Join(profiles, ", "))
		}
		delete(next.QuotaPools, name)
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "quotaPool.delete", name, "deleted")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pool": name, "configVersion": s.cfg.Version()})
}

// handleQuotaDailyOp serves POST /api/quota/daily-op.
func (s *Server) handleQuotaDailyOp(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	poolName := stringField(body, "pool")
	userKey := stringField(body, "user", "userKey", "user_key", "key")
	action := strings.ToLower(stringField(body, "action", "op"))
	if poolName == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "pool is required")
		return
	}
	if userKey == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "user is required")
		return
	}
	cfg := s.cfg.Current()
	pool := cfg.QuotaPools[poolName]
	if pool == nil {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("quota pool %q does not exist", poolName))
		return
	}
	if cfg.Users[userKey] == nil && (pool.Users == nil || pool.Users[userKey] == nil) {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("unknown member %q", userKey))
		return
	}
	if pointsMemberForKey(cfg, userKey) {
		writeError(w, http.StatusBadRequest, "points_member_not_in_pool", "该成员为点数计费，不参与额度池的加量/重置操作")
		return
	}
	date := stringField(body, "date")
	if date == "" {
		date = s.today()
	} else if !validDate(date) {
		writeError(w, http.StatusBadRequest, "invalid_request", "date must be a YYYY-MM-DD calendar date")
		return
	}

	ctx := r.Context()
	switch action {
	case "bonus":
		raw, present := body["amount"]
		if !present {
			writeError(w, http.StatusBadRequest, "invalid_request", "amount is required for a bonus operation")
			return
		}
		amount, valid := numberInt64(raw)
		if !valid || amount < 0 || amount > quotaDailyOpBonusMax {
			writeError(w, http.StatusBadRequest, "invalid_request", "amount must be an integer between 0 and 10000000000")
			return
		}
		if pool.DailyTokenLimit == nil || *pool.DailyTokenLimit <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("quota pool %q is unlimited; a daily bonus requires a finite daily token limit", poolName))
			return
		}
		existing, _, err := s.store.GetQuotaDailyOps(ctx, poolName, userKey, date)
		if err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		row := store.QuotaDailyOps{
			Pool:          poolName,
			UserKey:       userKey,
			Date:          date,
			Bonus:         amount,
			ResetBaseline: existing.ResetBaseline,
			ResetTime:     existing.ResetTime,
			UpdatedAt:     s.nowISO(),
		}
		if err := s.store.UpsertQuotaDailyOps(ctx, []store.QuotaDailyOps{row}); err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		s.auditCategory(r, "admin", "quota.bonus", poolName,
			fmt.Sprintf("user=%s date=%s bonus=%d", userKey, date, amount))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dailyOp": row})
	case "reset":
		usage, err := s.store.PoolUsage(ctx, date, userKey, poolProfiles(cfg, poolName))
		if err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		existing, _, err := s.store.GetQuotaDailyOps(ctx, poolName, userKey, date)
		if err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		now := s.nowISO()
		row := store.QuotaDailyOps{
			Pool:          poolName,
			UserKey:       userKey,
			Date:          date,
			Bonus:         existing.Bonus,
			ResetBaseline: usage.Used,
			ResetTime:     now,
			UpdatedAt:     now,
		}
		if err := s.store.UpsertQuotaDailyOps(ctx, []store.QuotaDailyOps{row}); err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		s.auditCategory(r, "admin", "quota.reset", poolName,
			fmt.Sprintf("user=%s date=%s baseline=%d", userKey, date, usage.Used))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dailyOp": row, "resetBaselineWeighted": usage.Used})
	case "clear":
		if _, err := s.db.ExecContext(ctx,
			s.d.Rebind(`DELETE FROM quota_daily_ops WHERE pool = ? AND user_key = ? AND date = ?`),
			poolName, userKey, date); err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		s.auditCategory(r, "admin", "quota.clear", poolName, fmt.Sprintf("user=%s date=%s", userKey, date))
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": true, "pool": poolName, "user": userKey, "date": date})
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "action must be bonus, reset or clear")
	}
}
