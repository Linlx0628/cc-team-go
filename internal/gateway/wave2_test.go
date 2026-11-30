package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

// ---------- wave-2 test doubles ----------

type fakePolicy struct {
	pre        *Reject
	cand       *Reject
	lastGroup  string
	lastSource string
}

func (p *fakePolicy) Preflight(*RequestContext) *Reject { return p.pre }
func (p *fakePolicy) CheckCandidate(ctx *RequestContext, _ *Candidate) *Reject {
	p.lastGroup, p.lastSource = ctx.Group, ctx.GroupSource
	return p.cand
}

type fakeVision struct {
	calls    int32
	from, to []byte
}

func (f *fakeVision) Bridge(_ context.Context, _ *Candidate, _ string, body []byte) ([]byte, error) {
	atomic.AddInt32(&f.calls, 1)
	return bytes.ReplaceAll(body, f.from, f.to), nil
}

// ---------- self-heal chain ----------

func TestHealToolPattern400Resend(t *testing.T) {
	var calls int32
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.input_schema: pattern is not a valid regexp (1210)"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","model":"m","usage":{"input_tokens":10,"output_tokens":5}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	cfg.Profiles["p1"].ToolPatternCompat = "off" // exercise the reactive heal path
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})
	body := jsonBody(map[string]any{
		"model": "m", "max_tokens": 16,
		"tools": []any{map[string]any{
			"name": "t",
			"input_schema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"x": map[string]any{"type": "string", "pattern": `\p{L}+`}},
			},
		}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if up.count() != 2 {
		t.Fatalf("upstream calls=%d want 2", up.count())
	}
	second := up.at(1).Body
	if bytes.Contains(second, []byte(`"pattern"`)) {
		t.Fatalf("healed body still carries pattern: %s", second)
	}
	if rec.count() != 1 {
		t.Fatalf("usage events=%d want 1", rec.count())
	}
}

func TestHealThinkingPassback(t *testing.T) {
	var calls int32
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"messages.1.content.0.thinking: thinking mode must be passed back to the API"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_2","model":"m","usage":{"input_tokens":7,"output_tokens":3}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	g := newTestGateway(t, cfg, Deps{})
	body := jsonBody(map[string]any{
		"model": "m", "thinking": map[string]any{"type": "enabled", "budget_tokens": 1024},
		"messages": []any{map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "internal", "signature": "sig"},
				map[string]any{"type": "text", "text": "hi"},
			},
		}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	second := up.at(1).Body
	if bytes.Contains(second, []byte(`"thinking"`)) {
		t.Fatalf("healed body still carries thinking: %s", second)
	}
	if !bytes.Contains(second, []byte(`"text":"hi"`)) {
		t.Fatalf("healed body lost the user text: %s", second)
	}
}

func TestHealEmptyInputPlaceholder(t *testing.T) {
	var calls int32
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"input items array must not be empty"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"resp_1","model":"m","usage":{"input_tokens":2,"output_tokens":1}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "r1", "r1", config.ProtocolResponses, up.srv.URL, "sk-real")
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})
	body := jsonBody(map[string]any{"model": "m", "input": []any{}, "stream": false})
	res := doJSON(t, g.Handler(), "POST", "/v1/responses", body, authHeaders("jx-b"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	second := up.at(1).Body
	if !bytes.Contains(second, []byte(`"input_text"`)) || !bytes.Contains(second, []byte(`"role":"user"`)) {
		t.Fatalf("placeholder not injected: %s", second)
	}
	if rec.count() != 1 {
		t.Fatalf("usage events=%d want 1", rec.count())
	}
}

func TestHealOnlyOncePerCandidate(t *testing.T) {
	var calls int32
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"invalid schema for function: pattern is not a valid regexp (1210)"}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	cfg.Profiles["p1"].ToolPatternCompat = "off"
	g := newTestGateway(t, cfg, Deps{})
	body := jsonBody(map[string]any{
		"model": "m", "max_tokens": 8,
		"tools": []any{map[string]any{"name": "t", "input_schema": map[string]any{"type": "object", "pattern": `\p{L}+`}}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want 400 (pass-through, not failover); body=%s", res.Code, res.Body.String())
	}
	if up.count() != 2 {
		t.Fatalf("upstream calls=%d want 2 (initial + one heal)", up.count())
	}
}

// ---------- WS compact ----------

func TestWSUpgradeAndFrame(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, body []byte) {
		if !bytes.Contains(body, []byte(`"stream":true`)) {
			t.Errorf("upstream frame body not forced to stream: %s", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{"id":"resp_1","model":"m"}}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"type":"response.output_text.delta","delta":"hi"}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_1","model":"m","usage":{"input_tokens":3,"output_tokens":2}}}`+"\n\n")
	})
	cfg := baseConfig()
	addProfile(cfg, "r1", "r1", config.ProtocolResponses, up.srv.URL, "sk-real")
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})
	ts := httptest.NewServer(g.Handler())
	defer ts.Close()
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	if _, err := fmt.Fprintf(conn, "GET /r1/v1/responses HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer jx-b\r\n\r\n", u.Host, key); err != nil {
		t.Fatalf("handshake write: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("handshake read: %v", err)
	}
	if !strings.Contains(statusLine, "101") {
		t.Fatalf("handshake status %q", statusLine)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("handshake header read: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	frame := []byte(`{"type":"response.create","model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	wsWriteClientText(t, conn, frame)
	var types []string
	for {
		payload, err := wsReadServerText(t, br)
		if err != nil {
			t.Fatalf("read frame: %v (frames=%v)", err, types)
		}
		var ev map[string]any
		if err := json.Unmarshal(payload, &ev); err != nil {
			t.Fatalf("frame is not JSON: %s", payload)
		}
		typ, _ := ev["type"].(string)
		types = append(types, typ)
		if typ == "response.completed" {
			break
		}
	}
	if len(types) < 2 {
		t.Fatalf("frames=%v want at least created+delta+completed", types)
	}
	if up.count() != 1 {
		t.Fatalf("upstream calls=%d want 1", up.count())
	}
	if !bytes.Contains(up.at(0).Body, []byte("hello")) {
		t.Fatalf("upstream body lost input: %s", up.at(0).Body)
	}
	if rec.count() != 1 {
		t.Fatalf("usage events=%d want 1", rec.count())
	}
	ev := rec.last(t)
	if ev.OutputTokens != 2 || ev.InputTokens != 2+1 {
		t.Fatalf("usage event tokens in=%d out=%d want in=3 out=2", ev.InputTokens, ev.OutputTokens)
	}
}

func TestWSUnknownKeyRejected(t *testing.T) {
	g := newTestGateway(t, baseConfig(), Deps{})
	ts := httptest.NewServer(g.Handler())
	defer ts.Close()
	req, err := http.NewRequest(http.MethodGet, ts.URL+"/v1/responses", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Sec-WebSocket-Key", "0123456789abcdef")
	req.Header.Set("Sec-WebSocket-Version", "13")
	req.Header.Set("Authorization", "Bearer jx-nope")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status=%d want 404", resp.StatusCode)
	}
}

// ---------- gzip degrade ----------

func TestGzipDegradeOnRejection(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Header.Get("Content-Encoding") == "gzip" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"unsupported content-encoding: gzip"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_gz","model":"m","usage":{"input_tokens":11,"output_tokens":4}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	cfg.Profiles["p1"].ToolPatternCompat = "off" // exercise the reactive heal path
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})
	body := jsonBody(map[string]any{
		"model":      "m",
		"max_tokens": 8,
		"messages":   []any{map[string]any{"role": "user", "content": strings.Repeat("a", 6000)}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if up.count() != 2 {
		t.Fatalf("upstream calls=%d want 2 (gzip + plaintext retry)", up.count())
	}
	if got := up.at(0).Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("first attempt content-encoding=%q want gzip", got)
	}
	if got := up.at(1).Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("retry content-encoding=%q want empty", got)
	}
	// The rejection is remembered: the next request goes out in the clear.
	res = doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK || up.count() != 3 {
		t.Fatalf("second request status=%d calls=%d", res.Code, up.count())
	}
	if got := up.at(2).Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("sticky gzip disable failed: content-encoding=%q", got)
	}
}

