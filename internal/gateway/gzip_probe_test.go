package gateway

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/state"
)

func TestClassifyGzipProbe(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{200, `{"id":"msg","content":[]}`, gzipVerdictOK},
		{200, `{"error":{"message":"bad"}}`, gzipVerdictNone},
		{200, `not json`, gzipVerdictOK},
		{400, `{"detail":"There was an error parsing the body"}`, gzipVerdictNo},
		{415, `unsupported content-encoding: gzip`, gzipVerdictNo},
		{429, `{"error":"rate limited"}`, gzipVerdictNone},
		{502, `bad gateway`, gzipVerdictNone},
	}
	for _, tc := range cases {
		if got := classifyGzipProbe(tc.status, []byte(tc.body)); got != tc.want {
			t.Fatalf("status=%d body=%q got %q want %q", tc.status, tc.body, got, tc.want)
		}
	}
}

// auto mode: unknown verdict → first request is plaintext, the async probe
// discovers that the upstream rejects gzip, and the client never sees a 400.
func TestAutoGzipProbeRejectKeepsRequestsPlaintext(t *testing.T) {
	var mu sync.Mutex
	var encodings []string
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		mu.Lock()
		encodings = append(encodings, r.Header.Get("Content-Encoding"))
		mu.Unlock()
		if r.Header.Get("Content-Encoding") == "gzip" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"detail":"There was an error parsing the body"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","model":"m","content":[],"usage":{"input_tokens":3,"output_tokens":1}}`))
	})
	cfg := baseConfig()
	cfg.Proxy.UpstreamRequestGzip = "auto"
	addProfile(cfg, "glm", "glm", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	cfg.Profiles["glm"].AllowedModels = []string{"m"}
	g := newTestGateway(t, cfg, Deps{})
	body := jsonBody(map[string]any{
		"model": "m", "max_tokens": 8,
		"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("a", 6000)}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("first request status=%d body=%s", res.Code, res.Body.String())
	}
	waitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(encodings) >= 2
	}, "probe to run")
	// Second real request must be plaintext, and no gzip body may reach the
	// upstream after the verdict (only the probe itself was compressed).
	res = doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("second request status=%d", res.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	plain := 0
	for _, e := range encodings[1:] {
		if e == "" {
			plain++
		}
	}
	if plain < 1 {
		t.Fatalf("real requests after verdict not plaintext: %v", encodings)
	}
	if got := g.gzipVerdict("glm"); got != gzipVerdictNo {
		t.Fatalf("verdict=%q want no", got)
	}
}

// auto mode with a gzip-friendly upstream: requests are compressed once the
// probe says ok.
func TestAutoGzipProbeAcceptEnablesCompression(t *testing.T) {
	var mu sync.Mutex
	var encodings []string
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		mu.Lock()
		encodings = append(encodings, r.Header.Get("Content-Encoding"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","model":"m","content":[],"usage":{"input_tokens":3,"output_tokens":1}}`))
	})
	cfg := baseConfig()
	cfg.Proxy.UpstreamRequestGzip = "auto"
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	cfg.Profiles["p1"].AllowedModels = []string{"m"}
	g := newTestGateway(t, cfg, Deps{})
	body := jsonBody(map[string]any{
		"model": "m", "max_tokens": 8,
		"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("a", 6000)}},
	})
	if res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a")); res.Code != http.StatusOK {
		t.Fatalf("first status=%d", res.Code)
	}
	waitFor(t, func() bool { return g.gzipVerdict("p1") == gzipVerdictOK }, "probe ok verdict")
	mu.Lock()
	encodings = encodings[:0]
	mu.Unlock()
	if res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a")); res.Code != http.StatusOK {
		t.Fatalf("second status=%d", res.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(encodings) != 1 || encodings[0] != "gzip" {
		t.Fatalf("upstream encodings=%v want [gzip]", encodings)
	}
}

// off mode never probes and never compresses.
func TestGzipModeOffNeverProbes(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Header.Get("Content-Encoding") == "gzip" {
			t.Fatalf("off mode sent a gzip body")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg","model":"m","content":[],"usage":{"input_tokens":3,"output_tokens":1}}`))
	})
	cfg := baseConfig()
	cfg.Proxy.UpstreamRequestGzip = "on"
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	cfg.Profiles["p1"].RequestGzip = "off"
	g := newTestGateway(t, cfg, Deps{})
	body := jsonBody(map[string]any{
		"model": "m", "max_tokens": 8,
		"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("a", 6000)}},
	})
	if res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a")); res.Code != http.StatusOK {
		t.Fatalf("status=%d", res.Code)
	}
	if up.count() != 1 {
		t.Fatalf("upstream calls=%d want 1 (no probe)", up.count())
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// --- hot-path cost benchmarks (documented in docs/PERFORMANCE.md) ---

func newTestGatewayB(b *testing.B, cfg *config.Config) *Gateway {
	b.Helper()
	g, err := New(func() *config.Config { return cfg }, Deps{State: state.NewMemory("test:")})
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	return g
}

func benchGatewayWithProfile(b *testing.B, mode string, verdict string) (*Gateway, Candidate) {
	b.Helper()
	cfg := baseConfig()
	cfg.Proxy.UpstreamRequestGzip = mode
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, "http://127.0.0.1:1", "sk-real")
	cfg.Profiles["p1"].AllowedModels = []string{"m"}
	g := newTestGatewayB(b, cfg)
	cand := Candidate{Profile: cfg.Profiles["p1"], Suffix: "p1"}
	if verdict != "" {
		g.markGzipVerdict("p1", verdict, gzipVerdictTTL)
	}
	return g, cand
}

func BenchmarkGzipDecisionAutoCachedOK(b *testing.B) {
	g, cand := benchGatewayWithProfile(b, "auto", gzipVerdictOK)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !g.shouldCompressRequest(cand) {
			b.Fatal("want compress")
		}
	}
}

func BenchmarkGzipDecisionForcedOn(b *testing.B) {
	g, cand := benchGatewayWithProfile(b, "on", "")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !g.shouldCompressRequest(cand) {
			b.Fatal("want compress")
		}
	}
}

func BenchmarkRequestGzipEncode64KB(b *testing.B)  { benchEncode(b, 64<<10) }
func BenchmarkRequestGzipEncode512KB(b *testing.B) { benchEncode(b, 512<<10) }

func benchEncode(b *testing.B, size int) {
	body := []byte(strings.Repeat("{\"role\":\"user\",\"content\":\"hello world\"},", size/40+1))
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := gzipRequestBody(body); !ok {
			b.Fatal("want compressed")
		}
	}
}
