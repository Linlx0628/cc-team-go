package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// Upstream request-body gzip is gated per profile by an active probe, mirroring
// the legacy Node implementation: a compressed max_tokens=1 ping decides
// whether the upstream accepts gzip request bodies. The verdict is shared
// through the state store (memory or Redis) with a 6h TTL and cached
// process-locally, so the hot path never waits on a probe or on Redis.
const (
	gzipVerdictOK   = "ok"
	gzipVerdictNo   = "no"
	gzipVerdictNone = "unknown"

	gzipVerdictTTL      = 6 * time.Hour
	gzipUnknownCooldown = 10 * time.Minute
	gzipVerdictCacheTTL = 30 * time.Second
	gzipProbeTimeout    = 8 * time.Second
	gzipProbeConcurrent = 4
)

type gzipCachedVerdict struct {
	verdict string
	expires time.Time
}

// UpstreamGzipMode resolves the effective mode for a profile
// (off/on/auto). A per-profile requestGzip wins over the global default.
func (g *Gateway) UpstreamGzipMode(cand Candidate) string {
	if cand.Profile != nil {
		switch strings.ToLower(strings.TrimSpace(cand.Profile.RequestGzip)) {
		case "on":
			return "on"
		case "off":
			return "off"
		case "auto":
			return "auto"
		}
	}
	cfg := g.config()
	if cfg == nil {
		return "auto"
	}
	return cfg.Proxy.UpstreamGzipMode()
}

// gzipVerdict returns the cached probe verdict for a profile. It never blocks
// on the network; Redis is only consulted when the local cache expires.
func (g *Gateway) gzipVerdict(profile string) string {
	if profile == "" {
		return gzipVerdictNone
	}
	now := time.Now()
	if raw, ok := g.gzipCache.Load(profile); ok {
		if e := raw.(gzipCachedVerdict); now.Before(e.expires) {
			return e.verdict
		}
	}
	verdict := gzipVerdictNone
	if g.deps.State != nil {
		if v, ok := g.deps.State.Get(context.Background(), stKey("gzip", profile)); ok {
			if v == gzipVerdictOK || v == gzipVerdictNo {
				verdict = v
			}
		}
	}
	g.gzipCache.Store(profile, gzipCachedVerdict{verdict: verdict, expires: now.Add(gzipVerdictCacheTTL)})
	return verdict
}

// markGzipVerdict writes a sticky verdict through to the shared state and the
// local cache.
func (g *Gateway) markGzipVerdict(profile, verdict string, ttl time.Duration) {
	if profile == "" {
		return
	}
	if verdict == gzipVerdictOK || verdict == gzipVerdictNo {
		if g.deps.State != nil {
			g.deps.State.Set(context.Background(), stKey("gzip", profile), verdict, ttl)
		}
		g.gzipCache.Store(profile, gzipCachedVerdict{verdict: verdict, expires: time.Now().Add(ttl)})
		return
	}
	g.gzipCache.Store(profile, gzipCachedVerdict{verdict: gzipVerdictNone, expires: time.Now().Add(ttl)})
}

// markGzipDisabled keeps the legacy call-site name: the upstream rejected a
// compressed body, so stop compressing for this profile for 6h.
func (g *Gateway) markGzipDisabled(profile string) {
	g.markGzipVerdict(profile, gzipVerdictNo, gzipVerdictTTL)
}

// shouldCompressRequest reports whether this request body may be sent gzipped.
// In auto mode an unknown verdict returns false and schedules a background
// probe; the current request goes out in the clear (no user-visible retry).
func (g *Gateway) shouldCompressRequest(cand Candidate) bool {
	if cand.Profile == nil {
		return false
	}
	// A recorded rejection always wins, even in forced-on mode: sending a
	// body the upstream just failed to parse is never worth the retry.
	if g.gzipVerdict(cand.Name()) == gzipVerdictNo {
		return false
	}
	switch g.UpstreamGzipMode(cand) {
	case "off":
		return false
	case "on":
		return true
	}
	if g.gzipVerdict(cand.Name()) == gzipVerdictOK {
		return true
	}
	g.startGzipProbe(cand)
	return false
}

// startGzipProbe launches at most one probe per profile per process, bounded by
// gzipProbeConcurrent and guarded by a shared SetNX lease so a multi-instance
// deployment probes once instead of once per replica. Failure to take the
// semaphore just means the next request will try again; requests never block.
func (g *Gateway) startGzipProbe(cand Candidate) { g.spawnGzipProbe(cand, false) }

// startGzipProbeBlocking is used by warm-up: it waits for a probe slot instead
// of dropping the profile, so every auto profile eventually gets a verdict.
func (g *Gateway) startGzipProbeBlocking(cand Candidate) { g.spawnGzipProbe(cand, true) }

