package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestCacheInsights(t *testing.T) {
	e := newReviewTestEnv(t)
	ctx := context.Background()
	_, err := e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO usage_daily_model(profile, date, user_key, model, requests, input_tokens, output_tokens, weighted_tokens, cache_creation, cache_read)
VALUES(?,?,?,?,?,?,?,?,?,?)`), "glm", "2026-11-30", "jx-test", "glm-5.3", 10, 100000, 2000, 120000, 40000, 50000)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.db.ExecContext(ctx, e.srv.d.Rebind(`INSERT INTO usage_session(profile, user_key, session, date, first_seen, last_seen, input_tokens, output_tokens, requests, cache_creation, cache_read, client)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`), "glm", "jx-test", "sess-low", "2026-11-30", "2026-11-30T10:00:00Z", "2026-11-30T10:10:00Z", 50000, 1000, 5, 30000, 0, "claude-cli")
	if err != nil {
		t.Fatal(err)
	}
	e.login()
	res, body := e.get("/api/cache-insights?from=2026-11-01&to=2026-12-01")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.StatusCode, body)
	}
	text := string(body)
	for _, want := range []string{"hitRate", "glm-5.3", "jx-test", "sess-low", "suggestions"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in %s", want, text)
		}
	}
	// 50000/(100000+50000) = 33.3%
	if !strings.Contains(text, "33.3") {
		t.Fatalf("unexpected hit rate: %s", text)
	}
}
