package admin

import (
	"net/http"
	"testing"
)

func TestPlanModelAnalysis(t *testing.T) {
	env := newTestEnv(t)
	env.login()
	seedStats(t, env.srv)

	resp, raw := env.get("/api/plan-model-analysis?profile=glm&window=7d")
	mustStatus(t, resp, http.StatusOK)
	body := decodeMap(t, raw)
	if body["ok"] != true {
		t.Fatalf("ok = %v", body["ok"])
	}
	if body["profile"] != "glm" {
		t.Fatalf("profile = %v", body["profile"])
	}
	if _, ok := body["summary"].(map[string]any); !ok {
		t.Fatalf("summary missing: %v", body["summary"])
	}
	if _, ok := body["modelAnalysis"].(map[string]any); !ok {
		t.Fatalf("modelAnalysis missing")
	}

	resp, _ = env.get("/api/plan-model-analysis?profile=nope")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown profile status = %d", resp.StatusCode)
	}
}
