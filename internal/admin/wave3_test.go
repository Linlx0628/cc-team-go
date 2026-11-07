package admin

import (
	"context"
	"net/http"
	"testing"
	"time"

	"cc-team-go/internal/store"
)

func TestQuotaPoolCRUDAndDailyOp(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, raw := env.get("/api/quota-pools")
	mustStatus(t, resp, http.StatusOK)
	pools, _ := decodeMap(t, raw)["pools"].([]any)
	if len(pools) != 1 {
		t.Fatalf("pools = %v, want the seeded GLM pool only", pools)
	}
	if name, _ := pools[0].(map[string]any)["name"].(string); name != "GLM" {
		t.Fatalf("first pool = %q, want GLM", name)
	}

	resp, _ = env.postJSON("/api/quota-pool/create", map[string]any{
		"name":            "team-a",
		"label":           "Team A",
		"dailyTokenLimit": 1000,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if pool := env.cfg.Current().QuotaPools["team-a"]; pool == nil || pool.DailyTokenLimit == nil || *pool.DailyTokenLimit != 1000 {
		t.Fatalf("created pool not persisted: %+v", pool)
	}

	resp, _ = env.postJSON("/api/quota-pool/create", map[string]any{"name": "team-a"}, csrf)
	mustStatus(t, resp, http.StatusConflict)

	resp, _ = env.postJSON("/api/quota-pool/save", map[string]any{
		"pool":            "team-a",
		"label":           "Team A2",
		"dailyTokenLimit": 500,
		"users": map[string]any{
			"jx-test": map[string]any{"dailyTokenLimit": 200},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	pool := env.cfg.Current().QuotaPools["team-a"]
	if pool == nil || pool.Label != "Team A2" || pool.DailyTokenLimit == nil || *pool.DailyTokenLimit != 500 {
		t.Fatalf("pool save not applied: %+v", pool)
	}
	if user := pool.Users["jx-test"]; user == nil || user.DailyTokenLimit == nil || *user.DailyTokenLimit != 200 {
		t.Fatalf("pool user limit not applied: %+v", user)
	}

	resp, raw = env.postJSON("/api/quota-pool/save", map[string]any{"pool": "team-a", "label": "Team A3"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if pool := env.cfg.Current().QuotaPools["team-a"]; pool == nil || pool.DailyTokenLimit == nil || *pool.DailyTokenLimit != 500 {
		t.Fatalf("label-only save reset the limit: %+v", pool)
	}

	// GLM is referenced by both seeded profiles, so it cannot be deleted.
	resp, _ = env.postJSON("/api/quota-pool/delete", map[string]any{"pool": "GLM"}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, raw = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "team-a", "user": "jx-test", "action": "bonus", "amount": 300,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if got, _ := decodeMap(t, raw)["dailyOp"].(map[string]any)["bonus"].(float64); got != 300 {
		t.Fatalf("daily-op bonus = %v, want 300", got)
	}
	op, found, err := env.srv.store.GetQuotaDailyOps(context.Background(), "team-a", "jx-test", "2026-11-06")
	if err != nil || !found || op.Bonus != 300 {
		t.Fatalf("daily op not stored: %+v found=%v err=%v", op, found, err)
	}

	// Repeating the same absolute bonus must be idempotent (no accumulation).
	resp, _ = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "team-a", "user": "jx-test", "action": "bonus", "amount": 300,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	op, _, _ = env.srv.store.GetQuotaDailyOps(context.Background(), "team-a", "jx-test", "2026-11-06")
	if op.Bonus != 300 {
		t.Fatalf("daily-op bonus accumulated to %d, want idempotent 300", op.Bonus)
	}

	resp, raw = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "team-a", "user": "jx-test", "action": "reset",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if baseline, _ := decodeMap(t, raw)["resetBaselineWeighted"].(float64); baseline != 0 {
		t.Fatalf("reset baseline = %v, want 0", baseline)
	}
	op, _, _ = env.srv.store.GetQuotaDailyOps(context.Background(), "team-a", "jx-test", "2026-11-06")
	if op.ResetBaseline != 0 || op.ResetTime == "" {
		t.Fatalf("reset not stored: %+v", op)
	}

	resp, _ = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "team-a", "user": "jx-test", "action": "clear",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if _, found, _ := env.srv.store.GetQuotaDailyOps(context.Background(), "team-a", "jx-test", "2026-11-06"); found {
		t.Fatalf("daily op still present after clear")
	}

	// An unlimited pool cannot receive a bonus.
	resp, _ = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "GLM", "user": "jx-test", "action": "bonus", "amount": 10,
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "ghost", "user": "jx-test", "action": "bonus", "amount": 10,
	}, csrf)
	mustStatus(t, resp, http.StatusNotFound)

	resp, _ = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "team-a", "user": "jx-test", "action": "bonus", "amount": 1, "date": "2026-02-30",
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "team-a", "user": "jx-test", "action": "explode",
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.postJSON("/api/quota-pool/delete", map[string]any{"pool": "team-a"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if env.cfg.Current().QuotaPools["team-a"] != nil {
		t.Fatalf("pool not deleted")
	}
}

func TestPointBudgetsGrantsAndReset(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, raw := env.get("/api/point-budgets")
	mustStatus(t, resp, http.StatusOK)
	if budgets, _ := decodeMap(t, raw)["budgets"].([]any); len(budgets) != 0 {
		t.Fatalf("budgets = %v, want empty", budgets)
	}

	resp, raw = env.postJSON("/api/point-budget/save", map[string]any{
		"user": "jx-test", "budgetPoints": 5, "period": "month",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	view, _ := decodeMap(t, raw)["budget"].(map[string]any)
	if limit, _ := view["limitPoints"].(float64); limit != 5 {
		t.Fatalf("limitPoints = %v, want 5", view["limitPoints"])
	}
	if enabled, _ := view["enabled"].(bool); !enabled {
		t.Fatalf("budget should be enabled by default: %v", view)
	}
	if period, _ := view["period"].(string); period != "month" {
		t.Fatalf("period = %q, want month", period)
	}

	resp, _ = env.postJSON("/api/point-budget/save", map[string]any{"user": "jx-test", "budgetPoints": -1}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
	resp, _ = env.postJSON("/api/point-budget/save", map[string]any{"user": "ghost", "budgetPoints": 1}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
	resp, _ = env.postJSON("/api/point-budget/save", map[string]any{"user": "jx-test", "period": "year"}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, raw = env.postJSON("/api/point-budget/grant", map[string]any{
		"user": "jx-test", "points": 3, "expiresAt": "2026-12-31", "note": "补偿",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	id, _ := decodeMap(t, raw)["id"].(float64)
	if id <= 0 {
		t.Fatalf("grant id = %v", id)
	}

	resp, raw = env.get("/api/point-budgets")
	mustStatus(t, resp, http.StatusOK)
	first, _ := decodeMap(t, raw)["budgets"].([]any)[0].(map[string]any)
	if limit, _ := first["limitPoints"].(float64); limit != 8 {
		t.Fatalf("limitPoints after grant = %v, want 8", first["limitPoints"])
	}
	if grants, _ := first["grantPoints"].(float64); grants != 3 {
		t.Fatalf("grantPoints = %v, want 3", grants)
	}

	// 4 points of usage in the current month bucket.
	if err := env.srv.store.RecordPointsBatch(context.Background(), []store.PointRecord{{
		UserKey:               "jx-test",
		At:                    time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC),
		Day:                   "2026-11-06",
		BillingWeightedTokens: 40000,
	}}); err != nil {
		t.Fatalf("seed point usage: %v", err)
	}

	resp, raw = env.get("/api/point-budgets")
	mustStatus(t, resp, http.StatusOK)
	if used, _ := decodeMap(t, raw)["budgets"].([]any)[0].(map[string]any)["usedPoints"].(float64); used != 4 {
		t.Fatalf("usedPoints = %v, want 4", used)
	}

	resp, raw = env.postJSON("/api/point-budget/reset", map[string]any{"user": "jx-test"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if baseline, _ := decodeMap(t, raw)["resetBaselineWeighted"].(float64); baseline != 40000 {
		t.Fatalf("reset baseline = %v, want 40000", baseline)
	}

	resp, raw = env.get("/api/point-budgets")
	mustStatus(t, resp, http.StatusOK)
	afterReset := decodeMap(t, raw)["budgets"].([]any)[0].(map[string]any)
	if used, _ := afterReset["usedPoints"].(float64); used != 0 {
		t.Fatalf("usedPoints after reset = %v, want 0", used)
	}
	if baseline, _ := afterReset["baselineWeighted"].(float64); baseline != 40000 {
		t.Fatalf("baselineWeighted = %v, want 40000", baseline)
	}

	resp, _ = env.postJSON("/api/point-budget/grant/revoke", map[string]any{"id": id}, csrf)
	mustStatus(t, resp, http.StatusOK)
	resp, raw = env.get("/api/point-budgets")
	mustStatus(t, resp, http.StatusOK)
	if limit, _ := decodeMap(t, raw)["budgets"].([]any)[0].(map[string]any)["limitPoints"].(float64); limit != 5 {
		t.Fatalf("limitPoints after revoke = %v, want 5", limit)
	}

	resp, raw = env.get("/api/point-grants?user=jx-test")
	mustStatus(t, resp, http.StatusOK)
	if count, _ := decodeMap(t, raw)["count"].(float64); count != 1 {
		t.Fatalf("grants count = %v, want 1", count)
	}

	resp, _ = env.postJSON("/api/point-budget/settings", map[string]any{
		"defaultPeriod": "week", "allowSelfSelect": false, "cacheReadFactor": 0.2,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if settings := env.cfg.Current().PointSettings; settings.DefaultPeriod != "week" || settings.AllowSelfSelect || settings.CacheReadFactor != 0.2 {
		t.Fatalf("point settings not applied: %+v", settings)
	}

	resp, _ = env.postJSON("/api/profile-point-limits/save", map[string]any{
		"limits": map[string]any{
			"GLM": map[string]any{
				"users": map[string]any{
					"jx-test": map[string]any{"enabled": true, "points": 2, "period": "month"},
				},
			},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	cap := env.cfg.Current().ProfilePointLimits["GLM"]
	if cap == nil || cap.Users["jx-test"] == nil || cap.Users["jx-test"].Points != 2 {
		t.Fatalf("profile point limit not applied: %+v", cap)
	}

	resp, _ = env.postJSON("/api/point-budget/bulk", map[string]any{
		"users": []string{"jx-old"}, "budgetPoints": 1, "period": "day",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if budget := env.cfg.Current().PointBudgets["jx-old"]; budget == nil || budget.BudgetPoints != 1 || budget.Period != "day" {
		t.Fatalf("bulk budget not applied: %+v", budget)
	}
}

func TestScheduleGroupsRulesAndOverride(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, raw := env.get("/api/schedule")
	mustStatus(t, resp, http.StatusOK)
	sched := decodeMap(t, raw)
	eff, _ := sched["effective"].(map[string]any)["anthropic"].(map[string]any)
	if eff["group"] != "day" || eff["source"] != "rule" {
		t.Fatalf("effective schedule = %v, want rule/day", eff)
	}

	// Clear the seeded rule first: replacing the group table while a rule
	// still references the old group is rejected by reference validation.
	resp, _ = env.postJSON("/api/schedule/rules", map[string]any{
		"protocol": "anthropic", "rules": []any{},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, _ = env.postJSON("/api/schedule/groups", map[string]any{
		"protocol": "anthropic",
		"groups": map[string]any{
			"night":   map[string]any{"members": []string{"GLM"}},
			"special": map[string]any{"members": []string{"GLM", "Kimi"}},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, _ = env.postJSON("/api/schedule/rules", map[string]any{
		"protocol": "anthropic",
		"rules": []any{
			map[string]any{"days": []int{1, 2, 3, 4, 5}, "start": "09:00", "end": "18:00", "group": "night"},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	_, raw = env.get("/api/schedule")
	eff, _ = decodeMap(t, raw)["effective"].(map[string]any)["anthropic"].(map[string]any)
	if eff["group"] != "night" || eff["source"] != "rule" {
		t.Fatalf("effective = %v, want night/rule", eff)
	}

	resp, _ = env.postJSON("/api/schedule/override", map[string]any{
		"protocol": "anthropic", "action": "set", "group": "special", "until": "2026-12-31T00:00:00Z",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	_, raw = env.get("/api/schedule")
	eff, _ = decodeMap(t, raw)["effective"].(map[string]any)["anthropic"].(map[string]any)
	if eff["group"] != "special" || eff["source"] != "override" {
		t.Fatalf("effective = %v, want special/override", eff)
	}

	resp, _ = env.postJSON("/api/schedule/override", map[string]any{
		"protocol": "anthropic", "action": "clear",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	_, raw = env.get("/api/schedule")
	eff, _ = decodeMap(t, raw)["effective"].(map[string]any)["anthropic"].(map[string]any)
	if eff["group"] != "night" || eff["source"] != "rule" {
		t.Fatalf("effective after clear = %v, want night/rule", eff)
	}

	// The rule references "night", so deleting it must be refused.
	resp, _ = env.postJSON("/api/schedule/groups-delete", map[string]any{
		"protocol": "anthropic", "group": "night",
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.postJSON("/api/schedule/groups-rename", map[string]any{
		"protocol": "anthropic", "from": "night", "to": "evening",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if rules := env.cfg.Current().ScheduleRules["anthropic"]; len(rules) != 1 || rules[0].Group != "evening" {
		t.Fatalf("rename did not rewrite rule reference: %+v", rules)
	}

	resp, _ = env.postJSON("/api/schedule/rules", map[string]any{
		"protocol": "anthropic",
		"rules": []any{
			map[string]any{"days": []int{1}, "start": "09:00", "group": "evening"},
		},
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.postJSON("/api/schedule/groups", map[string]any{
		"protocol": "anthropic",
		"groups":   map[string]any{"empty": map[string]any{"members": []string{}}},
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)

	resp, _ = env.postJSON("/api/schedule/rules", map[string]any{
		"protocol": "bogus", "rules": []any{},
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
}

func TestNotifierMaskAndTest(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	// With no channels configured the test endpoint never touches the
	// network: it reports that no channel is configured.
	resp, raw := env.postJSON("/api/notifier/test", map[string]any{}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if _, present := decodeMap(t, raw)["errors"]; !present {
		t.Fatalf("empty notifier test did not report per-channel errors: %s", raw)
	}

	resp, raw = env.postJSON("/api/notifier/save", map[string]any{
		"notifier": map[string]any{
			"enabled":            true,
			"feishuWebhook":      "https://open.feishu.cn/open-apis/bot/v2/hook/abc",
			"serverchanSendKey":  "SCT123456789ABC",
			"minIntervalSeconds": 120,
		},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, raw = env.get("/api/notifier")
	mustStatus(t, resp, http.StatusOK)
	view, _ := decodeMap(t, raw)["notifier"].(map[string]any)
	if key, _ := view["serverchanSendKey"].(string); key != "***" {
		t.Fatalf("serverchanSendKey = %q, want masked ***", key)
	}
	if webhook, _ := view["feishuWebhook"].(string); webhook != "https://open.feishu.cn/open-apis/bot/v2/hook/abc" {
		t.Fatalf("feishuWebhook = %q", webhook)
	}
	if enabled, _ := view["enabled"].(bool); !enabled {
		t.Fatalf("notifier enabled flag not applied")
	}
	if interval, _ := view["minIntervalSeconds"].(float64); interval != 120 {
		t.Fatalf("minIntervalSeconds = %v", view["minIntervalSeconds"])
	}

	// An empty secret means "keep the stored value"; a masked value too.
	resp, _ = env.postJSON("/api/notifier/save", map[string]any{
		"notifier": map[string]any{"serverchanSendKey": ""},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if key := env.cfg.Current().Notifier.ServerchanSendKey; key != "SCT123456789ABC" {
		t.Fatalf("empty secret overwrote the stored key: %q", key)
	}
	resp, _ = env.postJSON("/api/notifier/save", map[string]any{
		"notifier": map[string]any{"serverchanSendKey": "***"},
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if key := env.cfg.Current().Notifier.ServerchanSendKey; key != "SCT123456789ABC" {
		t.Fatalf("masked secret overwrote the stored key: %q", key)
	}

	resp, _ = env.postJSON("/api/notifier/save", map[string]any{
		"notifier": map[string]any{"feishuWebhook": "not-a-url"},
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
}

func TestQuotaRequestsUpdateAndGrant(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()
	ctx := context.Background()

	resp, _ := env.postJSON("/api/quota-pool/create", map[string]any{
		"name": "team-b", "label": "Team B", "dailyTokenLimit": 900,
	}, csrf)
	mustStatus(t, resp, http.StatusOK)

	id, err := env.srv.store.CreateQuotaRequest(ctx, store.QuotaRequest{
		UserKey:   "jx-test",
		Username:  "测试账号",
		Reason:    "项目需要更多额度",
		Amount:    500,
		Pool:      "team-b",
		CreatedAt: "2026-11-06T02:00:00Z",
	})
	if err != nil {
		t.Fatalf("seed quota request: %v", err)
	}

	resp, raw := env.get("/api/quota-requests?status=pending")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	if pending, _ := body["pending"].(float64); pending != 1 {
		t.Fatalf("pending = %v, want 1", body["pending"])
	}
	rows, _ := body["requests"].([]any)
	if len(rows) != 1 {
		t.Fatalf("requests = %v", rows)
	}
	if label, _ := rows[0].(map[string]any)["poolLabel"].(string); label != "Team B" {
		t.Fatalf("poolLabel = %q, want Team B", label)
	}

	resp, raw = env.postJSON("/api/quota-request/update", map[string]any{
		"id": id, "status": "approved", "admin_note": "已批准",
	}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if stored, _ := decodeMap(t, raw)["status"].(string); stored != "handled" {
		t.Fatalf("stored status = %q, want handled", stored)
	}

	resp, _ = env.postJSON("/api/quota-request/update", map[string]any{
		"id": id, "status": "rejected",
	}, csrf)
	mustStatus(t, resp, http.StatusConflict)

	// A second pending request can be granted, which appends today's bonus.
	grantID, err := env.srv.store.CreateQuotaRequest(ctx, store.QuotaRequest{
		UserKey:   "jx-test",
		Username:  "测试账号",
		Reason:    "临时加量",
		Amount:    500,
		Pool:      "team-b",
		CreatedAt: "2026-11-06T03:00:00Z",
	})
	if err != nil {
		t.Fatalf("seed second quota request: %v", err)
	}
	resp, raw = env.postJSON("/api/quota-request/grant", map[string]any{"id": grantID}, csrf)
	mustStatus(t, resp, http.StatusOK)
	if bonus, _ := decodeMap(t, raw)["bonus"].(float64); bonus != 500 {
		t.Fatalf("grant bonus = %v, want 500", bonus)
	}
	op, found, err := env.srv.store.GetQuotaDailyOps(ctx, "team-b", "jx-test", "2026-11-06")
	if err != nil || !found || op.Bonus != 500 {
		t.Fatalf("grant did not write daily op: %+v found=%v err=%v", op, found, err)
	}
	resp, _ = env.postJSON("/api/quota-request/grant", map[string]any{"id": grantID}, csrf)
	mustStatus(t, resp, http.StatusConflict)

	resp, _ = env.postJSON("/api/quota-request/update", map[string]any{
		"id": grantID, "status": "maybe",
	}, csrf)
	mustStatus(t, resp, http.StatusBadRequest)
	resp, _ = env.postJSON("/api/quota-request/update", map[string]any{
		"id": 999999, "status": "rejected",
	}, csrf)
	mustStatus(t, resp, http.StatusNotFound)
}

func TestWave3UnauthenticatedAndAudit(t *testing.T) {
	env := newTestEnv(t)

	resp, _ := env.get("/api/quota-pools")
	mustStatus(t, resp, http.StatusUnauthorized)
	resp, _ = env.postJSON("/api/quota-pool/save", map[string]any{"pool": "GLM"}, "")
	mustStatus(t, resp, http.StatusUnauthorized)
	resp, _ = env.get("/api/schedule")
	mustStatus(t, resp, http.StatusUnauthorized)

	csrf := env.login()
	resp, _ = env.postJSON("/api/quota-pool/save", map[string]any{"pool": "GLM", "label": "GLM"}, csrf)
	mustStatus(t, resp, http.StatusOK)
	resp, _ = env.postJSON("/api/point-budget/save", map[string]any{"user": "jx-test", "budgetPoints": 2}, csrf)
	mustStatus(t, resp, http.StatusOK)

	resp, raw := env.get("/api/audit-log?limit=100")
	mustStatus(t, resp, http.StatusOK)
	rows, _ := decodeMap(t, raw)["rows"].([]any)
	if len(rows) == 0 {
		t.Fatalf("audit log is empty after writes")
	}
	var sawAdmin bool
	for _, rawRow := range rows {
		row, _ := rawRow.(map[string]any)
		if category, _ := row["category"].(string); category == "admin" {
			sawAdmin = true
		}
	}
	if !sawAdmin {
		t.Fatalf("no admin-category audit rows: %v", rows)
	}
}