func (g *Gateway) spawnGzipProbe(cand Candidate, wait bool) {
	name := cand.Name()
	if name == "" || cand.Profile == nil {
		return
	}
	if _, loaded := g.gzipProbing.LoadOrStore(name, struct{}{}); loaded {
		return
	}
	if wait {
		g.gzipProbeSem <- struct{}{}
	} else {
		select {
		case g.gzipProbeSem <- struct{}{}:
		default:
			g.gzipProbing.Delete(name)
			return
		}
	}
	if g.deps.State != nil {
		locked := g.deps.State.SetNX(context.Background(), stKey("gzip", "probe", name), "1", 90*time.Second)
		if !locked {
			g.gzipProbing.Delete(name)
			<-g.gzipProbeSem
			return
		}
	}
	go func(profile Candidate) {
		defer func() { <-g.gzipProbeSem; g.gzipProbing.Delete(profile.Name()) }()
		ctx, cancel := context.WithTimeout(context.Background(), gzipProbeTimeout)
		defer cancel()
		verdict, status, detail := g.probeUpstreamGzip(ctx, profile)
		switch verdict {
		case gzipVerdictOK, gzipVerdictNo:
			g.markGzipVerdict(profile.Name(), verdict, gzipVerdictTTL)
		default:
			// Unknown (429/5xx/network/odd 4xx): retry later, keep plaintext
			// in the meantime. Not written to shared state on purpose.
			g.markGzipVerdict(profile.Name(), gzipVerdictNone, gzipUnknownCooldown)
		}
		if g.deps.Logger != nil {
			g.deps.Logger.Info("upstream gzip probe",
				"profile", profile.Name(), "verdict", verdict, "status", status, "detail", detail)
		}
	}(cand)
}

// probeUpstreamGzip sends a compressed max_tokens=1 ping using the first
// usable real key and model of the profile. The tiny request is the legacy
// probe contract: only its status/error body is inspected.
func (g *Gateway) probeUpstreamGzip(ctx context.Context, cand Candidate) (verdict string, status int, detail string) {
	p := cand.Profile
	realKey, ok := borrowRealKey(p, "")
	if !ok || strings.TrimSpace(realKey) == "" {
		return gzipVerdictNone, 0, "no real key"
	}
	model := probeModel(p)
	if model == "" {
		return gzipVerdictNone, 0, "no model"
	}
	payload := probeBody(p.Protocol, model)
	raw, err := json.Marshal(payload)
	if err != nil {
		return gzipVerdictNone, 0, "marshal: " + err.Error()
	}
	gz := compressProbeBody(raw)
	target, err := probeURL(p)
	if err != nil {
		return gzipVerdictNone, 0, err.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(gz))
	if err != nil {
		return gzipVerdictNone, 0, err.Error()
	}
	headers := upstreamHeaders(http.Header{
		"Content-Type":      {"application/json"},
		"Accept":            {"application/json"},
		"Anthropic-Version": {"2023-06-01"},
	}, realKey, len(gz))
	headers.Set("Content-Encoding", "gzip")
	for k, vv := range headers {
		for _, v := range vv {
			req.Header.Add(k, v)
		}
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return gzipVerdictNone, 0, "request: " + err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return classifyGzipProbe(resp.StatusCode, body), resp.StatusCode, snippet(body)
}

func probeModel(p *config.Profile) string {
	for _, m := range p.AllowedModels {
		if strings.TrimSpace(m) != "" {
			return m
		}
	}
	names := make([]string, 0, len(p.ModelAliases))
	for _, m := range p.ModelAliases {
		if strings.TrimSpace(m) != "" {
			names = append(names, m)
		}
	}
	sort.Strings(names)
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

func probeBody(protocol config.Protocol, model string) map[string]any {
	if protocol == config.ProtocolResponses {
		return map[string]any{"model": model, "input": "ping", "max_output_tokens": 1, "stream": false}
	}
	return map[string]any{"model": model, "max_tokens": 1, "stream": false, "messages": []any{
		map[string]any{"role": "user", "content": "ping"},
	}}
}

func probeURL(p *config.Profile) (string, error) {
	rc := &proxyRequest{RequestContext: RequestContext{Protocol: p.Protocol}, upstreamPath: "/v1/messages"}
	return upstreamURLFor(p, rc)
}

// classifyGzipProbe mirrors the legacy probe classification:
//   - ok      200 and the body is not an error payload
//   - no      4xx whose message names the encoding/JSON parse failure
//   - unknown everything else (429/5xx/network/odd 4xx): retry in 10m
func classifyGzipProbe(status int, body []byte) string {
	if status == http.StatusOK {
		if looksLikeErrorPayload(body) {
			return gzipVerdictNone
		}
		return gzipVerdictOK
	}
	if isEncodingRejection(status, body) {
		return gzipVerdictNo
	}
	return gzipVerdictNone
}

func looksLikeErrorPayload(body []byte) bool {
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		return false
	}
	if v["error"] != nil {
		return true
	}
	if s, _ := v["type"].(string); s == "error" {
		return true
	}
	if s, _ := v["status"].(string); s == "failed" || s == "error" {
		return true
	}
	return false
}

func snippet(body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	if len(s) > 140 {
		return s[:140]
	}
	return s
}

// WarmUpstreamGzipProbes probes every auto-mode profile once in the
// background at process start, so the first real user request already knows
// whether compression is safe. It is a no-op for on/off profiles.
func (g *Gateway) WarmUpstreamGzipProbes() {
	cfg := g.config()
	if cfg == nil {
		return
	}
	var cands []Candidate
	for name, p := range cfg.Profiles {
		if p == nil {
			continue
		}
		cand := Candidate{Profile: p, Suffix: p.Suffix}
		if cand.Name() == "" {
			continue
		}
		_ = name
		if g.UpstreamGzipMode(cand) != "auto" {
			continue
		}
		cands = append(cands, cand)
	}
	go func() {
		for _, cand := range cands {
			g.startGzipProbeBlocking(cand)
		}
	}()
}
