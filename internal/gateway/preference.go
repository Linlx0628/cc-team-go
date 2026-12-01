package gateway

import (
	"context"
	"sync"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/store"
)

// PreferredCache resolves the member's manually selected profile and caches
// the result briefly. The gateway runs on the request hot path, so we must not
// hit PostgreSQL for every request; a short TTL keeps "change the selection,
// next request follows it" feeling immediate while keeping the cost negligible.
type PreferredCache struct {
	src *store.Store
	ttl time.Duration
	now func() time.Time

	mu      sync.RWMutex
	entries map[string]preferredEntry
}

type preferredEntry struct {
	anthropic string
	responses string
	expires   time.Time
}

// NewPreferredCache constructs a provider backed by the member preference
// table. ttl<=0 falls back to 2s.
func NewPreferredCache(src *store.Store, ttl time.Duration) *PreferredCache {
	if ttl <= 0 {
		ttl = 2 * time.Second
	}
	return &PreferredCache{src: src, ttl: ttl, now: time.Now, entries: map[string]preferredEntry{}}
}

// PreferredSuffix implements PreferredProvider.
func (c *PreferredCache) PreferredSuffix(ctx context.Context, userKey string, protocol config.Protocol) string {
	if c == nil || c.src == nil || userKey == "" {
		return ""
	}
	e, ok := c.lookup(userKey)
	if !ok {
		e = c.load(ctx, userKey)
	}
	if protocol == config.ProtocolResponses {
		return e.responses
	}
	return e.anthropic
}

// Invalidate drops one member's cached preference (used after the member
// changes the selection, so the next request sees it immediately).
func (c *PreferredCache) Invalidate(userKey string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, userKey)
	c.mu.Unlock()
}

func (c *PreferredCache) lookup(userKey string) (preferredEntry, bool) {
	c.mu.RLock()
	e, ok := c.entries[userKey]
	c.mu.RUnlock()
	if !ok || c.now().After(e.expires) {
		return preferredEntry{}, false
	}
	return e, true
}

func (c *PreferredCache) load(ctx context.Context, userKey string) preferredEntry {
	pref, ok, err := c.src.GetMemberPreference(ctx, userKey)
	if err != nil {
		// A transient DB error must not break routing: treat as "no preference"
		// and retry on the next request.
		return preferredEntry{expires: c.now()}
	}
	e := preferredEntry{expires: c.now().Add(c.ttl)}
	if ok {
		e.anthropic = pref.PreferredAnthropic
		e.responses = pref.PreferredResponses
	}
	c.mu.Lock()
	c.entries[userKey] = e
	c.mu.Unlock()
	return e
}
