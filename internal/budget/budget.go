// Package budget evaluates monthly token budgets and day-over-day usage
// anomalies. It runs only in the leader-elected background worker and reads
// aggregated usage_daily rows; the gateway request path is untouched.
package budget

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/notifier"
	"cc-team-go/internal/store"
)

// Manager owns the offline evaluator.
type Manager struct {
	Store    *store.Store
	Config   *config.Manager
	Notifier *notifier.Notifier
	Log      *slog.Logger
	Now      func() time.Time
}

// Result reports one evaluation pass.
type Result struct {
	Checked  int      `json:"checked"`
	Created  int      `json:"created"`
	Notified int      `json:"notified"`
	Problems []string `json:"problems,omitempty"`
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return biztime.Now()
}

// Evaluate runs one pass. It is idempotent thanks to the alert dedupe index.
func (m *Manager) Evaluate(ctx context.Context) Result {
	var res Result
	cfg := m.Config.Current().BudgetAlerts
	if !cfg.Enabled && !cfg.AnomalyEnabled {
		return res
	}
	now := m.now()
	today := biztime.Date(now)
	monthKey := now.In(biztime.Location).Format("2006-01")

	if cfg.Enabled {
		for _, rule := range expandedRules(cfg, m.Config.Current()) {
			res.Checked++
			used, err := m.monthUsage(ctx, rule)
			if err != nil {
				res.Problems = append(res.Problems, fmt.Sprintf("%s/%s: %v", rule.Scope, rule.Target, err))
				continue
			}
			if rule.LimitTokens <= 0 {
				continue
			}
			pct := int(used * 100 / rule.LimitTokens)
			for _, threshold := range sortedThresholds(cfg.Thresholds) {
				if pct < threshold {
					continue
				}
				level := "warn"
				switch {
				case threshold >= 120:
					level = "over"
				case threshold >= 100:
					level = "critical"
				}
				alert := store.BudgetAlert{
					Kind:        "budget",
					Scope:       rule.Scope,
					Target:      rule.Target,
					Label:       rule.Label,
					Level:       level,
					Threshold:   threshold,
					PeriodKey:   monthKey,
					Used:        used,
					LimitTokens: rule.LimitTokens,
					Message: fmt.Sprintf("%s「%s」本月已用 %s / %s Token（%d%%），触发 %d%% 预算告警。",
						scopeLabel(rule.Scope), displayLabel(rule), humanTokens(used), humanTokens(rule.LimitTokens), pct, threshold),
				}
				m.create(ctx, alert, &res)
			}
		}
	}

	if cfg.AnomalyEnabled {
		m.evaluateAnomalies(ctx, cfg, today, &res)
	}
	return res
}

func (m *Manager) monthUsage(ctx context.Context, rule config.BudgetRule) (int64, error) {
	now := m.now()
	from := biztime.MonthStart(now).Format(biztime.DateLayout)
	to := biztime.Date(now)
	f := store.BillingFilter{From: from, To: to}
	if rule.Scope == "profile" {
		f.Profile = rule.Target
	} else {
		f.UserKey = rule.Target
	}
	u, err := m.Store.BillingRange(ctx, f)
	return u.Used, err
}

