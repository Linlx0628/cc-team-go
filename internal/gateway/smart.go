package gateway

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// routeHealth accumulates lightweight per-profile signals for smart routing.
// The counters are only touched once per upstream attempt and never allocate on
// the hot path beyond the first profile use.
type routeHealth struct {
	mu          sync.RWMutex
	success     map[string]*atomic.Int64
	failure     map[string]*atomic.Int64
	latencyUsec map[string]*atomic.Int64
}

func newRouteHealth() *routeHealth {
	return &routeHealth{
		success:     map[string]*atomic.Int64{},
		failure:     map[string]*atomic.Int64{},
		latencyUsec: map[string]*atomic.Int64{},
	}
}

func (h *routeHealth) counter(m map[string]*atomic.Int64, key string) *atomic.Int64 {
	h.mu.RLock()
	c := m[key]
	h.mu.RUnlock()
	if c != nil {
		return c
	}
	h.mu.Lock()
	if m[key] == nil {
		m[key] = &atomic.Int64{}
	}
	c = m[key]
	h.mu.Unlock()
	return c
}

func (h *routeHealth) observe(suffix string, ok bool, usec int64) {
	if suffix == "" {
		return
	}
	if ok {
		h.counter(h.success, suffix).Add(1)
	} else {
		h.counter(h.failure, suffix).Add(1)
	}
	// Exponential moving average; weights success and failure equally so a
	// failed (often fast) attempt does not fake healthy latency.
	ema := h.counter(h.latencyUsec, suffix)
	old := ema.Load()
	if old == 0 {
		ema.Store(usec)
		return
	}
	next := old + (usec-old)/5
	ema.Store(next)
}

// RouteSignal is a read-only health snapshot for the admin page/scorer.
type RouteSignal struct {
	Suffix      string  `json:"suffix"`
	Success     int64   `json:"success"`
	Failure     int64   `json:"failure"`
	ErrorRate   float64 `json:"errorRate"`
	LatencyMs   float64 `json:"latencyMs"`
	Score       float64 `json:"score"`
	LastUpdated string  `json:"lastUpdated,omitempty"`
}

