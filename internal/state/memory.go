package state

import (
	"context"
	"sync"
	"time"
)

// Memory is an in-process Store for single-node deployments. Expired entries
// are reclaimed lazily on access; Close stops nothing because there are no
// background goroutines.
type Memory struct {
	prefix string

	mu   sync.Mutex
	kv   map[string]memValue
	rate map[string]memWindow
	conc map[string]memConcurrency
}

type memValue struct {
	value     string
	expiresAt time.Time
}

type memWindow struct {
	count   int
	resetAt time.Time
}

type memConcurrency struct {
	count     int
	expiresAt time.Time
}

// NewMemory creates an in-memory store.
func NewMemory(prefix string) *Memory {
	if prefix == "" {
		prefix = "cc:"
	}
	return &Memory{
		prefix: prefix,
		kv:     map[string]memValue{},
		rate:   map[string]memWindow{},
		conc:   map[string]memConcurrency{},
	}
}

func (m *Memory) full(key string) string { return m.prefix + key }

// Allow implements a fixed-window counter.
func (m *Memory) Allow(ctx context.Context, key string, window time.Duration, limit int) (bool, int, time.Time) {
	key = m.full(key)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()

	w, ok := m.rate[key]
	if !ok || now.After(w.resetAt) {
		w = memWindow{resetAt: now.Add(window)}
	}
	w.count++
	m.rate[key] = w
	if limit <= 0 {
		return true, 0, w.resetAt
	}
	remaining := limit - w.count
	if remaining < 0 {
		remaining = 0
	}
	return w.count <= limit, remaining, w.resetAt
}

// Acquire reserves a concurrency slot.
func (m *Memory) Acquire(ctx context.Context, key string, limit int, ttl time.Duration) (bool, int) {
	key = m.full(key)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()

	c, ok := m.conc[key]
	if !ok || now.After(c.expiresAt) {
		c = memConcurrency{}
	}
	if limit > 0 && c.count >= limit {
		return false, c.count
	}
	c.count++
	c.expiresAt = now.Add(ttl)
	m.conc[key] = c
	return true, c.count
}

// Release frees a concurrency slot.
func (m *Memory) Release(ctx context.Context, key string, ttl time.Duration) {
	key = m.full(key)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.conc[key]
	if !ok {
		return
	}
	c.count--
	if c.count <= 0 {
		delete(m.conc, key)
		return
	}
	c.expiresAt = now.Add(ttl)
	m.conc[key] = c
}

// Get returns a string value.
func (m *Memory) Get(ctx context.Context, key string) (string, bool) {
	key = m.full(key)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.kv[key]
	if !ok {
		return "", false
	}
	if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
		delete(m.kv, key)
		return "", false
	}
	return v.value, true
}

// Set stores a string value with an optional TTL.
func (m *Memory) Set(ctx context.Context, key, value string, ttl time.Duration) {
	key = m.full(key)
	var expires time.Time
	if ttl > 0 {
		expires = time.Now().Add(ttl)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kv[key] = memValue{value: value, expiresAt: expires}
}

// SetNX stores value only when the key is absent or expired.
func (m *Memory) SetNX(ctx context.Context, key, value string, ttl time.Duration) bool {
	key = m.full(key)
	now := time.Now()
	var expires time.Time
	if ttl > 0 {
		expires = now.Add(ttl)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.kv[key]; ok && (v.expiresAt.IsZero() || now.Before(v.expiresAt)) {
		return false
	}
	m.kv[key] = memValue{value: value, expiresAt: expires}
	return true
}

// Del removes a key.
func (m *Memory) Del(ctx context.Context, key string) {
	key = m.full(key)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.kv, key)
}

// Ping is always healthy for the memory store.
func (m *Memory) Ping(ctx context.Context) error { return nil }

// Close is a no-op.
func (m *Memory) Close() error { return nil }

// Cleanup drops expired rate-limit and concurrency entries. It is optional;
// call it from a background tick to keep maps from growing in long-lived
// processes with many distinct keys.
func (m *Memory) Cleanup() {
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, w := range m.rate {
		if now.After(w.resetAt) {
			delete(m.rate, k)
		}
	}
	for k, c := range m.conc {
		if now.After(c.expiresAt) {
			delete(m.conc, k)
		}
	}
	for k, v := range m.kv {
		if !v.expiresAt.IsZero() && now.After(v.expiresAt) {
			delete(m.kv, k)
		}
	}
}
