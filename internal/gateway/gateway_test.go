package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/state"
)

// ---------- test doubles ----------

type fakeRecorder struct {
	mu     sync.Mutex
	events []UsageEvent
}

func (f *fakeRecorder) RecordUsage(_ context.Context, ev UsageEvent) error {
	f.mu.Lock()
	f.events = append(f.events, ev)
	f.mu.Unlock()
	return nil
}

func (f *fakeRecorder) last(t *testing.T) UsageEvent {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.events) == 0 {
		t.Fatal("no usage event recorded")
	}
	return f.events[len(f.events)-1]
}

func (f *fakeRecorder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.events)
}

type captured struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   []byte
}

type mockUpstream struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	caps    []captured
	handler func(w http.ResponseWriter, r *http.Request, body []byte)
}

func newMockUpstream(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body []byte)) *mockUpstream {
	t.Helper()
	m := &mockUpstream{t: t, handler: h}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		m.mu.Lock()
		m.caps = append(m.caps, captured{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: body})
		m.mu.Unlock()
		m.handler(w, r, body)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockUpstream) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.caps)
}

func (m *mockUpstream) at(i int) captured {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i < 0 || i >= len(m.caps) {
		m.t.Fatalf("upstream request %d not captured (have %d)", i, len(m.caps))
	}
	return m.caps[i]
}

func (m *mockUpstream) last() captured { return m.at(m.count() - 1) }

// ---------- config / gateway helpers ----------

func baseConfig() *config.Config {
	cfg := &config.Config{}
	cfg.Server.BaseURL = "http://gw.test"
	cfg.Server.MaxRequestBodyMB = 50
	cfg.Proxy = config.ProxyConfig{
		Timeout:                  3000,
		StreamTimeout:            3000,
		MaxRetries:               1,
		RetryDelay:               5,
		RetryableStatusCodes:     []int{429, 502, 503, 504},
		MaxConcurrentPerUser:     10,
		RateLimitPerMinute:       10000,
		IPRateLimitPerMinute:     10000,
		CircuitBreakerFailures:   5,
		CircuitBreakerCooldown:   500,
		RateLimitFallbackSeconds: 120,
		StreamIdleTimeout:        5000,
		StickySessionTTLSeconds:  300,
		UpstreamRequestGzip:      "on",
	}
	cfg.Users = map[string]*config.User{
		"jx-a": {Username: "Alice"},
		"jx-b": {Username: "Bob"},
	}
	cfg.Profiles = map[string]*config.Profile{}
	return cfg
}

func addProfile(cfg *config.Config, name, suffix string, protocol config.Protocol, upstream, realKey string) *config.Profile {
	p := &config.Profile{
		Name:     name,
		Suffix:   suffix,
		Protocol: protocol,
		Upstream: upstream,
		Users:    map[string]*config.ProfileUser{},
	}
	if protocol == config.ProtocolAnthropic {
		p.Users["jx-a"] = &config.ProfileUser{Key: realKey}
	} else {
		p.Users["jx-b"] = &config.ProfileUser{Key: realKey}
	}
	cfg.Profiles[name] = p
	return p
}

