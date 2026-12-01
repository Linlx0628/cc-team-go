package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestCostAttributionProjectAndRepo(t *testing.T) {
	e := newReviewTestEnv(t)
	ctx := context.Background()
	_, err := e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO project_usage_daily(date, project, profile, user_key, model, requests, input_tokens, output_tokens, cache_creation, cache_read, weighted_tokens, billing_weighted_tokens)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`), "2026-11-30", "charging-pile", "glm", "jx-test", "glm-5.3", 4, 1000, 500, 0, 0, 1500, 1500)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO code_review_runs(id, repo_id, repo_name, trigger, status, comments_count, resolved, input_tokens, output_tokens, created_at)
VALUES(?,?,?,?,?,?,?,?,?,?)`), 201, "repo1", "演示仓库", "push", "success", 2, 0, 2000, 300, "2026-11-30T10:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	e.login()
	res, body := e.get("/api/cost-attribution?dimension=project&from=2026-11-01&to=2026-12-01")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("project status=%d body=%s", res.StatusCode, body)
	}
	if !strings.Contains(string(body), "charging-pile") || !strings.Contains(string(body), "totalWeightedTokens") {
		t.Fatalf("unexpected project payload: %s", body)
	}
	res, body = e.get("/api/cost-attribution?dimension=repo&from=2026-11-01&to=2026-12-01")
	if res.StatusCode != http.StatusOK || !strings.Contains(string(body), "演示仓库") || !strings.Contains(string(body), "\"unresolved\":1") {
		t.Fatalf("unexpected repo payload: %s", body)
	}
	res, body = e.get("/api/cost-attribution?dimension=project&from=2026-11-01&to=2026-12-01&format=csv")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/csv") {
		t.Fatalf("csv status=%d ct=%q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), "维度,名称") || !strings.Contains(string(body), "charging-pile") {
		t.Fatalf("unexpected csv: %s", body)
	}
}
