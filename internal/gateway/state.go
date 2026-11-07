package gateway

import (
	"container/list"
	"context"
	"encoding/json"
	"sync"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/state"
)

// Cross-request state helpers implemented on top of state.Store. The store is
// a string KV plus fixed-window counters; sticky/breaker/rate-window records
// are JSON values with a TTL. A Redis-backed store makes these shared across
// gateway instances (read-modify-write for breakers is best effort; the
// breaker is a latency guard, not an accounting ledger).

func stKey(parts ...string) string { return state.Key(parts...) }

func (g *Gateway) allowIPRate(ip string, now time.Time) bool {
	if ip == "" {
		return true
	}
	cfg := g.config()
	limit := intOr(cfg.Proxy.IPRateLimitPerMinute, 120)
	allowed, _, _ := g.deps.State.Allow(context.Background(), stKey("rl", "ip", ip), time.Minute, limit)
	return allowed
}

func (g *Gateway) allowUserRate(userKey string, now time.Time) bool {
	cfg := g.config()
	limit := intOr(cfg.Proxy.RateLimitPerMinute, 60)
	allowed, _, _ := g.deps.State.Allow(context.Background(), stKey("rl", "user", userKey), time.Minute, limit)
	return allowed
}

func (g *Gateway) concurrencyTTL() time.Duration {
	cfg := g.config()
	stream := intOr(cfg.Proxy.StreamTimeout, 600000)
	plain := intOr(cfg.Proxy.Timeout, 180000)
	if stream < plain {
		stream = plain
	}
	return time.Duration(stream)*time.Millisecond + time.Minute
}

func (g *Gateway) acquireConcurrency(userKey string) bool {
	cfg := g.config()
	limit := intOr(cfg.Proxy.MaxConcurrentPerUser, 5)
	ok, _ := g.deps.State.Acquire(context.Background(), stKey("conc", userKey), limit, g.concurrencyTTL())
	return ok
}

func (g *Gateway) releaseConcurrency(userKey string) {
	g.deps.State.Release(context.Background(), stKey("conc", userKey), g.concurrencyTTL())
}

func (g *Gateway) stickyProfile(protocol config.Protocol, userKey, signal string, now time.Time) string {
	cfg := g.config()
	ttl := intOr(cfg.Proxy.StickySessionTTLSeconds, 300)
	if ttl <= 0 || signal == "" {
		return ""
	}
	key := stKey("sticky", string(protocol), userKey, signal)
	v, ok := g.deps.State.Get(context.Background(), key)
	if !ok {
		return ""
	}
	g.sticky.touch(key)
	return v
}

func (g *Gateway) setStickyProfile(protocol config.Protocol, userKey, signal, profile string) {
	cfg := g.config()
	ttl := intOr(cfg.Proxy.StickySessionTTLSeconds, 300)
	if ttl <= 0 || signal == "" || profile == "" {
		return
	}
	key := stKey("sticky", string(protocol), userKey, signal)
	g.deps.State.Set(context.Background(), key, profile, time.Duration(ttl)*time.Second)
	g.sticky.touch(key)
	g.sticky.evictOverflow(stickyBindingsCap, func(evicted string) {
		g.deps.State.Del(context.Background(), evicted)
	})
}

func (g *Gateway) deleteStickyProfile(protocol config.Protocol, userKey, signal string) {
	if signal == "" {
		return
	}
	key := stKey("sticky", string(protocol), userKey, signal)
	g.deps.State.Del(context.Background(), key)
	g.sticky.remove(key)
}

type rateWindow struct {
	ResumeAtMS int64  `json:"resumeAtMs"`
	Source     string `json:"source,omitempty"`
}

func (g *Gateway) profileRateLimited(profile string, now time.Time) (time.Time, bool) {
	raw, ok := g.deps.State.Get(context.Background(), stKey("rlstate", profile))
	if !ok {
		return time.Time{}, false
	}
	var w rateWindow
	if err := json.Unmarshal([]byte(raw), &w); err != nil || w.ResumeAtMS == 0 {
		g.deps.State.Del(context.Background(), stKey("rlstate", profile))
		return time.Time{}, false
	}
	resume := time.UnixMilli(w.ResumeAtMS)
	if !now.Before(resume) {
		g.deps.State.Del(context.Background(), stKey("rlstate", profile))
		return time.Time{}, false
	}
	return resume, true
}

func (g *Gateway) markProfileRateLimited(profile string, resume time.Time, source string) {
	ttl := time.Until(resume)
	if ttl <= 0 {
		ttl = time.Minute
	}
	data, err := json.Marshal(rateWindow{ResumeAtMS: resume.UnixMilli(), Source: source})
	if err != nil {
		return
	}
	g.deps.State.Set(context.Background(), stKey("rlstate", profile), string(data), ttl+time.Minute)
}

// breakerRecord is the persisted circuit-row of one profile.
type breakerRecord struct {
	State         string `json:"state"`
	Failures      int    `json:"failures,omitempty"`
	OpenedAtMS    int64  `json:"openedAtMs,omitempty"`
	ProbeFailures int    `json:"probeFailures,omitempty"`
	HalfInFlight  int    `json:"halfInFlight,omitempty"`
	HalfSuccess   int    `json:"halfSuccess,omitempty"`
}

const (
	breakerStateClosed = "closed"
	breakerStateOpen   = "open"
	breakerStateHalf   = "half"
	breakerTTL         = 24 * time.Hour
	breakerHalfProbes  = 2
	breakerMaxCooldown = 5 * time.Minute
)

func (g *Gateway) breakerKey(profile string) string { return stKey("circuit", profile) }

