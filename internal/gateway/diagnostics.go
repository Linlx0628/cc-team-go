package gateway

import (
	"context"
	"encoding/json"
	"time"
)

// DiagnosticsSnapshot is a read-only, allocation-light view of the data plane
// used by the admin diagnostics bundle. It intentionally never triggers upstream
// probes: only cached verdicts and in-memory counters are read.
type DiagnosticsSnapshot struct {
	GeneratedAt    string                    `json:"generatedAt"`
	GzipVerdicts   map[string]string         `json:"gzipVerdicts"`
	Profiles       []DiagnosticsProfile      `json:"profiles"`
	StickyBindings int                       `json:"stickyBindings"`
	Runtime        map[string]map[string]any `json:"runtime,omitempty"`
}

// DiagnosticsProfile is one profile's live state as seen by the gateway.
type DiagnosticsProfile struct {
	Name            string `json:"name"`
	Suffix          string `json:"suffix"`
	Inflight        int    `json:"inflight"`
	BreakerState    string `json:"breakerState"`
	CooldownSeconds int    `json:"cooldownSeconds"`
	RateLimitedTill string `json:"rateLimitedTill,omitempty"`
	RateLimitSource string `json:"rateLimitSource,omitempty"`
	GzipVerdict     string `json:"gzipVerdict"`
}

// DiagnosticsSnapshot returns the cached gzip verdicts and per-profile runtime
// state. Cost: one read per configured profile; it is only called by the
// diagnostics endpoint, never from the request hot path.
func (g *Gateway) DiagnosticsSnapshot() DiagnosticsSnapshot {
	cfg := g.config()
	snap := DiagnosticsSnapshot{
		GeneratedAt:  time.Now().UTC().Format(time.RFC3339),
		GzipVerdicts: map[string]string{},
		StickyBindings: func() int {
			if g.sticky == nil {
				return 0
			}
			return g.sticky.size()
		}(),
	}
	if cfg == nil {
		return snap
	}
	now := g.now()
	for key, p := range cfg.Profiles {
		if p == nil {
			continue
		}
		name := p.Name
		if name == "" {
			name = key
		}
		suffix := p.Suffix
		if suffix == "" {
			suffix = key
		}
		inflight, breaker, cooldown := g.ProfileRuntime(suffix)
		verdict := g.gzipVerdict(name)
		if verdict == "" {
			verdict = gzipVerdictNone
		}
		item := DiagnosticsProfile{
			Name:            name,
			Suffix:          suffix,
			Inflight:        inflight,
			BreakerState:    breaker,
			CooldownSeconds: cooldown,
			GzipVerdict:     verdict,
		}
		if raw, ok := g.deps.State.Get(context.Background(), stKey("rlstate", suffix)); ok {
			var w rateWindow
			if json.Unmarshal([]byte(raw), &w) == nil && w.ResumeAtMS > 0 {
				till := time.UnixMilli(w.ResumeAtMS)
				if now.Before(till) {
					item.RateLimitedTill = till.Format(time.RFC3339)
					item.RateLimitSource = w.Source
				}
			}
		}
		snap.GzipVerdicts[name] = verdict
		snap.Profiles = append(snap.Profiles, item)
	}
	return snap
}

// size reports the number of live sticky bindings in the local LRU index.
func (l *stickyLRU) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.index)
}