func (m *Manager) evaluateAnomalies(ctx context.Context, cfg config.BudgetAlertConfig, today string, res *Result) {
	now := m.now()
	from := biztime.DayStart(now).AddDate(0, 0, -8).Format(biztime.DateLayout)
	yesterday := biztime.DayStart(now).AddDate(0, 0, -1).Format(biztime.DateLayout)
	current := m.Config.Current()
	targets := make(map[string]string, len(current.Profiles))
	for name, p := range current.Profiles {
		if p == nil {
			continue
		}
		targets[name] = p.Name
	}
	for _, name := range sortedKeys(targets) {
		res.Checked++
		series, err := m.Store.DailyBillingSeries(ctx, "profile", name, from, today)
		if err != nil {
			res.Problems = append(res.Problems, fmt.Sprintf("profile/%s: %v", name, err))
			continue
		}
		todayUsed := series[today]
		if todayUsed < cfg.AnomalyMinTokens {
			continue
		}
		history := make([]int64, 0, 7)
		for day, v := range series {
			if day == today || day > yesterday {
				continue
			}
			history = append(history, v)
		}
		if len(history) < 3 {
			continue
		}
		sort.Slice(history, func(i, j int) bool { return history[i] < history[j] })
		p95 := history[(len(history)*95)/100]
		if p95 <= 0 {
			p95 = history[len(history)-1]
		}
		if p95 <= 0 || float64(todayUsed) < float64(p95)*cfg.AnomalyMultiplier {
			continue
		}
		label := targets[name]
		alert := store.BudgetAlert{
			Kind:      "anomaly",
			Scope:     "profile",
			Target:    name,
			Label:     label,
			Level:     "anomaly",
			Threshold: int(cfg.AnomalyMultiplier * 100),
			PeriodKey: today,
			Used:      todayUsed,
			Message: fmt.Sprintf("方案「%s」今日用量 %s Token，是近 7 日 P95（%s）的 %.1f 倍，超过 %.1f 倍阈值。",
				displayName(label, name), humanTokens(todayUsed), humanTokens(p95),
				float64(todayUsed)/float64(p95), cfg.AnomalyMultiplier),
		}
		m.create(ctx, alert, res)
	}
}

func (m *Manager) create(ctx context.Context, alert store.BudgetAlert, res *Result) {
	created, err := m.Store.InsertBudgetAlert(ctx, alert)
	if err != nil {
		res.Problems = append(res.Problems, err.Error())
		return
	}
	if !created {
		return
	}
	res.Created++
	if m.Notifier == nil {
		return
	}
	title := "预算告警：" + displayLabelName(alert)
	if alert.Kind == "anomaly" {
		title = "用量异常：" + displayLabelName(alert)
	}
	nr := m.Notifier.Notify(ctx, notifier.Event{
		Kind:      "budget",
		Title:     title,
		Text:      alert.Message,
		DedupeKey: fmt.Sprintf("budget:%s:%s:%s:%s:%s", alert.Kind, alert.Scope, alert.Target, alert.PeriodKey, alert.Level),
	})
	if nr.Skipped || len(nr.Errors) > 0 {
		return
	}
	res.Notified++
}

func expandedRules(cfg config.BudgetAlertConfig, cur *config.Config) []config.BudgetRule {
	out := make([]config.BudgetRule, 0, len(cfg.Rules))
	for _, r := range cfg.Rules {
		if r.LimitTokens <= 0 {
			continue
		}
		if r.ID == "" {
			r.ID = strings.ToLower(r.Scope) + ":" + r.Target
		}
		if r.Scope == "profile" && r.Target == "*" {
			for name, p := range cur.Profiles {
				if p == nil {
					continue
				}
				c := r
				c.Target = name
				if c.Label == "" {
					c.Label = p.Name
				}
				out = append(out, c)
			}
			continue
		}
		if r.Scope == "member" && r.Target == "*" {
			for key, u := range cur.Users {
				if u == nil {
					continue
				}
				c := r
				c.Target = key
				if c.Label == "" {
					c.Label = u.Username
				}
				out = append(out, c)
			}
			continue
		}
		out = append(out, r)
	}
	return out
}

func sortedThresholds(in []int) []int {
	out := append([]int(nil), in...)
	sort.Ints(out)
	uniq := out[:0]
	for _, v := range out {
		if v <= 0 || (len(uniq) > 0 && uniq[len(uniq)-1] == v) {
			continue
		}
		uniq = append(uniq, v)
	}
	return uniq
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func scopeLabel(scope string) string {
	if scope == "profile" {
		return "方案"
	}
	return "成员"
}

func displayLabel(rule config.BudgetRule) string {
	if rule.Label != "" {
		return rule.Label
	}
	return rule.Target
}

func displayLabelName(a store.BudgetAlert) string {
	if a.Label != "" {
		return a.Label
	}
	return a.Target
}

func displayName(label, fallback string) string {
	if label != "" {
		return label
	}
	return fallback
}

func humanTokens(n int64) string {
	switch {
	case n >= 1_000_000_000:
		return fmt.Sprintf("%.2fB", float64(n)/1_000_000_000)
	case n >= 1_000_000:
		return fmt.Sprintf("%.2fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fK", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}