// ---------- points reset header / retry429 / sticky LRU / vision / group ----------

func TestPointsResetHeader(t *testing.T) {
	reset := time.Date(2026, 12, 1, 0, 0, 0, 0, biztime.Location)
	pol := &fakePolicy{pre: &Reject{
		Kind:        "profile_points",
		Status:      http.StatusTooManyRequests,
		Message:     "该方案的点数预算已用尽。",
		RetryAfter:  120,
		PointsReset: reset,
		Points:      &PointsDetail{Profile: "p1", Scope: "user", Limit: 100},
	}}
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	_ = up
	g := newTestGateway(t, cfg, Deps{Policy: pol})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m"}), authHeaders("jx-a"))
	if res.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d want 429 body=%s", res.Code, res.Body.String())
	}
	if got := res.Header().Get("X-CC-Points-Reset"); got != "2026-12-01" {
		t.Fatalf("X-CC-Points-Reset=%q want 2026-12-01", got)
	}
	if !strings.Contains(res.Body.String(), "profile_points_exceeded") {
		t.Fatalf("body=%s", res.Body.String())
	}
}

func TestRetryAfter429Passthrough(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"slow down"}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	g := newTestGateway(t, cfg, Deps{Retry429Mode: "retry-after"})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m"}), authHeaders("jx-a"))
	if res.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d want 429 body=%s", res.Code, res.Body.String())
	}
	if got := res.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After=%q want 30", got)
	}
	if up.count() != 1 {
		t.Fatalf("upstream calls=%d want 1 (no retry)", up.count())
	}
}

