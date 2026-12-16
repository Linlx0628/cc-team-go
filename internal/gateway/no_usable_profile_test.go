package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/config"
)

func TestNoUsableProfileReportsRateLimit(t *testing.T) {
	cfg := baseConfig()
	// The legacy fallback profile belongs to an administrator, not this user;
	// the user's only group candidate is temporarily rate-limited.
	fallbackProfile := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, "http://127.0.0.1:1", "sk-anth")
	fallbackProfile.IsDefault = true
	delete(fallbackProfile.Users, "jx-a")
	addProfile(cfg, "anth2", "anth2", config.ProtocolAnthropic, "http://127.0.0.1:1", "sk-anth-2")
	cfg.DefaultProfileGroup = []string{"anth2"}
	g := newTestGateway(t, cfg, Deps{})
	g.markProfileRateLimited("anth2", time.Now().Add(90*time.Second), "test")

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body=%s", res.Code, res.Body.String())
	}
	body := decodeJSON(t, res.Body.Bytes())
	if body["type"] != "rate_limit_exceeded" {
		t.Fatalf("type = %v, want rate_limit_exceeded", body["type"])
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "限流") || !strings.Contains(msg, "恢复") {
		t.Fatalf("message = %q, want rate-limit explanation", msg)
	}
}

func TestNoUsableProfileReportsPointsMismatch(t *testing.T) {
	cfg := baseConfig()
	addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, "http://127.0.0.1:1", "sk-anth")
	cfg.DefaultProfileGroup = []string{"anth1"}
	g := newTestGateway(t, cfg, Deps{RateSelector: testRateSelector{points: true}})

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403; body=%s", res.Code, res.Body.String())
	}
	body := decodeJSON(t, res.Body.Bytes())
	if msg, _ := body["error"].(string); !strings.Contains(msg, "点数计费") {
		t.Fatalf("message = %q, want points explanation", msg)
	}
}