func newTestGateway(t *testing.T, cfg *config.Config, deps Deps) *Gateway {
	t.Helper()
	if deps.State == nil {
		deps.State = state.NewMemory("test:")
	}
	g, err := New(func() *config.Config { return cfg }, deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return g
}

func doJSON(t *testing.T, h http.Handler, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = "192.0.2.10:12345"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func authHeaders(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json"}
}

func jsonBody(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func decodeJSON(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode JSON %q: %v", string(b), err)
	}
	return m
}

// ---------- routing / auth ----------

func TestRoutingRejectsUnsupportedEndpoints(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	cfg.DefaultProfileGroup = []string{"anth1"}
	g := newTestGateway(t, cfg, Deps{})

	for _, tc := range []struct{ method, path string }{
		{"POST", "/v1/chat/completions"},
		{"GET", "/v1/responses/resp_123"},
	} {
		rec := doJSON(t, g.Handler(), tc.method, tc.path, []byte(`{}`), authHeaders("jx-a"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s: status = %d, want 404", tc.method, tc.path, rec.Code)
		}
		m := decodeJSON(t, rec.Body.Bytes())
		errObj, _ := m["error"].(map[string]any)
		if errObj["code"] != "unsupported_endpoint" {
			t.Fatalf("%s %s: code = %v, want unsupported_endpoint", tc.method, tc.path, errObj["code"])
		}
	}
	if up.count() != 0 {
		t.Fatalf("unsupported endpoints reached the upstream %d times", up.count())
	}
}

func TestUnknownVirtualKeyHiddenAs404(t *testing.T) {
	cfg := baseConfig()
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { w.WriteHeader(200) })
	addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	cfg.DefaultProfileGroup = []string{"anth1"}
	g := newTestGateway(t, cfg, Deps{})

	rec := doJSON(t, g.Handler(), "POST", "/v1/messages", []byte(`{"model":"m","messages":[]}`), authHeaders("jx-unknown"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "Not found" {
		t.Fatalf("body = %q, want Not found", got)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type = %q, want text/plain", ct)
	}
}

func TestCrossProtocolRejected(t *testing.T) {
	cfgUp := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { w.WriteHeader(200) })
	cfg := baseConfig()
	addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, cfgUp.srv.URL, "sk-anth")
	resp1 := addProfile(cfg, "resp1", "resp1", config.ProtocolResponses, cfgUp.srv.URL, "sk-resp")
	resp1.IsDefault = true
	cfg.DefaultProfileGroup = []string{"anth1"}
	cfg.ResponsesProfileGroup = []string{"resp1"}
	g := newTestGateway(t, cfg, Deps{})

	// Anthropic request addressed to a responses profile.
	rec := doJSON(t, g.Handler(), "POST", "/resp1/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	// Responses request addressed to an anthropic profile.
	rec = doJSON(t, g.Handler(), "POST", "/anth1/v1/responses", jsonBody(map[string]any{"model": "m", "input": []any{}}), authHeaders("jx-b"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if cfgUp.count() != 0 {
		t.Fatalf("cross-protocol requests reached upstream %d times", cfgUp.count())
	}
}

// ---------- non-streaming forwarding & accounting ----------

func TestAnthropicNonStreamingForwarding(t *testing.T) {
	upstreamBody := `{"id":"msg_1","type":"message","model":"claude-up","usage":{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":0}}`
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, upstreamBody)
	})
	cfg := baseConfig()
	p := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	p.ModelAliases = map[string]string{"claude-alias": "claude-real"}
	p.AllowedModels = []string{"claude-real"}
	p.IsDefault = true
	cfg.DefaultProfileGroup = []string{"anth1"}
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})

	reqBody := jsonBody(map[string]any{"model": "claude-alias", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages?beta=1", reqBody, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if got := res.Body.String(); got != upstreamBody {
		t.Fatalf("body not verbatim:\n got %s\nwant %s", got, upstreamBody)
	}
	if up.count() != 1 {
		t.Fatalf("upstream calls = %d, want 1", up.count())
	}
	cap := up.last()
	if cap.Path != "/v1/messages" {
		t.Fatalf("upstream path = %q, want /v1/messages", cap.Path)
	}
	if got := cap.Header.Get("Authorization"); got != "Bearer sk-anth" {
		t.Fatalf("authorization = %q", got)
	}
	if got := cap.Header.Get("X-Api-Key"); got != "sk-anth" {
		t.Fatalf("x-api-key = %q", got)
	}
	if got := cap.Header.Get("Accept-Encoding"); got != "" {
		t.Fatalf("accept-encoding should be stripped, got %q", got)
	}
	var sent map[string]any
	if err := json.Unmarshal(cap.Body, &sent); err != nil {
		t.Fatalf("decode upstream body: %v", err)
	}
	if sent["model"] != "claude-real" {
		t.Fatalf("upstream model = %v, want alias target claude-real", sent["model"])
	}
	ev := rec.last(t)
	if ev.Profile != "anth1" || ev.Protocol != "anthropic" || ev.UserKey != "jx-a" || ev.UserName != "Alice" {
		t.Fatalf("event identity = %+v", ev)
	}
	if ev.Model != "claude-up" {
		t.Fatalf("event model = %q, want claude-up", ev.Model)
	}
	if ev.InputTokens != 1000 || ev.OutputTokens != 200 || ev.CacheReadTokens != 0 {
		t.Fatalf("event tokens = %+v", ev)
	}
	if ev.WeightedTokens != 1200 {
		t.Fatalf("weighted = %d, want 1200", ev.WeightedTokens)
	}
	if len(ev.Date) != 10 || !strings.Contains(ev.Hour, ":") {
		t.Fatalf("date/hour = %q %q", ev.Date, ev.Hour)
	}
	if ev.PointsMode {
		t.Fatalf("points mode should be off by default")
	}
}

func TestResponsesNonStreamingAccountingWithCachedTokens(t *testing.T) {
	upstreamBody := `{"id":"resp_1","model":"gpt-up","usage":{"input_tokens":1000,"output_tokens":200,"input_tokens_details":{"cached_tokens":400}}}`
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, upstreamBody)
	})
	cfg := baseConfig()
	resp1 := addProfile(cfg, "resp1", "resp1", config.ProtocolResponses, up.srv.URL, "sk-resp")
	resp1.IsDefault = true
	cfg.ResponsesProfileGroup = []string{"resp1"}
	cfg.Profiles["anth1"] = &config.Profile{Name: "anth1", Suffix: "anth1", Protocol: config.ProtocolAnthropic, Upstream: up.srv.URL, IsDefault: true, Users: map[string]*config.ProfileUser{"jx-a": {Key: "sk-anth"}}}
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})

	res := doJSON(t, g.Handler(), "POST", "/v1/responses", jsonBody(map[string]any{"model": "gpt-5", "input": []any{}}), authHeaders("jx-b"))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if res.Body.String() != upstreamBody {
		t.Fatalf("body not verbatim: %s", res.Body.String())
	}
	ev := rec.last(t)
	if ev.Protocol != "responses" || ev.Profile != "resp1" {
		t.Fatalf("event = %+v", ev)
	}
	if ev.InputTokens != 1000 || ev.CacheReadTokens != 400 || ev.StoreInputTokens != 600 {
		t.Fatalf("cache accounting = %+v", ev)
	}
	if ev.WeightedTokens != 800 {
		t.Fatalf("weighted = %d, want 800", ev.WeightedTokens)
	}
}

