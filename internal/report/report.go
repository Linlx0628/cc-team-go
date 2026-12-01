// Package report builds the weekly/monthly usage digest and pushes it through
// the existing notification channels. It only reads pre-aggregated tables and
// is executed by the leader worker, so it never touches the request path.
package report

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/notifier"
	"cc-team-go/internal/state"
	"cc-team-go/internal/store"
)

type Manager struct {
	Store    *store.Store
	Config   *config.Manager
	Notifier *notifier.Notifier
	State    state.Store
	Log      *slog.Logger
	Now      func() time.Time
}

type Totals struct {
	Requests      int64
	Weighted      int64
	Input         int64
	Output        int64
	CacheRead     int64
	CacheCreation int64
}

type Payload struct {
	Kind             string
	From             string
	To               string
	PeriodLabel      string
	Totals           Totals
	TopMembers       []store.NamedValue
	TopModels        []store.NamedValue
	Errors           int64
	UnresolvedReview int64
	GeneratedAt      time.Time
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return biztime.Now()
}

func (m *Manager) Build(ctx context.Context, kind string) (Payload, error) {
	now := m.now().In(biztime.Location)
	from, to := rangeFor(kind, now)
	if from == "" {
		return Payload{}, fmt.Errorf("report: invalid kind %q", kind)
	}
	t, err := m.Store.UsageRangeTotals(ctx, from, to)
	if err != nil {
		return Payload{}, err
	}
	members, err := m.Store.TopMembersWeighted(ctx, from, to, 5)
	if err != nil {
		return Payload{}, err
	}
	models, err := m.Store.TopModelsWeighted(ctx, from, to, 5)
	if err != nil {
		return Payload{}, err
	}
	errors, err := m.Store.CountErrorsBetween(ctx, from, to)
	if err != nil {
		return Payload{}, err
	}
	unresolved, _ := m.Store.CountUnresolvedReviewRuns(ctx)
	label := "周报"
	if kind == "monthly" {
		label = "月报"
	}
	return Payload{
		Kind: kind, From: from, To: to,
		PeriodLabel: fmt.Sprintf("%s · %s ~ %s", label, from, to),
		Totals: Totals{
			Requests: t.Requests, Weighted: t.Weighted, Input: t.Input,
			Output: t.Output, CacheRead: t.CacheRead, CacheCreation: t.CacheCreation,
		},
		TopMembers: members, TopModels: models,
		Errors: errors, UnresolvedReview: unresolved,
		GeneratedAt: now,
	}, nil
}

func rangeFor(kind string, now time.Time) (string, string) {
	to := now.Format("2006-01-02")
	switch kind {
	case "weekly":
		from := now.AddDate(0, 0, -6).Format("2006-01-02")
		return from, to
	case "monthly":
		from := now.AddDate(0, 0, -29).Format("2006-01-02")
		return from, to
	default:
		return "", ""
	}
}

func (m *Manager) Markdown(p Payload) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## %s\n\n", p.PeriodLabel)
	hits := hitRate(p.Totals.CacheRead, p.Totals.Input)
	fmt.Fprintf(&b, "- 请求：%s 次\n", compact(p.Totals.Requests))
	fmt.Fprintf(&b, "- 加权 Token：%s（缓存命中率 %.1f%%）\n", compact(p.Totals.Weighted), hits)
	fmt.Fprintf(&b, "- 错误：%d 条\n", p.Errors)
	if len(p.TopMembers) > 0 {
		b.WriteString("\n**成员 Top**\n")
		for i, item := range p.TopMembers {
			fmt.Fprintf(&b, "%d. %s · %s\n", i+1, item.Name, compact(item.Value))
		}
	}
	if len(p.TopModels) > 0 {
		b.WriteString("\n**模型 Top**\n")
		for i, item := range p.TopModels {
			fmt.Fprintf(&b, "%d. %s · %s\n", i+1, item.Name, compact(item.Value))
		}
	}
	if p.UnresolvedReview > 0 {
		fmt.Fprintf(&b, "\n⚠️ 代码评审未解决运行：%d 次\n", p.UnresolvedReview)
	}
	b.WriteString("\n---\n数据来自 CC Team 用量聚合，详见数据看板。")
	return b.String()
}

// Run sends one report. It is guarded by a state key so multiple replicas do
// not send duplicates, and by the notifier dedupe key as a second line.
func (m *Manager) Run(ctx context.Context, kind string, force bool) (bool, error) {
	p, err := m.Build(ctx, kind)
	if err != nil {
		return false, err
	}
	dedupe := fmt.Sprintf("report:%s:%s", kind, p.To)
	if m.State != nil && !force {
		if !m.State.SetNX(ctx, "report:sent:"+dedupe, "1", 40*24*time.Hour) {
			return false, nil
		}
	}
	title := "CC Team 周报"
	if kind == "monthly" {
		title = "CC Team 月报"
	}
	res := m.Notifier.Notify(ctx, notifier.Event{
		Kind:      "report",
		Title:     title,
		Text:      m.Markdown(p),
		DedupeKey: dedupe,
		DedupeTTL: 40 * 24 * time.Hour,
		Force:     force,
	})
	if res.Skipped {
		m.Log.Info("report skipped (notifier disabled)", "kind", kind)
		return false, nil
	}
	m.Log.Info("report sent", "kind", kind, "from", p.From, "to", p.To, "sent", res.Sent)
	return true, nil
}

// Due reports whether a scheduled report should run at now (Beijing time).
func Due(cfg config.ReportConfig, kind string, now time.Time) bool {
	if !cfg.Enabled {
		return false
	}
	bj := now.In(biztime.Location)
	if bj.Hour() != cfg.WeeklyHour {
		return false
	}
	switch kind {
	case "weekly":
		wd := int(bj.Weekday())
		if wd == 0 {
			wd = 7
		}
		return wd == cfg.WeeklyDay
	case "monthly":
		return bj.Day() == cfg.MonthlyDay
	}
	return false
}

func hitRate(cacheRead, input int64) float64 {
	if input+cacheRead == 0 {
		return 0
	}
	return float64(cacheRead) / float64(input+cacheRead) * 100
}

func compact(n int64) string {
	switch {
	case n >= 1e9:
		return fmt.Sprintf("%.2fB", float64(n)/1e9)
	case n >= 1e6:
		return fmt.Sprintf("%.2fM", float64(n)/1e6)
	case n >= 1e3:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}
