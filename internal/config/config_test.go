package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultIsValid(t *testing.T) {
	if err := Default().Validate(); err != nil {
		t.Fatalf("default config must be valid: %v", err)
	}
}

func TestValidateRejectsUnknownDriver(t *testing.T) {
	cfg := Default()
	cfg.Database.Driver = "oracle"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for unknown driver")
	}
}

func TestLoadReadsJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"server":{"listen":"127.0.0.1:6790"},"database":{"driver":"sqlite","dsn":"x.db"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Server.Listen != "127.0.0.1:6790" {
		t.Fatalf("listen = %q", cfg.Server.Listen)
	}
	if cfg.Database.Driver != "sqlite" || cfg.Database.DSN != "x.db" {
		t.Fatalf("database = %+v", cfg.Database)
	}
}

func TestLoadLegacyConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	legacy := `{
		"port": 6789,
		"dashboardPassword": "secret",
		"proxy": {"timeout": 191000, "maxRetries": 3, "retryableStatusCodes": [429, 502]},
		"profiles": {
			"GLM": {
				"upstream": "https://api.example.com",
				"suffix": "glm",
				"isDefault": true,
				"protocol": "anthropic",
				"allowedModels": ["glm-5"],
				"users": {"jx-abc": {"key": "real-key", "disabled": false}}
			}
		},
		"users": {"jx-abc": {"username": "alice", "disabled": false, "superUser": true}},
		"scheduleGroups": {"anthropic": {"morning": {"protocol": "anthropic", "members": ["GLM"]}}},
		"scheduleRules": {"anthropic": [{"days": [1,2,3,4,5], "start": "09:00", "end": "12:00", "group": "morning"}]}
	}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load legacy: %v", err)
	}
	if cfg.Port != 6789 {
		t.Fatalf("port = %d", cfg.Port)
	}
	if cfg.Server.Listen != ":6789" {
		t.Fatalf("listen = %q", cfg.Server.Listen)
	}
	p, ok := cfg.ProfileBySuffix("glm")
	if !ok || p.Upstream != "https://api.example.com" {
		t.Fatalf("profile = %+v, ok=%v", p, ok)
	}
	if p.Name != "GLM" {
		t.Fatalf("profile name = %q", p.Name)
	}
	if got, ok := p.ProfileUserFor("jx-abc"); !ok || got.Key != "real-key" {
		t.Fatalf("profile user = %+v, ok=%v", got, ok)
	}
	if !cfg.IsSuperUser("jx-abc") {
		t.Fatal("expected super user")
	}
	def, ok := cfg.DefaultProfile(ProtocolAnthropic)
	if !ok || def.Name != "GLM" {
		t.Fatalf("default profile = %+v", def)
	}
	if len(cfg.ScheduleRules["anthropic"]) != 1 {
		t.Fatalf("schedule rules = %+v", cfg.ScheduleRules)
	}
}

func TestLoadYAML(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := "database:\n  driver: postgres\n  dsn: postgres://localhost/cc\nserver:\n  listen: ':7000'\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load yaml: %v", err)
	}
	if cfg.Server.Listen != ":7000" || cfg.Database.Driver != "postgres" {
		t.Fatalf("config = %+v", cfg)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "absent.json")); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestSaveRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := Default()
	cfg.Database.Driver = "postgres"
	cfg.Database.DSN = "postgres://localhost/cc"
	cfg.Profiles = map[string]*Profile{
		"P1": {Suffix: "p1", Upstream: "https://example.com", Protocol: ProtocolAnthropic},
	}
	if err := Save(path, cfg); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if loaded.Profiles["P1"] == nil || loaded.Profiles["P1"].Name != "P1" {
		t.Fatalf("profiles = %+v", loaded.Profiles)
	}
}

func TestApplyDefaultsLeavesEmptyRealKeyUnusable(t *testing.T) {
	cfg := Default()
	cfg.Profiles = map[string]*Profile{
		"GLM": {
			Suffix:   "glm",
			Protocol: ProtocolAnthropic,
			Users: map[string]*ProfileUser{
				"jx-empty": {Key: ""},
				"jx-self":  {Key: "jx-self"},
				"jx-real":  {Key: "sk-real"},
			},
		},
	}
	cfg.applyDefaults()
	p := cfg.Profiles["GLM"]
	if p.Users["jx-empty"].Key != "" {
		t.Fatalf("empty key must stay empty, got %q", p.Users["jx-empty"].Key)
	}
	if p.Users["jx-self"].Key != "" {
		t.Fatalf("virtual key placeholder must be cleared, got %q", p.Users["jx-self"].Key)
	}
	if p.Users["jx-real"].Key != "sk-real" {
		t.Fatalf("real key must be preserved")
	}
	if got := cfg.AccessibleProfiles("jx-empty", false, ProtocolAnthropic); len(got) != 0 {
		t.Fatalf("empty key member must not be allowed, got %d profiles", len(got))
	}
	if got := cfg.AccessibleProfiles("jx-real", false, ProtocolAnthropic); len(got) != 1 {
		t.Fatalf("real key member must keep access, got %d profiles", len(got))
	}
}
