package state

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis is a Store backed by Redis. It is required for multi-instance
// deployments: rate limits, concurrency slots and sticky routing must be shared
// by every gateway replica.
type Redis struct {
	client  *redis.Client
	prefix  string
	timeout time.Duration
}

// NewRedis dials a Redis server. url accepts redis:// or rediss:// URLs, or a
// bare host:port for unauthenticated local deployments.
func NewRedis(url, prefix string, timeout time.Duration) (*Redis, error) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	opts, err := redis.ParseURL(url)
	if err != nil {
		opts = &redis.Options{Addr: url}
	}
	client := redis.NewClient(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis ping: %w", err)
	}
	return &Redis{client: client, prefix: prefix, timeout: timeout}, nil
}

func (r *Redis) key(k string) string { return r.prefix + k }

func (r *Redis) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, r.timeout)
}

// Lua scripts keep each operation atomic on the Redis side.
var rateScript = redis.NewScript(`
local c = redis.call('INCR', KEYS[1])
if c == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
local t = redis.call('PTTL', KEYS[1])
if t < 0 then redis.call('PEXPIRE', KEYS[1], ARGV[1]); t = tonumber(ARGV[1]) end
return {c, t}
`)

var acquireScript = redis.NewScript(`
local c = redis.call('INCR', KEYS[1])
redis.call('PEXPIRE', KEYS[1], ARGV[1])
if tonumber(ARGV[2]) > 0 and c > tonumber(ARGV[2]) then
  redis.call('DECR', KEYS[1])
  return {0, c - 1}
end
return {1, c}
`)

var releaseScript = redis.NewScript(`
local c = redis.call('DECR', KEYS[1])
if c <= 0 then redis.call('DEL', KEYS[1]); return 0 end
redis.call('PEXPIRE', KEYS[1], ARGV[1])
return c
`)

// Allow implements a fixed-window counter.
func (r *Redis) Allow(ctx context.Context, key string, window time.Duration, limit int) (bool, int, time.Time) {
	ms := window.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	res, err := rateScript.Run(ctx, r.client, []string{r.key(key)}, ms).Int64Slice()
	if err != nil || len(res) != 2 {
		// Fail open: a Redis outage must not take the gateway down for
		// unauthenticated clients; the caller still enforces local limits.
		return true, limit, time.Now().Add(window)
	}
	count, ttl := res[0], res[1]
	if ttl < 0 {
		ttl = ms
	}
	remaining := limit - int(count)
	if remaining < 0 {
		remaining = 0
	}
	if limit <= 0 {
		return true, 0, time.Now().Add(time.Duration(ttl) * time.Millisecond)
	}
	return int(count) <= limit, remaining, time.Now().Add(time.Duration(ttl) * time.Millisecond)
}

// Acquire reserves a concurrency slot.
func (r *Redis) Acquire(ctx context.Context, key string, limit int, ttl time.Duration) (bool, int) {
	ms := ttl.Milliseconds()
	if ms < 1000 {
		ms = 1000
	}
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	res, err := acquireScript.Run(ctx, r.client, []string{r.key(key)}, ms, limit).Int64Slice()
	if err != nil || len(res) != 2 {
		return true, 0
	}
	return res[0] == 1, int(res[1])
}

// Release frees a concurrency slot.
func (r *Redis) Release(ctx context.Context, key string, ttl time.Duration) {
	ms := ttl.Milliseconds()
	if ms < 1000 {
		ms = 1000
	}
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	_ = releaseScript.Run(ctx, r.client, []string{r.key(key)}, ms).Err()
}

// Get returns a string value.
func (r *Redis) Get(ctx context.Context, key string) (string, bool) {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	v, err := r.client.Get(ctx, r.key(key)).Result()
	if err != nil {
		return "", false
	}
	return v, true
}

// Set stores a value with an optional TTL.
func (r *Redis) Set(ctx context.Context, key, value string, ttl time.Duration) {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	_ = r.client.Set(ctx, r.key(key), value, ttl).Err()
}

// SetNX stores a value only when the key does not exist.
func (r *Redis) SetNX(ctx context.Context, key, value string, ttl time.Duration) bool {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	ok, err := r.client.SetNX(ctx, r.key(key), value, ttl).Result()
	return err == nil && ok
}

// Del removes a key.
func (r *Redis) Del(ctx context.Context, key string) {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	_ = r.client.Del(ctx, r.key(key)).Err()
}

// Ping verifies connectivity.
func (r *Redis) Ping(ctx context.Context) error {
	ctx, cancel := r.ctx(ctx)
	defer cancel()
	return r.client.Ping(ctx).Err()
}

// Close shuts the client down.
func (r *Redis) Close() error { return r.client.Close() }
