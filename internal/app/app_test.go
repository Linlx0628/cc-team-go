package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"cc-team-go/internal/config"
)

// newTestConfig writes a config file pointing at the mock upstream.
func newTestConfig(t *testing.T, upstream string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = filepath.Join(dir, "app.db")
	truth := true
	cfg.Database.AutoMigrate = &truth
	cfg.Admin.PasswordHash = ""
	cfg.Admin.SessionTTLHours = 24
	cfg.Proxy.UpstreamRequestGzip = "off" // tests don't exercise request gzip
	cfg.Profiles = map[string]*config.Profile{
		"glm": {
			Suffix:        "glm",
			IsDefault:     true,
			Protocol:      config.ProtocolAnthropic,
			Upstream:      upstream,
			AllowedModels: []string{"glm-5"},
			BillingType:   "token",
			Users:         map[string]*config.ProfileUser{"jx-test": {Key: "real-upstream-key"}},
		},
		"codex": {
			Suffix:        "codex",
			IsDefault:     true,
			Protocol:      config.ProtocolResponses,
			Upstream:      upstream,
			ResponsesPath: "/v1/responses",
			AllowedModels: []string{"gpt-5.1"},
			ModelAliases:  map[string]string{"gpt-main": "gpt-5.1"},
			Users:         map[string]*config.ProfileUser{"jx-test": {Key: "real-upstream-key"}},
		},
	}
	cfg.Users = map[string]*config.User{"jx-test": {Username: "测试成员"}}
	cfg.DefaultProfileGroup = []string{"glm"}
	cfg.ResponsesProfileGroup = []string{"codex"}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func mockAnthropicUpstream(t *testing.T, hits *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"glm-5","content":[{"type":"text","text":"你好"}],"stop_reason":"end_turn","usage":{"input_tokens":100,"output_tokens":20,"cache_creation_input_tokens":5,"cache_read_input_tokens":10}}`))
	}))
}

// TestBootEndToEnd proxies one request, records usage asynchronously and
// serves the recorded usage through the admin and member read APIs.
func TestBootEndToEnd(t *testing.T) {
	hits := 0
	upstream := mockAnthropicUpstream(t, &hits)
	defer upstream.Close()
	cfgPath := newTestConfig(t, upstream.URL)

	a, err := Boot(cfgPath, Options{WithAdmin: true})
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	defer a.Close()

	if err := a.Hooks().Ready(); err != nil {
		t.Fatalf("ready: %v", err)
	}

	mux := http.NewServeMux()
	a.Hooks().Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Proxy one Anthropic messages request with the virtual key.
	body := `{"model":"glm-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "jx-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if hits != 1 {
		t.Fatalf("upstream hits = %d, want 1", hits)
	}

	// Legacy suffix entry point must reach the gateway too.
	req, _ = http.NewRequest(http.MethodPost, srv.URL+"/glm/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", "jx-test")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("suffix request: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("suffix /glm/v1/messages status = %d, want 200", resp.StatusCode)
	}

	// Models are synthesised locally.
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer jx-test")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("models request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("models status = %d", resp.StatusCode)
	}

	// Flush the async writer before reading aggregates.
	if err := a.Store.Shutdown(context.Background()); err != nil {
		t.Logf("store shutdown: %v", err)
	}

	// Admin stats sees the recorded usage (auth disabled in test config).
	resp, err = http.Get(srv.URL + "/api/stats")
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stats status = %d", resp.StatusCode)
	}
	var payload struct {
		Users map[string]struct {
			TotalRequests int64 `json:"totalRequests"`
		} `json:"users"`
		Daily map[string]map[string]struct {
			Requests int64 `json:"requests"`
		} `json:"daily"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if len(payload.Users) != 1 {
		t.Fatalf("stats users = %+v", payload.Users)
	}
	u, ok := payload.Users["jx-test****"]
	if !ok || u.TotalRequests != 2 { // /v1/messages + /glm/v1/messages
		t.Fatalf("stats users = %+v", payload.Users)
	}
	if len(payload.Daily) != 1 {
		t.Fatalf("stats daily = %+v", payload.Daily)
	}

	// Member usage works with the same virtual key.
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/api/my-usage", nil)
	req.Header.Set("Authorization", "Bearer jx-test")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("my-usage: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("my-usage status = %d", resp.StatusCode)
	}
	var usage map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&usage); err != nil {
		t.Fatalf("decode my-usage: %v", err)
	}
	if _, ok := usage["today"]; !ok {
		t.Fatalf("my-usage payload = %+v", usage)
	}
	if _, ok := usage["quota"]; !ok {
		t.Fatalf("my-usage payload = %+v", usage)
	}

	// Setup script endpoint is public and contains the virtual key.
	resp, err = http.Get(srv.URL + "/api/claude-setup/jx-test")
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("setup status = %d", resp.StatusCode)
	}
}
