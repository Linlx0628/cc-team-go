package admin

import (
	"net/http"
	"sort"
	"strconv"
	"strings"

	"cc-team-go/internal/config"
)

type budgetConfigView struct {
	Enabled              bool                `json:"enabled"`
	CheckIntervalMinutes int                 `json:"checkIntervalMinutes"`
	Thresholds           []int               `json:"thresholds"`
	AnomalyEnabled       bool                `json:"anomalyEnabled"`
	AnomalyMultiplier    float64             `json:"anomalyMultiplier"`
	AnomalyMinTokens     int64               `json:"anomalyMinTokens"`
	Rules                []config.BudgetRule `json:"rules"`
	Alerts               any                 `json:"alerts"`
}

func (s *Server) registerBudgetRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/budget-alerts", s.adminRead(s.handleBudgetAlertsGet))
	mux.Handle("POST /api/budget-alerts/config", s.adminWrite(s.handleBudgetConfigSave))
	mux.Handle("POST /api/budget-alerts/run", s.adminWrite(s.handleBudgetRun))
	mux.Handle("POST /api/budget-alerts/ack", s.adminWrite(s.handleBudgetAck))
}

func (s *Server) handleBudgetAlertsGet(w http.ResponseWriter, r *http.Request) {
	if s.budget == nil {
		writeError(w, http.StatusServiceUnavailable, "budget_unavailable", "预算告警未启用")
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	alerts, err := s.store.ListBudgetAlerts(r.Context(), limit, status)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "budget_alerts_failed", err.Error())
		return
	}
	cfg := s.cfg.Current().BudgetAlerts
	if cfg.Rules == nil {
		cfg.Rules = []config.BudgetRule{}
	}
	if cfg.Thresholds == nil {
		cfg.Thresholds = []int{}
	}
	writeJSON(w, http.StatusOK, budgetConfigView{
		Enabled:              cfg.Enabled,
		CheckIntervalMinutes: cfg.CheckIntervalMinutes,
		Thresholds:           cfg.Thresholds,
		AnomalyEnabled:       cfg.AnomalyEnabled,
		AnomalyMultiplier:    cfg.AnomalyMultiplier,
		AnomalyMinTokens:     cfg.AnomalyMinTokens,
		Rules:                cfg.Rules,
		Alerts:               alerts,
	})
}

