package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/httpzip"
	"cc-team-go/internal/state"
)

// Gateway is the data-plane HTTP handler factory. It is safe for concurrent
// use and holds no request state of its own.
type Gateway struct {
	health      *routeHealth
	smart       *smartRouter
	cfgProvider func() *config.Config
	deps        Deps
	client      *http.Client
	sticky      *stickyLRU
	runtime     runtimeCounters

	// Upstream request-gzip probe bookkeeping (see gzip_probe.go).
	gzipCache    sync.Map // profile -> gzipCachedVerdict
	gzipProbing  sync.Map // profile -> struct{} (single-flight)
	gzipProbeSem chan struct{}
}

// New builds a Gateway. cfgProvider is called per request (it may return a new
// config snapshot at any time, e.g. config.Manager.Current). New never mutates
// the supplied config.
func New(cfgProvider func() *config.Config, deps Deps) (*Gateway, error) {
	if cfgProvider == nil {
		return nil, errors.New("gateway: cfgProvider is required")
	}
	g := &Gateway{
		cfgProvider:  cfgProvider,
		deps:         deps,
		sticky:       newStickyLRU(),
		gzipProbeSem: make(chan struct{}, gzipProbeConcurrent),
		health:       newRouteHealth(),
		smart:        &smartRouter{},
	}
	g.runtime.m = map[string]*atomic.Int64{}
	if g.deps.Clock == nil {
		g.deps.Clock = time.Now
	}
	if g.deps.Logger == nil {
		g.deps.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{}))
	}
	if g.deps.State == nil {
		cfg := cfgProvider()
		if cfg == nil {
			return nil, errors.New("gateway: cfgProvider returned nil config")
		}
		st, err := state.New(cfg)
		if err != nil {
			return nil, fmt.Errorf("gateway: state store: %w", err)
		}
		g.deps.State = st
	}
	if g.deps.Recorder == nil {
		g.deps.Recorder = NopRecorder{}
	}
	if g.deps.Healer == nil {
		g.deps.Healer = defaultHealer{}
	}
	if g.deps.RateSelector == nil {
		g.deps.RateSelector = defaultRateSelector{g: g}
	}
	if g.deps.Transport == nil {
		g.deps.Transport = defaultTransport()
	}
	g.client = &http.Client{Transport: g.deps.Transport}
	return g, nil
}

func defaultTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   50,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// Handler returns the http.Handler serving /v1/messages, /v1/responses, the
// profile-prefixed variants and local /v1/models synthesis.
func (g *Gateway) Handler() http.Handler { return http.HandlerFunc(g.serveHTTP) }

func (g *Gateway) serveHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := g.config()
	if cfg == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "gateway is not configured"})
		return
	}
	switch r.URL.Path {
	case "/health", "/healthz":
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
		return
	}
	ib := classifyInboundPath(r.URL.Path)
	switch ib.Kind {
	case inboundUnsupported:
		sendOpenAIError(w, http.StatusNotFound, "unsupported_endpoint", ib.Reason, nil)
	case inboundModels:
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			sendOpenAIError(w, http.StatusNotFound, "unsupported_endpoint", "Unsupported HTTP method for this endpoint.", nil)
			return
		}
		g.handleModels(w, r, ib)
	case inboundResponses:
		// The Codex remote-compact channel upgrades GET /v1/responses (with
		// optional profile suffix) to a WebSocket.
		if r.Method == http.MethodGet && isWebSocketUpgrade(r) {
			g.handleWSCompact(w, r, ib)
			return
		}
		if r.Method != http.MethodPost {
			sendOpenAIError(w, http.StatusNotFound, "unsupported_endpoint", "Unsupported HTTP method for this endpoint.", nil)
			return
		}
		g.handleProxy(w, r, ib)
	case inboundAnthropic:
		g.handleProxy(w, r, ib)
	}
}

func (g *Gateway) config() *config.Config { return g.cfgProvider() }

func (g *Gateway) now() time.Time { return g.deps.Clock() }

func (g *Gateway) logger() *slog.Logger { return g.deps.Logger }

// writeJSONResponse forwards a buffered upstream response, dropping hop-by-hop
// headers and encoding headers that no longer describe the body. The body is
// gzipped for clients that negotiated it (egress optimisation).
func (g *Gateway) writeJSONResponse(w http.ResponseWriter, r *http.Request, cfg *config.Config, status int, h http.Header, body []byte, attempt int) {
	g.writeCompressed(w, r, cfg, status, h, body, attempt)
}

// writeBufferedResponse forwards an upstream non-200 body as-is (used by the
// streaming path before any SSE byte has been produced).
func (g *Gateway) writeBufferedResponse(w http.ResponseWriter, r *http.Request, cfg *config.Config, status int, h http.Header, body []byte) {
	g.writeCompressed(w, r, cfg, status, h, body, 0)
}

func (g *Gateway) writeCompressed(w http.ResponseWriter, r *http.Request, cfg *config.Config, status int, h http.Header, body []byte, attempt int) {
	copyResponseHeaders(w.Header(), h)
	if attempt > 0 {
		w.Header().Set("X-Proxy-Retry", fmt.Sprintf("%d", attempt))
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	if cfg != nil && cfg.Proxy.ResponseGzipEnabled() && httpzip.Accepts(r) &&
		w.Header().Get("Content-Encoding") == "" &&
		httpzip.Compressible(w.Header().Get("Content-Type")) {
		if enc, ok := httpzip.Bytes(body); ok {
			body = enc
			w.Header().Set("Content-Encoding", "gzip")
			httpzip.AddVary(w.Header(), "Accept-Encoding")
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

var hopByHopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
	"Content-Length", "Content-Encoding",
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vv := range src {
		canonical := http.CanonicalHeaderKey(k)
		if isHopByHop(canonical) {
			continue
		}
		for _, v := range vv {
			dst.Add(canonical, v)
		}
	}
}

func isHopByHop(name string) bool {
	for _, h := range hopByHopHeaders {
		if http.CanonicalHeaderKey(h) == name {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"internal encoding error"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func flushResponse(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func intOr(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}