func TestStickyLRUEviction(t *testing.T) {
	g := newTestGateway(t, baseConfig(), Deps{})
	now := time.Now()
	for i := 0; i < stickyBindingsCap+3; i++ {
		g.setStickyProfile(config.ProtocolAnthropic, "u1", fmt.Sprintf("sig-%d", i), fmt.Sprintf("p-%d", i))
	}
	if got := g.stickyProfile(config.ProtocolAnthropic, "u1", "sig-0", now); got != "" {
		t.Fatalf("oldest binding %q should have been evicted", got)
	}
	last := stickyBindingsCap + 2
	if got := g.stickyProfile(config.ProtocolAnthropic, "u1", fmt.Sprintf("sig-%d", last), now); got != fmt.Sprintf("p-%d", last) {
		t.Fatalf("newest binding=%q want p-%d", got, last)
	}
}

func TestVisionBridgeReplacement(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_v","model":"m","usage":{"input_tokens":5,"output_tokens":1}}`)
	})
	cfg := baseConfig()
	p := addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	p.ModelMultimodal = map[string]bool{"m": false}
	vision := &fakeVision{from: []byte("IMG"), to: []byte("[图片: 一只猫]")}
	g := newTestGateway(t, cfg, Deps{VisionBridge: vision})
	body := jsonBody(map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "IMG"}}}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if got := atomic.LoadInt32(&vision.calls); got != 1 {
		t.Fatalf("vision calls=%d want 1", got)
	}
	sent := up.at(0).Body
	if bytes.Contains(sent, []byte("IMG")) || !bytes.Contains(sent, []byte("[图片: 一只猫]")) {
		t.Fatalf("upstream body not bridged: %s", sent)
	}
}

func TestGroupSourceInRequestContext(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_g","model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	cfg.DefaultProfileGroup = []string{"p1"}
	pol := &fakePolicy{}
	g := newTestGateway(t, cfg, Deps{Policy: pol})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m"}), authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if pol.lastSource != "base" || pol.lastGroup == "" {
		t.Fatalf("group=%q source=%q want base group", pol.lastGroup, pol.lastSource)
	}
}