func (g *Gateway) loadBreaker(profile string) *breakerRecord {
	raw, ok := g.deps.State.Get(context.Background(), g.breakerKey(profile))
	if !ok {
		return nil
	}
	var rec breakerRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		g.deps.State.Del(context.Background(), g.breakerKey(profile))
		return nil
	}
	if rec.State == "" {
		rec.State = breakerStateClosed
	}
	return &rec
}

func (g *Gateway) saveBreaker(profile string, rec *breakerRecord) {
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	g.deps.State.Set(context.Background(), g.breakerKey(profile), string(data), breakerTTL)
}

func (g *Gateway) breakerCooldown(rec *breakerRecord) time.Duration {
	cfg := g.config()
	base := time.Duration(intOr(cfg.Proxy.CircuitBreakerCooldown, 30000)) * time.Millisecond
	shift := rec.ProbeFailures
	if shift > 4 {
		shift = 4
	}
	d := base << shift
	if d > breakerMaxCooldown {
		d = breakerMaxCooldown
	}
	if d <= 0 {
		d = 30 * time.Second
	}
	return d
}

func (g *Gateway) breakerAvailable(profile string, now time.Time) bool {
	rec := g.loadBreaker(profile)
	if rec == nil || rec.State != breakerStateOpen {
		return true
	}
	return now.UnixMilli()-rec.OpenedAtMS >= g.breakerCooldown(rec).Milliseconds()
}

func (g *Gateway) breakerAllow(profile string, now time.Time) (time.Duration, bool) {
	rec := g.loadBreaker(profile)
	if rec == nil {
		g.saveBreaker(profile, &breakerRecord{State: breakerStateClosed})
		return 0, true
	}
	switch rec.State {
	case breakerStateOpen:
		left := g.breakerCooldown(rec) - time.Duration(now.UnixMilli()-rec.OpenedAtMS)*time.Millisecond
		if left > 0 {
			return left, false
		}
		rec.State = breakerStateHalf
		rec.HalfInFlight = 0
		rec.HalfSuccess = 0
	case breakerStateHalf:
		if rec.HalfInFlight >= breakerHalfProbes {
			return 0, false
		}
	}
	if rec.State == breakerStateHalf {
		rec.HalfInFlight++
	}
	g.saveBreaker(profile, rec)
	return 0, true
}

func (g *Gateway) breakerSuccess(profile string) {
	rec := g.loadBreaker(profile)
	if rec == nil {
		return
	}
	switch rec.State {
	case breakerStateHalf:
		if rec.HalfInFlight > 0 {
			rec.HalfInFlight--
		}
		rec.HalfSuccess++
		if rec.HalfSuccess >= breakerHalfProbes {
			rec.State = breakerStateClosed
			rec.Failures = 0
			rec.ProbeFailures = 0
			rec.HalfInFlight = 0
			rec.HalfSuccess = 0
		}
	case breakerStateClosed:
		if rec.Failures != 0 {
			rec.Failures = 0
		}
	default:
		return
	}
	g.saveBreaker(profile, rec)
}

func (g *Gateway) breakerFailure(profile string, now time.Time) {
	rec := g.loadBreaker(profile)
	if rec == nil {
		rec = &breakerRecord{State: breakerStateClosed}
	}
	cfg := g.config()
	threshold := intOr(cfg.Proxy.CircuitBreakerFailures, 5)
	switch rec.State {
	case breakerStateHalf:
		if rec.HalfInFlight > 0 {
			rec.HalfInFlight--
		}
		rec.ProbeFailures++
		rec.State = breakerStateOpen
		rec.OpenedAtMS = now.UnixMilli()
		rec.HalfSuccess = 0
	default:
		rec.Failures++
		if rec.Failures >= threshold {
			rec.State = breakerStateOpen
			rec.OpenedAtMS = now.UnixMilli()
			rec.Failures = 0
		}
	}
	g.saveBreaker(profile, rec)
}

// stickyBindingsCap mirrors the legacy 1000-entry binding cap. state.Store has
// no LRU primitive, so the gateway keeps a per-instance access order and
// deletes the oldest entry from the store when the cap is exceeded. With a
// Redis store each instance keeps its own order, which is acceptable for a
// cache-like sticky binding (a cross-instance LRU would need a store-side list).
const stickyBindingsCap = 1000

type stickyLRU struct {
	mu    sync.Mutex
	order *list.List
	index map[string]*list.Element
}

func newStickyLRU() *stickyLRU {
	return &stickyLRU{order: list.New(), index: make(map[string]*list.Element)}
}

// touch marks an existing key as most recently used, or inserts it.
func (l *stickyLRU) touch(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if el, ok := l.index[key]; ok {
		l.order.MoveToFront(el)
		return
	}
	l.index[key] = l.order.PushFront(key)
}

func (l *stickyLRU) remove(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if el, ok := l.index[key]; ok {
		l.order.Remove(el)
		delete(l.index, key)
	}
}

// evictOverflow drops the least recently used keys beyond cap and calls delete
// for each evicted store key outside the lock.
func (l *stickyLRU) evictOverflow(cap int, forget func(string)) {
	l.mu.Lock()
	evicted := make([]string, 0, 1)
	for l.order.Len() > cap {
		el := l.order.Back()
		if el == nil {
			break
		}
		key, _ := el.Value.(string)
		l.order.Remove(el)
		delete(l.index, key)
		if key != "" {
			evicted = append(evicted, key)
		}
	}
	l.mu.Unlock()
	for _, key := range evicted {
		forget(key)
	}
}
