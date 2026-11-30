package gateway

import (
	"sync"
	"sync/atomic"
	"time"
)

// ProfileRuntime is a read-only snapshot of one profile's live state, used by
// the control plane (方案中心 使用状态/状态列). It is intentionally cheap: no
// allocation when the caller only needs counts.
type ProfileRuntime struct {
	Inflight      int
	BreakerState  string
	CooldownSecs  int
	LastActive    time.Time
	HasLastActive bool
}

// runtimeCounters tracks concurrent upstream calls per profile suffix. The map
// grows with the number of configured profiles, which is bounded by config.
type runtimeCounters struct {
	mu sync.RWMutex
	m  map[string]*atomic.Int64
}

func (r *runtimeCounters) add(suffix string, delta int) {
	r.mu.RLock()
	c := r.m[suffix]
	r.mu.RUnlock()
	if c == nil {
		r.mu.Lock()
		if r.m[suffix] == nil {
			r.m[suffix] = &atomic.Int64{}
		}
		c = r.m[suffix]
		r.mu.Unlock()
	}
	if delta > 0 {
		c.Add(1)
	} else {
		c.Add(-1)
	}
}

func (r *runtimeCounters) get(suffix string) int {
	r.mu.RLock()
	c := r.m[suffix]
	r.mu.RUnlock()
	if c == nil {
		return 0
	}
	return int(c.Load())
}

// enterProfile increments the in-flight counter for a profile suffix; call the
// returned function when the upstream attempt finishes.
func (g *Gateway) enterProfile(suffix string) func() {
	g.runtime.add(suffix, 1)
	return func() { g.runtime.add(suffix, -1) }
}

// ProfileRuntime reports the live status used by the admin 方案中心. suffix is
// the URL suffix (usage_daily.profile). Unknown profiles return a closed row.
func (g *Gateway) ProfileRuntime(suffix string) (inflight int, breakerState string, cooldownSecs int) {
	inflight = g.runtime.get(suffix)
	now := g.now()
	rec := g.loadBreaker(suffix)
	if rec == nil {
		return inflight, breakerStateClosed, 0
	}
	switch rec.State {
	case breakerStateOpen:
		left := g.breakerCooldown(rec) - time.Duration(now.UnixMilli()-rec.OpenedAtMS)*time.Millisecond
		if left < 0 {
			left = 0
		}
		return inflight, breakerStateOpen, int((left + time.Second - 1) / time.Second)
	case breakerStateHalf:
		return inflight, breakerStateHalf, 0
	default:
		return inflight, breakerStateClosed, 0
	}
}