func TestPointsModeAccounting(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"model":"m","usage":{"input_tokens":1000,"output_tokens":200,"cache_creation_input_tokens":100}}`)
	})
	cfg := baseConfig()
	p := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	p.IsDefault = true
	p.PointsEligible = true
	cfg.DefaultProfileGroup = []string{"anth1"}
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec, RateSelector: testRateSelector{points: true}})

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d", res.Code)
	}
	ev := rec.last(t)
	if !ev.PointsMode {
		t.Fatalf("expected points mode event")
	}
	// (1000 + 0*0.1 + 100*0.01 + 200) * 1 * 1 = 1201
	if ev.BillingWeightedTokens != 1201 {
		t.Fatalf("billing weighted = %d, want 1201", ev.BillingWeightedTokens)
	}
	if ev.PointRate != 1 {
		t.Fatalf("point rate = %v, want 1", ev.PointRate)
	}
}

// ---------- model catalogue ----------

func TestModelsSynthesis(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Fatalf("models must not touch the upstream")
	})
	cfg := baseConfig()
	resp1 := addProfile(cfg, "resp1", "resp1", config.ProtocolResponses, up.srv.URL, "sk-resp")
	resp1.IsDefault = true
	resp1.AllowedModels = []string{"gpt-5", "*"}
	resp1.ModelAliases = map[string]string{"gpt-5-mini": "gpt-5"}
	cfg.ResponsesProfileGroup = []string{"resp1"}
	cfg.Profiles["anth1"] = &config.Profile{Name: "anth1", Suffix: "anth1", Protocol: config.ProtocolAnthropic, Upstream: up.srv.URL, Users: map[string]*config.ProfileUser{"jx-a": {Key: "sk-anth"}}}
	g := newTestGateway(t, cfg, Deps{})

	res := doJSON(t, g.Handler(), "GET", "/v1/models", nil, map[string]string{"Authorization": "Bearer jx-b"})
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	var payload struct {
		Object string `json:"object"`
		Data   []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Created int    `json:"created"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.Object != "list" || len(payload.Data) != 2 {
		t.Fatalf("payload = %+v", payload)
	}
	got := []string{payload.Data[0].ID, payload.Data[1].ID}
	if strings.Join(got, ",") != "gpt-5,gpt-5-mini" {
		t.Fatalf("ids = %v", got)
	}
	if payload.Data[0].OwnedBy != "cc-team" || payload.Data[0].Created != 0 || payload.Data[0].Object != "model" {
		t.Fatalf("item shape = %+v", payload.Data[0])
	}

	// HEAD returns headers but no body.
	head := doJSON(t, g.Handler(), "HEAD", "/v1/models", nil, map[string]string{"X-Api-Key": "jx-b"})
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("HEAD status = %d body = %q", head.Code, head.Body.String())
	}

	// Suffix-addressed catalogue.
	suffixed := doJSON(t, g.Handler(), "GET", "/resp1/v1/models", nil, map[string]string{"X-Api-Key": "jx-b"})
	if suffixed.Code != http.StatusOK {
		t.Fatalf("suffix models status = %d body = %s", suffixed.Code, suffixed.Body.String())
	}

	// Unknown key is rejected on the models endpoint too.
	unauth := doJSON(t, g.Handler(), "GET", "/v1/models", nil, map[string]string{"Authorization": "Bearer jx-unknown"})
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key models status = %d, want 401", unauth.Code)
	}
	if up.count() != 0 {
		t.Fatalf("models reached upstream %d times", up.count())
	}
}

