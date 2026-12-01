package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"cc-team-go/internal/config"
)

func TestReviewQualityAndGate(t *testing.T) {
	e := newReviewTestEnv(t)
	ctx := context.Background()
	_, err := e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO code_review_runs(id, repo_id, repo_name, trigger, status, comments_count, resolved, created_at)
VALUES(?,?,?,?,?,?,?,?)`), 101, "repo1", "演示仓库", "push", "completed", 3, 0, "2026-11-30T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO code_review_runs(id, repo_id, repo_name, trigger, status, comments_count, resolved, created_at, resolved_at)
VALUES(?,?,?,?,?,?,?,?,?)`), 102, "repo1", "演示仓库", "manual", "completed", 2, 1, "2026-11-28T08:00:00Z", "2026-11-29T08:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	for i, content := range []string{"SQL 注入风险，存在安全问题", "nil pointer 未处理", "建议优化命名"} {
		_, err = e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO code_review_comments(run_id, repo_id, idx, path, content) VALUES(?,?,?,?,?)`), 101, "repo1", i+1, "main.go", content)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO code_review_runs(id, repo_id, repo_name, trigger, status, comments_count, resolved, created_at)
VALUES(?,?,?,?,?,?,?,?)`), 103, "repo1", "演示仓库", "push", "success", 1, 0, "2026-01-01T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	e.login()
	res, body := e.get("/api/review/quality?days=30&repo=repo1")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("quality status=%d body=%s", res.StatusCode, body)
	}
	var q map[string]any
	if err := json.Unmarshal(body, &q); err != nil {
		t.Fatal(err)
	}
	totals := q["totals"].(map[string]any)
	if int(totals["runs"].(float64)) != 2 || int(totals["comments"].(float64)) != 5 {
		t.Fatalf("unexpected totals: %v", totals)
	}
	if int(totals["unresolvedRuns"].(float64)) != 1 || int(totals["unresolvedComments"].(float64)) != 3 {
		t.Fatalf("unexpected unresolved: %v", totals)
	}
	if hours := totals["avgResolveHours"].(float64); hours < 23.9 || hours > 24.1 {
		t.Fatalf("avgResolveHours=%v", hours)
	}
	types := q["topTypes"].([]any)
	if len(types) < 2 {
		t.Fatalf("expected classified issue types, got %v", types)
	}
	foundSecurity := false
	for _, typ := range types {
		if typ.(map[string]any)["type"] == "安全" {
			foundSecurity = true
		}
	}
	if !foundSecurity {
		t.Fatalf("expected a 安全 classification, got %v", types)
	}

	if err := e.cfg.Update(ctx, func(c *config.Config) error { c.CodeReview.GateEnabled = true; return nil }); err != nil {
		t.Fatal(err)
	}

	// Gate: default max unresolved runs 0 blocks; raising to 1 passes.
	res, body = e.get("/api/review/gate?repo=repo1")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("gate status=%d body=%s", res.StatusCode, body)
	}
	var gate map[string]any
	_ = json.Unmarshal(body, &gate)
	if gate["pass"] != false {
		t.Fatalf("gate should fail: %v", gate)
	}
	if int(gate["unresolvedRuns"].(float64)) != 2 || int(gate["unresolvedComments"].(float64)) != 4 {
		t.Fatalf("gate must count backlog outside the 30d window: %v", gate)
	}
	if err := e.cfg.Update(ctx, func(c *config.Config) error {
		c.CodeReview.GateMaxUnresolvedRuns = 2
		c.CodeReview.GateMaxUnresolvedComments = 4
		c.CodeReview.GateEnabled = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	res, body = e.get("/api/review/gate?repo=repo1")
	_ = json.Unmarshal(body, &gate)
	if gate["pass"] != true {
		t.Fatalf("gate should pass after threshold change: %v", gate)
	}

	// Token auth for CI.
	if err := e.cfg.Update(ctx, func(c *config.Config) error { c.CodeReview.GateToken = "ci-token"; return nil }); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, e.base.String()+"/api/review/gate?repo=repo1", nil)
	req.Header.Set("Authorization", "Bearer ci-token")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("gate with token status=%d", resp.StatusCode)
	}
	req2, _ := http.NewRequest(http.MethodGet, e.base.String()+"/api/review/gate?repo=repo1", nil)
	req2.Header.Set("Authorization", "Bearer wrong")
	resp2, err := e.client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("gate with wrong token status=%d", resp2.StatusCode)
	}
}

var _ = time.Now
