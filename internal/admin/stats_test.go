package admin

import (
	"context"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/store"
)

var statsTestTime = time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC) // 10:00 Beijing

func seedStats(t *testing.T, srv *Server) {
	t.Helper()
	ctx := context.Background()
	at := statsTestTime
	events := []store.UsageEvent{
		{
			Profile: "glm", UserKey: "jx-test", UserName: "测试账号", Date: "2026-11-06", Hour: "10:00",
			Model: "glm-4.5", Client: "claude-cli", At: at,
			InputTokens: 100, OutputTokens: 50, Requests: 1, CacheCreation: 10, CacheRead: 20, WeightedTokens: 150,
		},
		{
			Profile: "kimi", UserKey: "jx-test", UserName: "测试账号", Date: "2026-11-06", Hour: "10:30",
			Model: "kimi-k2", Client: "codex", At: at.Add(30 * time.Minute),
			InputTokens: 20, OutputTokens: 10, Requests: 1, WeightedTokens: 30,
		},
	}
	if err := srv.store.RecordUsageBatch(ctx, events); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if err := srv.store.InsertError(ctx, store.ErrorEvent{
		Profile: "glm", Time: "2026-11-06T10:00:00Z", UserName: "测试账号", UserKey: "jx-test",
		StatusCode: 429, Error: "quota exceeded", Path: "/v1/messages", Model: "glm-4.5",
	}); err != nil {
		t.Fatalf("seed error: %v", err)
	}
}

func TestStatsAggregateAndMask(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	seedStats(t, env.srv)

	resp, raw := env.get("/api/stats?profile=all&section=users")
	mustStatus(t, resp, 200)
	data := decodeMap(t, raw)
	if data["profileView"] != "all" {
		t.Fatalf("profileView = %v", data["profileView"])
	}
	if _, ok := data["models"]; ok {
		t.Fatalf("section=users must not include models: %v", keysOf(data))
	}
	users, ok := data["users"].(map[string]any)
	if !ok || len(users) != 1 {
		t.Fatalf("users = %#v", data["users"])
	}
	u, ok := users["jx-test****"].(map[string]any)
	if !ok {
		t.Fatalf("masked user missing: %#v", users)
	}
	if u["totalInputTokens"].(float64) != 120 || u["totalOutputTokens"].(float64) != 60 {
		t.Fatalf("user totals = %#v", u)
	}
	if got := u["lastActive"]; got != "2026-11-06T02:30:00.000Z" {
		t.Fatalf("lastActive = %v, want latest event time", got)
	}
	daily, ok := data["daily"].(map[string]any)
	if !ok || daily["2026-11-06"] == nil {
		t.Fatalf("daily = %#v", data["daily"])
	}
	resp, raw = env.get("/api/stats?profile=all&section=errors")
	mustStatus(t, resp, 200)
	errData := decodeMap(t, raw)
	errors, ok := errData["errors"].([]any)
	if !ok || len(errors) != 1 {
		t.Fatalf("errors = %#v", errData["errors"])
	}
	if _, leaked := errors[0].(map[string]any)["userKey"]; leaked {
		t.Fatalf("errors must not expose userKey: %#v", errors[0])
	}
}

func TestStatsProfileViewAndErrors(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	seedStats(t, env.srv)

	resp, raw := env.get("/api/stats?profile=glm")
	mustStatus(t, resp, 200)
	data := decodeMap(t, raw)
	if data["profileView"] != "GLM" || data["profileSuffix"] != "glm" {
		t.Fatalf("profile view = %v / %v", data["profileView"], data["profileSuffix"])
	}
	upstream, _ := data["upstream"].(string)
	if upstream == "" || strings.Contains(upstream, "secret") || strings.Contains(upstream, "sk-real") {
		t.Fatalf("upstream must be sanitized: %q", upstream)
	}
	users, _ := data["users"].(map[string]any)
	if len(users) != 1 || users["jx-test****"] == nil {
		t.Fatalf("single profile users = %#v", users)
	}
	resp, raw = env.get("/api/stats?profile=glm&section=detail")
	mustStatus(t, resp, 200)
	detail := decodeMap(t, raw)
	if _, ok := detail["models"]; ok {
		t.Fatalf("section=detail must not include models")
	}
	if detail["profileView"] != "GLM" {
		t.Fatalf("detail profileView = %v", detail["profileView"])
	}
	_ = raw

	resp, _ = env.get("/api/stats?profile=nope")
	mustStatus(t, resp, 404)

	resp, _ = env.get("/api/stats?protocol=bogus")
	mustStatus(t, resp, 400)
	resp, _ = env.get("/api/stats?section=nope")
	mustStatus(t, resp, 400)
}

