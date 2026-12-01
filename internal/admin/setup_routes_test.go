package admin

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"cc-team-go/internal/config"
)

func TestSetupScripts(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	if err := env.cfg.Update(ctx, func(c *config.Config) error {
		c.Users["jx-setup"] = &config.User{Username: "安装员"}
		c.Profiles["GLM"].Users = map[string]*config.ProfileUser{"jx-setup": {Key: "jx-setup"}}
		c.Profiles["Codex"] = &config.Profile{
			Name:          "Codex",
			Suffix:        "codex",
			Protocol:      config.ProtocolResponses,
			Upstream:      "https://api.example.com/v1",
			AllowedModels: []string{"gpt-5.1"},
			ModelAliases:  map[string]string{"gpt-main": "gpt-5.1"},
			Users:         map[string]*config.ProfileUser{"jx-setup": {Key: "sk-setup"}},
		}
		return nil
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}

	cases := []struct {
		path  string
		wants []string
	}{
		{"/api/claude-setup/jx-setup", []string{"jx-setup", "ANTHROPIC_BASE_URL"}},
		{"/api/claude-setup-win/jx-setup", []string{"jx-setup", "(Windows)"}},
		{"/api/codex-setup/jx-setup", []string{"jx-setup", "gpt-main", "model_providers.ccteam"}},
		{"/api/codex-setup-win/jx-setup", []string{"jx-setup", "gpt-main"}},
	}
	for _, tc := range cases {
		resp, raw := env.get(tc.path)
		mustStatus(t, resp, http.StatusOK)
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Fatalf("%s content-type = %q", tc.path, ct)
		}
		body := string(raw)
		for _, want := range tc.wants {
			if !strings.Contains(body, want) {
				t.Fatalf("%s missing %q in body:\n%s", tc.path, want, body)
			}
		}
	}

	resp, raw := env.get("/api/claude-setup/jx-unknown")
	mustStatus(t, resp, http.StatusNotFound)
	if !strings.HasPrefix(string(raw), "# ") {
		t.Fatalf("reject body = %q", raw)
	}

	resp, raw = env.get("/api/codex-setup/jx-setup")
	mustStatus(t, resp, http.StatusOK)
	if strings.Contains(string(raw), "Claude") {
		t.Fatalf("codex script must not contain Claude setup text")
	}

	// A member without a Responses plan is rejected on codex routes.
	if err := env.cfg.Update(ctx, func(c *config.Config) error {
		c.Users["jx-only-anthropic"] = &config.User{Username: "仅 Claude"}
		c.Profiles["GLM"].Users["jx-only-anthropic"] = &config.ProfileUser{Key: "jx-only-anthropic"}
		return nil
	}); err != nil {
		t.Fatalf("update config: %v", err)
	}
	resp, raw = env.get("/api/codex-setup/jx-only-anthropic")
	mustStatus(t, resp, http.StatusNotFound)
	if !strings.Contains(string(raw), "Responses") {
		t.Fatalf("codex reject body = %q", raw)
	}
}