// ---------- retries, failover, breaker ----------

func TestPlanLimit429FailsOverToNextCandidate(t *testing.T) {
	limited := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"AccountQuotaExceeded","code":1310}}`)
	})
	backup := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_backup","model":"claude-up","usage":{"input_tokens":10,"output_tokens":5}}`)
	})
	cfg := baseConfig()
	a1 := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, limited.srv.URL, "sk-anth-1")
	a1.IsDefault = true
	addProfile(cfg, "anth2", "anth2", config.ProtocolAnthropic, backup.srv.URL, "sk-anth-2")
	cfg.DefaultProfileGroup = []string{"anth1", "anth2"}
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if limited.count() != 1 || backup.count() != 1 {
		t.Fatalf("upstream calls limited=%d backup=%d, want 1/1", limited.count(), backup.count())
	}
	if ev := rec.last(t); ev.Profile != "anth2" {
		t.Fatalf("served by %q, want anth2", ev.Profile)
	}
	if _, limitedNow := g.profileRateLimited("anth1", time.Now()); !limitedNow {
		t.Fatalf("anth1 should be marked rate limited")
	}
}

func TestFrequency429RetriesSameUpstreamWithoutFailover(t *testing.T) {
	freq := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"Too many requests, please slow down"}}`)
	})
	backup := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Fatalf("frequency 429 must not fail over")
	})
	cfg := baseConfig()
	a1 := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, freq.srv.URL, "sk-anth-1")
	a1.IsDefault = true
	addProfile(cfg, "anth2", "anth2", config.ProtocolAnthropic, backup.srv.URL, "sk-anth-2")
	cfg.DefaultProfileGroup = []string{"anth1", "anth2"}
	cfg.Proxy.MaxRetries = 1
	g := newTestGateway(t, cfg, Deps{})

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", res.Code)
	}
	if freq.count() != 2 {
		t.Fatalf("same-upstream attempts = %d, want 2", freq.count())
	}
	if backup.count() != 0 {
		t.Fatalf("frequency 429 failed over to backup")
	}
}

func TestBreakerOpensAfterRepeatedUpstreamFailures(t *testing.T) {
	broken := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"boom"}`)
	})
	cfg := baseConfig()
	a1 := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, broken.srv.URL, "sk-anth-1")
	a1.IsDefault = true
	cfg.DefaultProfileGroup = []string{"anth1"}
	cfg.Proxy.MaxRetries = 0
	cfg.Proxy.CircuitBreakerFailures = 2
	g := newTestGateway(t, cfg, Deps{})

	reqBody := jsonBody(map[string]any{"model": "m", "messages": []any{}})
	for i := 0; i < 2; i++ {
		res := doJSON(t, g.Handler(), "POST", "/v1/messages", reqBody, authHeaders("jx-a"))
		if res.Code != http.StatusInternalServerError {
			t.Fatalf("attempt %d: status = %d, want 500 pass-through", i, res.Code)
		}
	}
	if _, allowed := g.breakerAllow("anth1", time.Now()); allowed {
		t.Fatalf("breaker should be open after repeated failures")
	}
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", reqBody, authHeaders("jx-a"))
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 while breaker open; body=%s", res.Code, res.Body.String())
	}
}

