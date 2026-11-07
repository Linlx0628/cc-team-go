// Package state provides the cross-request shared state used by the proxy:
// fixed-window rate limiting, per-key concurrency limits and small TTL values
// (sticky routing, circuit breaker state, 429 quota windows).
//
// Two drivers are supported: an in-process memory store (single-node lite
// deployments) and Redis (multi-instance deployments). The proxy depends only
// on the Store interface so the same code serves both deployment modes.
package state

import (
	"context"
	"fmt"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// Store is the shared-state contract. All methods must be safe for concurrent
// use and honour the caller's context.
type Store interface {
	// Allow implements a fixed-window counter. It increments the window for key
	// and reports whether the resulting count is within limit, the remaining
	// budget and when the window resets.
	Allow(ctx context.Context, key string, window time.Duration, limit int) (allowed bool, remaining int, resetAt time.Time)
	// Acquire reserves one concurrency slot for key. When limit is reached it
	// returns false. Every successful Acquire must be paired with Release.
	Acquire(ctx context.Context, key string, limit int, ttl time.Duration) (ok bool, current int)
	// Release frees a concurrency slot.
	Release(ctx context.Context, key string, ttl time.Duration)
	// Get returns a string value and whether it exists.
	Get(ctx context.Context, key string) (string, bool)
	// Set stores a string value with a TTL (zero means no expiry).
	Set(ctx context.Context, key, value string, ttl time.Duration)
	// SetNX stores value only when key does not exist (or has expired) and
	// reports whether the caller became the owner. Used for leader election
	// and lease-style jobs.
	SetNX(ctx context.Context, key, value string, ttl time.Duration) bool
	// Del removes a key.
	Del(ctx context.Context, key string)
	// Ping verifies the backend is reachable.
	Ping(ctx context.Context) error
	// Close releases backend resources.
	Close() error
}

// New builds the configured Store. Unknown drivers are rejected.
func New(cfg *config.Config) (Store, error) {
	prefix := "cc:"
	if cfg.Redis.Prefix != "" {
		prefix = cfg.Redis.Prefix
	}
	switch strings.ToLower(strings.TrimSpace(cfg.State.Driver)) {
	case "", "memory":
		return NewMemory(prefix), nil
	case "redis":
		if strings.TrimSpace(cfg.Redis.URL) == "" {
			return nil, fmt.Errorf("state.driver=redis requires redis.url")
		}
		return NewRedis(cfg.Redis.URL, prefix, time.Duration(cfg.Redis.TimeoutMS)*time.Millisecond)
	default:
		return nil, fmt.Errorf("unsupported state driver %q", cfg.State.Driver)
	}
}

// Key joins prefix and parts with ':'.
func Key(parts ...string) string { return strings.Join(parts, ":") }
