package state

import (
	"context"
	"os"
	"testing"
	"time"

	"cc-team-go/internal/config"
)

func TestMemoryAllowWindow(t *testing.T) {
	m := NewMemory("test:")
	ctx := context.Background()
	key := Key("rate", "jx-abc", "minute")
	for i := 0; i < 3; i++ {
		allowed, remaining, resetAt := m.Allow(ctx, key, time.Minute, 3)
		if !allowed {
			t.Fatalf("request %d should be allowed", i+1)
		}
		if want := 3 - (i + 1); remaining != want {
			t.Fatalf("remaining = %d, want %d", remaining, want)
		}
		if time.Until(resetAt) <= 0 {
			t.Fatal("resetAt not in the future")
		}
	}
	allowed, remaining, _ := m.Allow(ctx, key, time.Minute, 3)
	if allowed || remaining != 0 {
		t.Fatalf("4th request allowed=%v remaining=%d", allowed, remaining)
	}
}

func TestMemoryAllowWindowReset(t *testing.T) {
	m := NewMemory("test:")
	ctx := context.Background()
	key := Key("rate", "reset")
	if allowed, _, _ := m.Allow(ctx, key, 50*time.Millisecond, 1); !allowed {
		t.Fatal("first request rejected")
	}
	if allowed, _, _ := m.Allow(ctx, key, 50*time.Millisecond, 1); allowed {
		t.Fatal("second request should be rejected")
	}
	time.Sleep(70 * time.Millisecond)
	if allowed, _, _ := m.Allow(ctx, key, 50*time.Millisecond, 1); !allowed {
		t.Fatal("window did not reset")
	}
}

func TestMemoryConcurrency(t *testing.T) {
	m := NewMemory("test:")
	ctx := context.Background()
	key := Key("conc", "user")
	if ok, n := m.Acquire(ctx, key, 2, time.Minute); !ok || n != 1 {
		t.Fatalf("first acquire = %v,%d", ok, n)
	}
	if ok, n := m.Acquire(ctx, key, 2, time.Minute); !ok || n != 2 {
		t.Fatalf("second acquire = %v,%d", ok, n)
	}
	if ok, n := m.Acquire(ctx, key, 2, time.Minute); ok {
		t.Fatalf("third acquire should fail, n=%d", n)
	}
	m.Release(ctx, key, time.Minute)
	if ok, _ := m.Acquire(ctx, key, 2, time.Minute); !ok {
		t.Fatal("acquire after release failed")
	}
	// Different keys do not share slots.
	if ok, _ := m.Acquire(ctx, Key("conc", "other"), 1, time.Minute); !ok {
		t.Fatal("independent key rejected")
	}
}

func TestMemoryKV(t *testing.T) {
	m := NewMemory("test:")
	ctx := context.Background()
	key := Key("sticky", "session-1")
	if _, ok := m.Get(ctx, key); ok {
		t.Fatal("unexpected value")
	}
	m.Set(ctx, key, "glm", time.Minute)
	if v, ok := m.Get(ctx, key); !ok || v != "glm" {
		t.Fatalf("get = %q,%v", v, ok)
	}
	m.Del(ctx, key)
	if _, ok := m.Get(ctx, key); ok {
		t.Fatal("value not deleted")
	}
	m.Set(ctx, key, "short", 20*time.Millisecond)
	time.Sleep(40 * time.Millisecond)
	if _, ok := m.Get(ctx, key); ok {
		t.Fatal("expired value returned")
	}
}

func TestNewStore(t *testing.T) {
	cfg := config.Default()
	cfg.State.Driver = "memory"
	s, err := New(cfg)
	if err != nil || s == nil {
		t.Fatalf("memory store: %v", err)
	}
	_ = s.Close()

	cfg.State.Driver = "bogus"
	if _, err := New(cfg); err == nil {
		t.Fatal("expected error for unknown driver")
	}

	cfg.State.Driver = "redis"
	cfg.Redis.URL = ""
	if _, err := New(cfg); err == nil {
		t.Fatal("expected error for redis without url")
	}
}

func TestRedisStoreIfAvailable(t *testing.T) {
	url := os.Getenv("CC_TEST_REDIS_URL")
	if url == "" {
		t.Skip("CC_TEST_REDIS_URL not set")
	}
	r, err := NewRedis(url, "cctest:", time.Second)
	if err != nil {
		t.Fatalf("new redis: %v", err)
	}
	defer r.Close()
	ctx := context.Background()
	key := Key("rate", "it", "window")
	allowed, _, _ := r.Allow(ctx, key, 10*time.Second, 1)
	if !allowed {
		t.Fatal("first should be allowed")
	}
	if allowed, _, _ := r.Allow(ctx, key, 10*time.Second, 1); allowed {
		t.Fatal("second should be denied")
	}
	ok, _ := r.Acquire(ctx, Key("conc", "it"), 1, 10*time.Second)
	if !ok {
		t.Fatal("first acquire should succeed")
	}
	if ok, _ := r.Acquire(ctx, Key("conc", "it"), 1, 10*time.Second); ok {
		t.Fatal("second acquire should fail")
	}
	r.Release(ctx, Key("conc", "it"), 10*time.Second)
	r.Set(ctx, Key("kv", "it"), "v", time.Minute)
	if v, ok := r.Get(ctx, Key("kv", "it")); !ok || v != "v" {
		t.Fatalf("get = %q,%v", v, ok)
	}
}