func TestStickySessionPrefersBoundProfile(t *testing.T) {
	first := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Fatalf("sticky binding must skip the route head")
	})
	second := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	cfg := baseConfig()
	a1 := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, first.srv.URL, "sk-anth-1")
	a1.IsDefault = true
	addProfile(cfg, "anth2", "anth2", config.ProtocolAnthropic, second.srv.URL, "sk-anth-2")
	cfg.DefaultProfileGroup = []string{"anth1", "anth2"}
	g := newTestGateway(t, cfg, Deps{})
	g.setStickyProfile(config.ProtocolAnthropic, "jx-a", "hdr:s1", "anth2")
	headers := authHeaders("jx-a")
	headers["Session-Id"] = "s1"
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), headers)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d", res.Code)
	}
	if first.count() != 0 || second.count() != 1 {
		t.Fatalf("sticky ordering not applied: first=%d second=%d", first.count(), second.count())
	}
}

func TestGroupMemberSuffixRestriction(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth-1")
	addProfile(cfg, "anth2", "anth2", config.ProtocolAnthropic, up.srv.URL, "sk-anth-2")
	cfg.DefaultProfileGroup = []string{"anth1", "anth2"}
	cfg.RestrictGroupSuffix = true
	cfg.Users["jx-super"] = &config.User{Username: "Root", SuperUser: true}
	g := newTestGateway(t, cfg, Deps{})

	body := jsonBody(map[string]any{"model": "m", "messages": []any{}})
	denied := doJSON(t, g.Handler(), "POST", "/anth1/v1/messages", body, authHeaders("jx-a"))
	if denied.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", denied.Code)
	}
	if !strings.Contains(denied.Body.String(), "group_member_restricted") {
		t.Fatalf("body = %s", denied.Body.String())
	}
	allowed := doJSON(t, g.Handler(), "POST", "/anth1/v1/messages", body, authHeaders("jx-super"))
	if allowed.Code != http.StatusOK {
		t.Fatalf("super user status = %d, body = %s", allowed.Code, allowed.Body.String())
	}
}

// ---------- streaming ----------

const anthropicSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-up\",\"usage\":{\"input_tokens\":300,\"cache_read_input_tokens\":50}}}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
	"event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":7}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

func writeSSE(w http.ResponseWriter, frames ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	if fl != nil {
		fl.Flush()
	}
	for _, f := range frames {
		_, _ = io.WriteString(w, f)
		if fl != nil {
			fl.Flush()
		}
	}
}

func TestStreamingPassthroughAndUsage(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		writeSSE(w, anthropicSSE)
	})
	cfg := baseConfig()
	p := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	p.IsDefault = true
	cfg.DefaultProfileGroup = []string{"anth1"}
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})

	headers := authHeaders("jx-a")
	headers["Accept"] = "text/event-stream"
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "stream": true, "messages": []any{}}), headers)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if got := res.Body.String(); got != anthropicSSE {
		t.Fatalf("stream not verbatim:\n got %q\nwant %q", got, anthropicSSE)
	}
	if ct := res.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	cap := up.last()
	if got := cap.Header.Get("Accept"); !strings.Contains(got, "text/event-stream") {
		t.Fatalf("upstream accept = %q", got)
	}
	ev := rec.last(t)
	if ev.InputTokens != 300 || ev.OutputTokens != 7 || ev.CacheReadTokens != 50 {
		t.Fatalf("stream usage = %+v", ev)
	}
	if ev.WeightedTokens != 307 {
		t.Fatalf("stream weighted = %d, want 307", ev.WeightedTokens)
	}
}

func TestStreamFirstFramePlanLimitFailsOverBeforeWriting(t *testing.T) {
	limitedSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_first\"}}\n\n" +
		"event: response.failed\ndata: {\"type\":\"response.failed\",\"error\":{\"message\":\"usage limit reached for this account\"}}\n\n"
	okSSE := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_second\"}}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_second\",\"model\":\"gpt-up\",\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n"
	limited := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { writeSSE(w, limitedSSE) })
	backup := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) { writeSSE(w, okSSE) })
	cfg := baseConfig()
	r1 := addProfile(cfg, "resp1", "resp1", config.ProtocolResponses, limited.srv.URL, "sk-resp-1")
	r1.IsDefault = true
	addProfile(cfg, "resp2", "resp2", config.ProtocolResponses, backup.srv.URL, "sk-resp-2")
	cfg.ResponsesProfileGroup = []string{"resp1", "resp2"}
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})

	headers := authHeaders("jx-b")
	headers["Accept"] = "text/event-stream"
	res := doJSON(t, g.Handler(), "POST", "/v1/responses", jsonBody(map[string]any{"model": "gpt-5", "stream": true, "input": []any{}}), headers)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	got := res.Body.String()
	if !strings.Contains(got, "resp_second") || strings.Contains(got, "resp_first") {
		t.Fatalf("client saw wrong stream: %q", got)
	}
	if limited.count() != 1 || backup.count() != 1 {
		t.Fatalf("upstream calls limited=%d backup=%d", limited.count(), backup.count())
	}
	if ev := rec.last(t); ev.Profile != "resp2" {
		t.Fatalf("served by %q, want resp2", ev.Profile)
	}
}

