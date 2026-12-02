package upstreamquota

import "testing"

func TestParseStepFunPlanRateLimitWindows(t *testing.T) {
	items, warnings, err := parseStepFunPlanRateLimit(map[string]any{
		"status":                     float64(1),
		"five_hour_usage_left_rate":  0.5,
		"five_hour_usage_reset_time": float64(1791993288000),
		"weekly_usage_left_rate":     0.25,
		"weekly_usage_reset_time":    float64(1792339200000),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || len(warnings) != 0 {
		t.Fatalf("items=%d warnings=%v", len(items), warnings)
	}
	if items[0].Label != "5 小时窗口" || items[0].Percent == nil || *items[0].Percent != 50 {
		t.Fatalf("five hour = %+v", items[0])
	}
	if items[1].Label != "每周窗口" || items[1].Percent == nil || *items[1].Percent != 75 {
		t.Fatalf("weekly = %+v", items[1])
	}
	if items[0].ResetsAt == nil || items[1].ResetsAt == nil {
		t.Fatal("reset time missing")
	}
}

func TestParseStepFunPlanRateLimitCredit(t *testing.T) {
	items, _, err := parseStepFunPlanRateLimit(map[string]any{
		"status":      float64(1),
		"plan_family": float64(2),
		"plan_credit_rate_limit": map[string]any{
			"subscription_credit_left_rate": 0.4,
			"credit_buckets": []any{
				map[string]any{"credit_total": float64(1000), "credit_residual": float64(300)},
				map[string]any{"credit_total": float64(1000), "credit_residual": float64(100)},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != "stepfun-plan-credit" {
		t.Fatalf("items = %+v", items)
	}
	if items[0].Percent == nil || *items[0].Percent != 80 {
		t.Fatalf("percent = %v, want 80 (remaining 400/2000)", items[0].Percent)
	}
}

func TestParseStepFunPlanStatus(t *testing.T) {
	if got := parseStepFunPlanStatus(map[string]any{
		"status": float64(1), "subscription": map[string]any{"name": "Step Plan Plus"},
	}); got != "Step Plan Plus" {
		t.Fatalf("plan = %q", got)
	}
	if got := parseStepFunPlanStatus(map[string]any{"status": float64(0)}); got != "" {
		t.Fatalf("inactive plan = %q", got)
	}
}
