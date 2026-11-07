package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLegacyConfigFileLoads guards schema compatibility with the legacy Node
// project. It is skipped unless the old repository is checked out next to this
// one (or CC_LEGACY_CONFIG points at a config.json).
func TestLegacyConfigFileLoads(t *testing.T) {
	path := os.Getenv("CC_LEGACY_CONFIG")
	if path == "" {
		path = filepath.Join("..", "..", "..", "token-monitor", "config.json")
	}
	if _, err := os.Stat(path); err != nil {
		t.Skipf("legacy config not available: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load(%s): %v", path, err)
	}
	if got := len(cfg.Profiles); got == 0 {
		t.Errorf("profiles = %d, want > 0", got)
	}
	if got := len(cfg.Users); got == 0 {
		t.Errorf("users = %d, want > 0", got)
	}
	if cfg.Proxy.MaxRetries == 0 || cfg.Proxy.StreamTimeout == 0 {
		t.Errorf("proxy defaults not applied: %+v", cfg.Proxy)
	}
	// A representative legacy profile must keep its protocol and model aliases.
	foundAnthropic, foundResponses := false, false
	for _, p := range cfg.Profiles {
		switch p.Protocol {
		case ProtocolAnthropic:
			foundAnthropic = true
		case ProtocolResponses:
			foundResponses = true
		}
	}
	if !foundAnthropic || !foundResponses {
		t.Errorf("protocols missing: anthropic=%v responses=%v", foundAnthropic, foundResponses)
	}
	if cfg.CodeReview.Enabled && len(cfg.CodeReview.Repos) == 0 {
		t.Errorf("codeReview enabled but no repos parsed")
	}
	if cfg.UpstreamQuota.Enabled && len(cfg.UpstreamQuota.Providers) == 0 {
		t.Errorf("upstreamQuota enabled but no providers parsed")
	}
	if len(cfg.DefaultProfileGroup) == 0 && len(cfg.ResponsesProfileGroup) == 0 {
		t.Log("legacy config has empty default profile groups (acceptable)")
	}
}