// ---------- body limit & self-heal hook ----------

func TestRequestBodyLimit(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		t.Fatalf("oversized body must not reach upstream")
	})
	cfg := baseConfig()
	p := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	p.IsDefault = true
	cfg.DefaultProfileGroup = []string{"anth1"}
	cfg.Server.MaxRequestBodyMB = 1
	g := newTestGateway(t, cfg, Deps{})

	big := bytes.Repeat([]byte("a"), 2*1024*1024)
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", big, authHeaders("jx-a"))
	if res.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", res.Code)
	}
	if got := strings.TrimSpace(res.Body.String()); got != "Request body too large." {
		t.Fatalf("body = %q", got)
	}
	if ct := res.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type = %q, want text/plain", ct)
	}
	if up.count() != 0 {
		t.Fatalf("oversized request reached upstream")
	}
}

type healFunc func(ctx *RequestContext, cand *Candidate, status int, respBody []byte) []byte

func (f healFunc) Heal(ctx *RequestContext, cand *Candidate, status int, respBody []byte) []byte {
	return f(ctx, cand, status, respBody)
}

func TestHealerRetriesOnceWithRepairedBody(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if bytes.Contains(body, []byte("BADFLAG")) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"invalid schema for function 'tool'"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"model":"m","usage":{"input_tokens":5,"output_tokens":2}}`)
	})
	cfg := baseConfig()
	p := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	p.IsDefault = true
	cfg.DefaultProfileGroup = []string{"anth1"}
	cfg.Proxy.MaxRetries = 0
	cfg.Proxy.RetryableStatusCodes = nil
	healer := healFunc(func(ctx *RequestContext, cand *Candidate, status int, respBody []byte) []byte {
		if status != http.StatusBadRequest || !bytes.Contains(respBody, []byte("invalid schema for function")) {
			return nil
		}
		return bytes.ReplaceAll(ctx.Body, []byte("BADFLAG"), []byte("goodflag"))
	})
	g := newTestGateway(t, cfg, Deps{Healer: healer})

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "tool": "BADFLAG", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Code, res.Body.String())
	}
	if up.count() != 2 {
		t.Fatalf("upstream calls = %d, want 2 (heal retry)", up.count())
	}
	if !bytes.Contains(up.at(1).Body, []byte("goodflag")) || bytes.Contains(up.at(1).Body, []byte("BADFLAG")) {
		t.Fatalf("healed body not used: %s", up.at(1).Body)
	}
}

func TestHealthEndpoint(t *testing.T) {
	g := newTestGateway(t, baseConfig(), Deps{})
	res := doJSON(t, g.Handler(), "GET", "/healthz", nil, nil)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d", res.Code)
	}
	if m := decodeJSON(t, res.Body.Bytes()); m["status"] != "ok" {
		t.Fatalf("body = %s", res.Body.String())
	}
}

// testRateSelector lets tests opt into points mode without a store.
type testRateSelector struct{ points bool }

func (s testRateSelector) PointsMode(string) bool { return s.points }
func (testRateSelector) QuotaRate(*config.Profile, string, time.Time) float64 {
	return 1
}
func (testRateSelector) CacheReadQuotaRate(*config.Profile) float64 { return 0 }
func (testRateSelector) PointRate(*config.Profile, string, time.Time) float64 {
	return 1
}
func (testRateSelector) Factor(string, *config.Profile) float64 { return 1 }
func (testRateSelector) ReadFactor() float64                    { return 0.1 }
func (testRateSelector) WriteFactor() float64                   { return 0.01 }
