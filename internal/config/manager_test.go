package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestManagerUpdateSwapsAndNotifies(t *testing.T) {
	m := NewManager("", Default())
	var seen *Config
	m.OnChange(func(c *Config) { seen = c })

	if err := m.Update(context.Background(), func(c *Config) error {
		c.Profiles = map[string]*Profile{
			"P1": {Suffix: "p1", Upstream: "https://example.com", Protocol: ProtocolAnthropic},
		}
		return nil
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if m.Version() != 2 {
		t.Fatalf("version = %d", m.Version())
	}
	if seen == nil || seen.Profiles["P1"] == nil {
		t.Fatal("listener not notified with new config")
	}
	if _, ok := m.Current().ProfileBySuffix("p1"); !ok {
		t.Fatal("new snapshot missing profile")
	}
}

func TestManagerUpdateRejectedLeavesSnapshot(t *testing.T) {
	m := NewManager("", Default())
	before := m.Version()
	err := m.Update(context.Background(), func(c *Config) error {
		c.Database.Driver = "oracle"
		return nil
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
	if m.Version() != before {
		t.Fatal("version changed on rejected update")
	}
}

func TestManagerPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	m := NewManager(path, Default())
	if err := m.Update(context.Background(), func(c *Config) error {
		c.Database.Driver = "postgres"
		c.Database.DSN = "postgres://localhost/cc"
		return nil
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("config file not written: %v", err)
	}
	reloaded, err := Load(path)
	if err != nil || reloaded.Database.Driver != "postgres" {
		t.Fatalf("reload = %+v, err=%v", reloaded, err)
	}
}
