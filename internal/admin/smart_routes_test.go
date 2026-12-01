package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestSmartRoutingSettingsEndpoints(t *testing.T) {
	env := newTestEnv(t)
	csrf := env.login()

	resp, body := env.get("/api/smart-routing")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status=%d body=%s", resp.StatusCode, body)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := got["config"]; !ok {
		t.Fatalf("missing config: %s", body)
	}

	resp, body = env.postJSON("/api/smart-routing", map[string]any{
		"mode": "bogus", "windowSeconds": 30, "weightLatency": 1.0, "weightErrors": 300.0,
	}, csrf)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid mode status=%d body=%s", resp.StatusCode, body)
	}

	resp, body = env.postJSON("/api/smart-routing", map[string]any{
		"mode": "active", "windowSeconds": 45, "weightLatency": 1.5, "weightErrors": 200.0,
	}, csrf)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("save status=%d body=%s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), `"active"`) {
		t.Fatalf("body=%s", body)
	}
}
