package report

import (
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/store"
)

func TestRangeForAndDue(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, biztime.Location) // Tuesday
	from, to := rangeFor("weekly", now)
	if to != "2026-12-01" || from != "2026-11-25" {
		t.Fatalf("weekly range = %s..%s", from, to)
	}
	from, _ = rangeFor("monthly", now)
	if from != "2026-11-02" {
		t.Fatalf("monthly from = %s", from)
	}
	cfg := config.ReportConfig{Enabled: true, WeeklyDay: 2, WeeklyHour: 10, MonthlyDay: 1}
	if !Due(cfg, "weekly", now) {
		t.Fatal("weekly should be due on Tuesday 10:00")
	}
	if Due(cfg, "weekly", now.Add(time.Hour)) {
		t.Fatal("weekly not due at 11:00")
	}
	if !Due(cfg, "monthly", time.Date(2026, 12, 1, 10, 30, 0, 0, biztime.Location)) {
		t.Fatal("monthly should be due on day 1 at 10:xx")
	}
}

func TestMarkdown(t *testing.T) {
	p := Payload{
		PeriodLabel: "周报 · 2026-11-25 ~ 2026-12-01",
		Totals:      Totals{Requests: 1234, Weighted: 12_500_000, Input: 9_000_000, CacheRead: 1_500_000},
		TopMembers:  []store.NamedValue{{Name: "林洛兴", Value: 7_000_000}},
		TopModels:   []store.NamedValue{{Name: "glm-5.3", Value: 9_000_000}},
		Errors:      3, UnresolvedReview: 2,
	}
	md := (&Manager{}).Markdown(p)
	for _, want := range []string{"周报 ·", "1.2k", "14.3%", "林洛兴", "glm-5.3", "错误：3", "未解决运行：2"} {
		if !strings.Contains(md, want) {
			t.Fatalf("missing %q in:\n%s", want, md)
		}
	}
}