func TestStreamIdleWatchdog(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":1}}}`+"\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Stall: the gateway's streamIdleTimeout must cut the stream.
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	cfg := baseConfig()
	cfg.Proxy.StreamIdleTimeout = 150
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	g := newTestGateway(t, cfg, Deps{})
	ts := httptest.NewServer(g.Handler())
	defer ts.Close()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages", bytes.NewReader(jsonBody(map[string]any{"model": "m", "stream": true})))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer jx-a")
	req.Header.Set("Accept", "text/event-stream")
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	elapsed := time.Since(start)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("stream not cut by idle watchdog: elapsed=%s", elapsed)
	}
	if !bytes.Contains(body, []byte("message_start")) {
		t.Fatalf("body=%s", body)
	}
}

// ---------- tiny WS client helpers ----------

func wsWriteClientText(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	hdr := []byte{0x81}
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 65535:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 0x80|127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(n))
		hdr = append(hdr, b[:]...)
	}
	mask := [4]byte{1, 2, 3, 4}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := conn.Write(append(hdr, masked...)); err != nil {
		t.Fatalf("write ws frame: %v", err)
	}
}

func wsReadServerText(t *testing.T, br *bufio.Reader) ([]byte, error) {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		return nil, err
	}
	opcode := hdr[0] & 0x0f
	length := int64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return nil, err
		}
		length = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(br, b[:]); err != nil {
			return nil, err
		}
		length = int64(binary.BigEndian.Uint64(b[:]))
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return nil, err
	}
	if opcode == 0x8 {
		return nil, io.EOF
	}
	return payload, nil
}

func TestToolPatternCompatAutoStripsBeforeForward(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","model":"m","usage":{"input_tokens":10,"output_tokens":5}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	g := newTestGateway(t, cfg, Deps{})
	body := jsonBody(map[string]any{
		"model": "m", "max_tokens": 8,
		"tools": []any{map[string]any{"name": "t", "input_schema": map[string]any{"type": "object", "pattern": `\p{L}+`}}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if up.count() != 1 {
		t.Fatalf("upstream calls=%d want 1 (proactive strip, no heal)", up.count())
	}
	if bytes.Contains(up.at(0).Body, []byte(`"pattern"`)) {
		t.Fatalf("forwarded body still carries pattern: %s", up.at(0).Body)
	}
}

// BigModel's FastAPI Anthropic endpoint rejects gzip request bodies with a 400
// whose message names neither gzip nor JSON. The gateway must retry the
// request in plaintext inside the same client call and sticky-disable gzip.
func TestGzipDegradeOnFastAPIBodyParseError(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Header.Get("Content-Encoding") == "gzip" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"detail":"There was an error parsing the body"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_gz2","model":"m","usage":{"input_tokens":11,"output_tokens":4}}`)
	})
	cfg := baseConfig()
	addProfile(cfg, "p1", "p1", config.ProtocolAnthropic, up.srv.URL, "sk-real")
	rec := &fakeRecorder{}
	g := newTestGateway(t, cfg, Deps{Recorder: rec})
	body := jsonBody(map[string]any{
		"model":      "m",
		"max_tokens": 8,
		"messages":   []any{map[string]any{"role": "user", "content": strings.Repeat("a", 6000)}},
	})
	res := doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if up.count() != 2 {
		t.Fatalf("upstream calls=%d want 2 (gzip + plaintext retry)", up.count())
	}
	if got := up.at(0).Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("first attempt content-encoding=%q want gzip", got)
	}
	if got := up.at(1).Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("retry content-encoding=%q want empty", got)
	}
	res = doJSON(t, g.Handler(), "POST", "/v1/messages", body, authHeaders("jx-a"))
	if res.Code != http.StatusOK || up.count() != 3 {
		t.Fatalf("second request status=%d calls=%d", res.Code, up.count())
	}
	if got := up.at(2).Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("sticky gzip disable failed: content-encoding=%q", got)
	}
}
