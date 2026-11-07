// Package config loads and validates process configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
)

// Config is the root configuration document.
type Config struct {
	Listen   string   `json:"listen"`
	Database Database `json:"database"`
	Log      Log      `json:"log"`
}

// Database selects the storage driver and its connection settings.
type Database struct {
	Driver string `json:"driver"`
	DSN    string `json:"dsn"`
}

// Log controls structured logging.
type Log struct {
	Level string `json:"level"`
}

// Default returns the configuration used when no file is provided.
func Default() Config {
	return Config{
		Listen:   ":6789",
		Database: Database{Driver: "postgres"},
		Log:      Log{Level: "info"},
	}
}

// Validate checks invariants that must hold before the process starts.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Listen) == "" {
		return errors.New("listen must not be empty")
	}
	switch c.Database.Driver {
	case "postgres", "mysql", "sqlite":
	default:
		return fmt.Errorf("database.driver must be postgres|mysql|sqlite, got %q", c.Database.Driver)
	}
	return nil
}

// Load reads a JSON config file. An empty path returns validated defaults.
//
// TODO(P0-10): switch to YAML with environment-variable overrides and
// database account separation (migration vs runtime credentials).
func Load(path string) (Config, error) {
	cfg := Default()
	if strings.TrimSpace(path) == "" {
		return cfg, cfg.Validate()
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// SlogLevel maps the configured level to slog.Level.
func (l Log) SlogLevel() slog.Level {
	switch strings.ToLower(strings.TrimSpace(l.Level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
