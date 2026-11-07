package config

import (
	"context"
	"fmt"
	"sync"
)

// Manager owns the live configuration snapshot. Readers take an immutable
// snapshot via Current; writers go through Update, which clones, mutates,
// validates, persists (when a path is configured) and atomically swaps the
// snapshot before notifying listeners.
//
// This replaces the legacy pattern of a single mutable module-level object and
// makes cross-instance config a per-deployment concern (file or config store).
type Manager struct {
	path      string
	mu        sync.RWMutex
	cur       *Config
	version   uint64
	listeners []func(*Config)
}

// NewManager wraps an initial configuration. path may be empty for in-memory
// configurations (tests or env-only deployments).
func NewManager(path string, cfg *Config) *Manager {
	if cfg == nil {
		cfg = Default()
	}
	return &Manager{path: path, cur: cfg, version: 1}
}

// Path returns the backing file path ("" when in-memory).
func (m *Manager) Path() string { return m.path }

// Current returns the current immutable snapshot. Callers must not mutate it.
func (m *Manager) Current() *Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cur
}

// Version returns the monotonic snapshot version.
func (m *Manager) Version() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.version
}

// OnChange registers a listener invoked after every successful Update/Reload.
func (m *Manager) OnChange(fn func(*Config)) {
	if fn == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.listeners = append(m.listeners, fn)
}

// Update applies mutate to a clone, validates and persists it, then swaps the
// snapshot. When persistence fails the in-memory snapshot is left untouched.
func (m *Manager) Update(ctx context.Context, mutate func(*Config) error) error {
	if mutate == nil {
		return fmt.Errorf("nil mutate function")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	m.mu.Lock()
	next := m.cur.Clone()
	if err := mutate(next); err != nil {
		m.mu.Unlock()
		return err
	}
	next.applyDefaults()
	if err := next.Validate(); err != nil {
		m.mu.Unlock()
		return err
	}
	if m.path != "" {
		if err := Save(m.path, next); err != nil {
			m.mu.Unlock()
			return fmt.Errorf("persist config: %w", err)
		}
	}
	m.cur = next
	m.version++
	version := m.version
	listeners := make([]func(*Config), len(m.listeners))
	copy(listeners, m.listeners)
	m.mu.Unlock()

	for _, fn := range listeners {
		fn(next)
	}
	_ = version
	return nil
}

// Reload re-reads the backing file and swaps the snapshot.
func (m *Manager) Reload(ctx context.Context) error {
	if m.path == "" {
		return fmt.Errorf("config manager has no backing file")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	loaded, err := Load(m.path)
	if err != nil {
		return err
	}

	m.mu.Lock()
	m.cur = loaded
	m.version++
	listeners := make([]func(*Config), len(m.listeners))
	copy(listeners, m.listeners)
	m.mu.Unlock()

	for _, fn := range listeners {
		fn(loaded)
	}
	return nil
}