func (h *routeHealth) signals() []RouteSignal {
	h.mu.RLock()
	keys := map[string]bool{}
	for k := range h.success {
		keys[k] = true
	}
	for k := range h.failure {
		keys[k] = true
	}
	for k := range h.latencyUsec {
		keys[k] = true
	}
	h.mu.RUnlock()
	out := make([]RouteSignal, 0, len(keys))
	for k := range keys {
		s := h.counter(h.success, k).Load()
		f := h.counter(h.failure, k).Load()
		lat := h.counter(h.latencyUsec, k).Load()
		total := s + f
		errRate := 0.0
		if total > 0 {
			errRate = float64(f) / float64(total)
		}
		out = append(out, RouteSignal{
			Suffix: k, Success: s, Failure: f, ErrorRate: errRate,
			LatencyMs: float64(lat) / 1000,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Suffix < out[j].Suffix })
	return out
}

func (h *routeHealth) reset() {
	h.mu.Lock()
	// Keep the map objects (hot-path pointers) but zero their counters.
	for _, c := range h.success {
		c.Store(0)
	}
	for _, c := range h.failure {
		c.Store(0)
	}
	for _, c := range h.latencyUsec {
		c.Store(0)
	}
	h.mu.Unlock()
}

// smartRouter stores the latest score snapshot. Gateway reads it with a single
// atomic pointer load; the worker replaces it every window (default 30s).
type smartRouter struct {
	mu      sync.RWMutex
	scores  map[string]float64
	rows    []RouteSignal
	updated int64 // unix millis, for the admin view
}

func (s *smartRouter) set(scores map[string]float64, rows []RouteSignal, now int64) {
	s.mu.Lock()
	s.scores = scores
	s.rows = rows
	s.updated = now
	s.mu.Unlock()
}

func (s *smartRouter) snapshot() (map[string]float64, int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make(map[string]float64, len(s.scores))
	for k, v := range s.scores {
		cp[k] = v
	}
	return cp, s.updated
}

func (s *smartRouter) score(suffix string) (float64, bool) {
	s.mu.RLock()
	v, ok := s.scores[suffix]
	s.mu.RUnlock()
	return v, ok
}

// scoreSignals turns raw counters into a comparable routing score. Lower is
// better (it is a cost: latency + error penalty). Profiles without samples are
// neutral (0) so static order remains the tie-breaker.
func scoreSignals(in []RouteSignal, cfg smartScoringConfig) (map[string]float64, []RouteSignal) {
	out := make(map[string]float64, len(in))
	scored := make([]RouteSignal, 0, len(in))
	for _, sig := range in {
		total := sig.Success + sig.Failure
		if total == 0 {
			continue
		}
		errRate := sig.ErrorRate
		if errRate == 0 && sig.Failure > 0 {
			errRate = float64(sig.Failure) / float64(total)
		}
		sig.ErrorRate = errRate
		score := sig.LatencyMs*cfg.WeightLatency + errRate*1000*cfg.WeightErrors
		if math.IsNaN(score) || math.IsInf(score, 0) {
			continue
		}
		sig.Score = math.Round(score*10) / 10
		scored = append(scored, sig)
		out[sig.Suffix] = score
	}
	sort.Slice(scored, func(i, j int) bool { return scored[i].Score < scored[j].Score })
	return out, scored
}

type smartScoringConfig struct {
	WeightLatency float64
	WeightErrors  float64
}

// SmartSignals returns the current health counters (no reset). Admin page uses
// it for display; the leader worker calls CollectScores periodically.
func (g *Gateway) SmartSignals() []RouteSignal {
	if g == nil || g.health == nil {
		return nil
	}
	return g.health.signals()
}

// CollectScores snapshots counters, computes scores and resets the window so
// the next window is independent. Returns the scored rows (sorted ascending).
func (g *Gateway) CollectScores(weightLatency, weightErrors float64) []RouteSignal {
	if g == nil || g.health == nil {
		return nil
	}
	sig := g.health.signals()
	scores, scored := scoreSignals(sig, smartScoringConfig{WeightLatency: weightLatency, WeightErrors: weightErrors})
	g.health.reset()
	g.smart.set(scores, scored, g.nowMillis())
	return scored
}

// ApplyScores installs a snapshot directly (used by worker and tests).
func (g *Gateway) ApplyScores(scores map[string]float64) {
	if g == nil || g.smart == nil {
		return
	}
	g.smart.set(scores, nil, g.nowMillis())
}

// SmartRoutingData returns the last scored rows + score map + timestamp for the
// admin page. Unlike SmartSignals it survives the worker window reset.
func (g *Gateway) SmartRoutingData() ([]RouteSignal, map[string]float64, int64) {
	if g == nil || g.smart == nil {
		return nil, nil, 0
	}
	g.smart.mu.RLock()
	defer g.smart.mu.RUnlock()
	rows := append([]RouteSignal(nil), g.smart.rows...)
	cp := make(map[string]float64, len(g.smart.scores))
	for k, v := range g.smart.scores {
		cp[k] = v
	}
	return rows, cp, g.smart.updated
}

// SmartScores returns the current installed snapshot and timestamp.
func (g *Gateway) SmartScores() (map[string]float64, int64) {
	if g == nil || g.smart == nil {
		return nil, 0
	}
	return g.smart.snapshot()
}

// ScoreSignals computes scores without resetting counters (admin display).
func ScoreSignals(in []RouteSignal, weightLatency, weightErrors float64) []RouteSignal {
	_, scored := scoreSignals(in, smartScoringConfig{WeightLatency: weightLatency, WeightErrors: weightErrors})
	return scored
}

func (g *Gateway) nowMillis() int64 {
	if g == nil || g.deps.Clock == nil {
		return time.Now().UnixMilli()
	}
	return g.now().UnixMilli()
}