func TestStatsProtocolFilterAndSectionKeys(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	seedStats(t, env.srv)

	resp, raw := env.get("/api/stats?protocol=responses&section=profiles")
	mustStatus(t, resp, 200)
	data := decodeMap(t, raw)
	if data["protocolView"] != "responses" {
		t.Fatalf("protocolView = %v", data["protocolView"])
	}
	for _, key := range []string{"profiles", "profileSummaries", "profileView", "protocolView"} {
		if _, ok := data[key]; !ok {
			t.Fatalf("missing key %q in %v", key, keysOf(data))
		}
	}
	if _, ok := data["users"]; ok {
		t.Fatalf("section=profiles must not include users")
	}

	resp, raw = env.get("/api/stats")
	mustStatus(t, resp, 200)
	full := decodeMap(t, raw)
	if _, ok := full["userQuotaMatrix"]; !ok {
		t.Fatalf("full view must include userQuotaMatrix: %v", keysOf(full))
	}
	if _, ok := full["modelRateBoard"]; !ok {
		t.Fatalf("full view must include modelRateBoard")
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestStatsUserAndDateFilter(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	seedStats(t, env.srv)
	ctx := context.Background()
	// Second user on a different day so the filters are observable.
	if err := env.srv.store.RecordUsageBatch(ctx, []store.UsageEvent{{
		Profile: "glm", UserKey: "jx-other", UserName: "另一账号", Date: "2026-11-05", Hour: "09:00",
		Model: "glm-4.5", Client: "curl", At: statsTestTime.AddDate(0, 0, -1),
		InputTokens: 10, OutputTokens: 5, Requests: 1, WeightedTokens: 15,
	}}); err != nil {
		t.Fatalf("seed second user: %v", err)
	}

	resp, raw := env.get("/api/stats?section=users&user=jx-other")
	mustStatus(t, resp, 200)
	data := decodeMap(t, raw)
	users := data["users"].(map[string]any)
	if len(users) != 1 || users["jx-other****"] == nil {
		t.Fatalf("user filter users = %#v", users)
	}
	if len(data["daily"].(map[string]any)) != 1 {
		t.Fatalf("user filter daily = %#v", data["daily"])
	}

	resp, raw = env.get("/api/stats?section=users&start=2026-11-06&end=2026-11-06")
	mustStatus(t, resp, 200)
	data = decodeMap(t, raw)
	users = data["users"].(map[string]any)
	if len(users) != 1 || users["jx-test****"] == nil {
		t.Fatalf("date filter users = %#v", users)
	}
	if data["daily"].(map[string]any)["2026-11-05"] != nil {
		t.Fatalf("date filter leaked older day: %#v", data["daily"])
	}
}
func TestQuotaMatrixSkipsPointsMembers(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	limit := int64(10_000)
	if err := env.cfg.Update(context.Background(), func(c *config.Config) error {
		c.QuotaPools["GLM"].DailyTokenLimit = &limit
		c.Profiles["GLM"].Users = map[string]*config.ProfileUser{
			"jx-test":  {},
			"jx-quota": {},
		}
		c.Users["jx-quota"] = &config.User{Username: "额度账号"}
		c.PointBudgets = map[string]*config.PointBudget{
			"jx-test": {Enabled: true, BudgetPoints: 100, Period: "month"},
		}
		return nil
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}
	seedStats(t, env.srv)

	resp, raw := env.get("/api/stats")
	mustStatus(t, resp, 200)
	data := decodeMap(t, raw)
	matrix, ok := data["userQuotaMatrix"].(map[string]any)
	if !ok {
		t.Fatalf("userQuotaMatrix missing: %v", keysOf(data))
	}
	inner, _ := matrix["matrix"].(map[string]any)
	if inner["jx-quota****"] == nil {
		t.Fatalf("quota member missing from matrix: %#v", inner)
	}
	if inner["jx-test****"] != nil {
		t.Fatalf("points member must not have quota cells: %#v", inner["jx-test****"])
	}
}

func TestQuotaDailyOpRejectsPointsMember(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()
	limit := int64(10_000)
	if err := env.cfg.Update(context.Background(), func(c *config.Config) error {
		c.QuotaPools["GLM"].DailyTokenLimit = &limit
		c.PointBudgets = map[string]*config.PointBudget{
			"jx-test": {Enabled: true, BudgetPoints: 100, Period: "month"},
		}
		return nil
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}

	resp, raw := env.postJSON("/api/quota/daily-op", map[string]any{
		"pool": "GLM", "user": "jx-test", "action": "bonus", "amount": 100,
	}, csrf)
	mustStatus(t, resp, 400)
	body := decodeMap(t, raw)
	if body["error"] == nil && body["code"] != "points_member_not_in_pool" {
		t.Fatalf("unexpected error body: %#v", body)
	}
}