func (s *Server) handleBudgetConfigSave(w http.ResponseWriter, r *http.Request) {
	if s.budget == nil {
		writeError(w, http.StatusServiceUnavailable, "budget_unavailable", "预算告警未启用")
		return
	}
	var body struct {
		Enabled              *bool                `json:"enabled"`
		CheckIntervalMinutes *int                 `json:"checkIntervalMinutes"`
		Thresholds           []int                `json:"thresholds"`
		AnomalyEnabled       *bool                `json:"anomalyEnabled"`
		AnomalyMultiplier    *float64             `json:"anomalyMultiplier"`
		AnomalyMinTokens     *int64               `json:"anomalyMinTokens"`
		Rules                *[]config.BudgetRule `json:"rules"`
	}
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	next := s.cfg.Current().BudgetAlerts
	if body.Enabled != nil {
		next.Enabled = *body.Enabled
	}
	if body.AnomalyEnabled != nil {
		next.AnomalyEnabled = *body.AnomalyEnabled
	}
	if body.CheckIntervalMinutes != nil {
		next.CheckIntervalMinutes = *body.CheckIntervalMinutes
	}
	if body.Thresholds != nil {
		next.Thresholds = append([]int(nil), body.Thresholds...)
	}
	if body.AnomalyMultiplier != nil {
		next.AnomalyMultiplier = *body.AnomalyMultiplier
	}
	if body.AnomalyMinTokens != nil {
		next.AnomalyMinTokens = *body.AnomalyMinTokens
	}
	if body.Rules != nil {
		next.Rules = append([]config.BudgetRule(nil), (*body.Rules)...)
	}
	if err := validateBudgetConfig(&next, s.cfg.Current()); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_budget", err.Error())
		return
	}
	if err := s.cfg.Update(r.Context(), func(c *config.Config) error {
		c.BudgetAlerts = next
		return nil
	}); err != nil {
		writeError(w, http.StatusInternalServerError, "save_failed", err.Error())
		return
	}
	s.auditCategory(r, "admin", "budget.config.save", "budgetAlerts", "保存预算告警配置")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBudgetRun(w http.ResponseWriter, r *http.Request) {
	if s.budget == nil {
		writeError(w, http.StatusServiceUnavailable, "budget_unavailable", "预算告警未启用")
		return
	}
	res := s.budget.Evaluate(r.Context())
	s.auditCategory(r, "admin", "budget.evaluate", "budgetAlerts", "手动执行预算评估")
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleBudgetAck(w http.ResponseWriter, r *http.Request) {
	if s.budget == nil {
		writeError(w, http.StatusServiceUnavailable, "budget_unavailable", "预算告警未启用")
		return
	}
	var body struct {
		ID int64 `json:"id"`
	}
	if !readJSON(w, r, &body, 4096) {
		return
	}
	if body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_id", "缺少告警 id")
		return
	}
	actor := s.actor(r)
	ok, err := s.store.AckBudgetAlert(r.Context(), body.ID, actor)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ack_failed", err.Error())
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "告警不存在")
		return
	}
	s.auditCategory(r, "admin", "budget.ack", strconv.FormatInt(body.ID, 10), "确认预算告警")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func validateBudgetConfig(c *config.BudgetAlertConfig, cur *config.Config) error {
	if c.CheckIntervalMinutes < 1 || c.CheckIntervalMinutes > 1440 {
		return errBudget("检查间隔必须在 1~1440 分钟之间")
	}
	if len(c.Thresholds) == 0 {
		c.Thresholds = []int{80, 100, 120}
	}
	sort.Ints(c.Thresholds)
	uniq := c.Thresholds[:0]
	for _, v := range c.Thresholds {
		if v < 1 || v > 1000 {
			return errBudget("阈值必须在 1~1000 之间")
		}
		if len(uniq) == 0 || uniq[len(uniq)-1] != v {
			uniq = append(uniq, v)
		}
	}
	c.Thresholds = uniq
	if c.AnomalyMultiplier < 1.1 || c.AnomalyMultiplier > 100 {
		return errBudget("异常倍率必须在 1.1~100 之间")
	}
	if c.AnomalyMinTokens < 0 {
		c.AnomalyMinTokens = 0
	}
	seen := map[string]bool{}
	for i := range c.Rules {
		r := &c.Rules[i]
		r.Scope = strings.TrimSpace(strings.ToLower(r.Scope))
		r.Target = strings.TrimSpace(r.Target)
		r.Label = strings.TrimSpace(r.Label)
		if r.Scope != "member" && r.Scope != "profile" {
			return errBudget("规则 " + r.Target + " 的 scope 必须是 member 或 profile")
		}
		if r.Target == "" {
			return errBudget("规则目标不能为空")
		}
		if r.LimitTokens <= 0 {
			return errBudget("规则 " + r.Target + " 的月度上限必须大于 0")
		}
		if r.Period == "" {
			r.Period = "month"
		}
		if r.Period != "month" {
			return errBudget("当前仅支持 month 周期")
		}
		if r.Target != "*" {
			if r.Scope == "member" {
				if _, ok := cur.Users[r.Target]; !ok {
					return errBudget("成员不存在：" + r.Target)
				}
			} else if !profileExists(cur, r.Target) {
				return errBudget("方案不存在：" + r.Target)
			}
		}
		if r.ID == "" {
			r.ID = r.Scope + ":" + r.Target
		}
		key := r.Scope + ":" + r.Target
		if seen[key] {
			return errBudget("同一目标只能配置一条规则：" + r.Target)
		}
		seen[key] = true
	}
	return nil
}

func profileExists(cfg *config.Config, target string) bool {
	if _, ok := cfg.Profiles[target]; ok {
		return true
	}
	for _, p := range cfg.Profiles {
		if p != nil && p.Suffix == target {
			return true
		}
	}
	return false
}

type budgetError string

func (e budgetError) Error() string { return string(e) }
func errBudget(msg string) error    { return budgetError(msg) }
