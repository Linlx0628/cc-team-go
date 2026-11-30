package gateway

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cc-team-go/internal/config"
)

func TestWriteCompressedJSONGzip(t *testing.T) {
	g := &Gateway{}
	cfg := config.Default()
	body := []byte(`{"data":"` + strings.Repeat("token-", 400) + `"}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	h := http.Header{"Content-Type": []string{"application/json"}}
	g.writeCompressed(rec, req, cfg, http.StatusOK, h, body, 0)

	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	raw, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(raw) != string(body) {
		t.Fatalf("decoded body mismatch")
	}
	if rec.Body.Len() >= len(body) {
		t.Fatalf("compressed size %d >= raw %d", rec.Body.Len(), len(body))
	}
}

func TestWriteCompressedJSONSkipsIdentityClients(t *testing.T) {
	g := &Gateway{}
	cfg := config.Default()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	rec := httptest.NewRecorder()
	g.writeCompressed(rec, req, cfg, http.StatusOK, http.Header{"Content-Type": []string{"application/json"}},
		[]byte(strings.Repeat("x", 4096)), 0)
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want identity", got)
	}
}

func TestWriteCompressedJSONCanBeDisabled(t *testing.T) {
	g := &Gateway{}
	cfg := config.Default()
	off := false
	cfg.Proxy.ResponseGzip = &off
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	g.writeCompressed(rec, req, cfg, http.StatusOK, http.Header{"Content-Type": []string{"application/json"}},
		[]byte(strings.Repeat("x", 4096)), 0)
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want identity when disabled", got)
	}
}

func TestStreamResponseGzip(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for _, ev := range []string{
			`event: content_block_delta` + "\n" + `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"` + strings.Repeat("hello ", 200) + `"}}` + "\n\n",
			`data: {"type":"message_delta","usage":{"output_tokens":42}}` + "\n\n",
			"data: [DONE]\n\n",
		} {
			_, _ = io.WriteString(w, ev)
			w.(http.Flusher).Flush()
		}
	})
	cfg := baseConfig()
	addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	cfg.DefaultProfileGroup = []string{"anth1"}
	g := newTestGateway(t, cfg, Deps{})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","stream":true,"messages":[]}`))
	req.RemoteAddr = "192.0.2.10:12345"
	req.Header.Set("Authorization", "Bearer jx-a")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	raw, _ := io.ReadAll(zr)
	text := string(raw)
	if !strings.Contains(text, "content_block_delta") || !strings.Contains(text, "[DONE]") {
		t.Fatalf("decoded SSE missing events: %q", text[:min(200, len(text))])
	}
	if !strings.Contains(text, `"output_tokens":42`) {
		t.Fatalf("decoded SSE missing usage event")
	}
}

func TestStreamResponseIdentityWithoutAcceptEncoding(t *testing.T) {
	up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\n\n")
	})
	cfg := baseConfig()
	addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
	cfg.DefaultProfileGroup = []string{"anth1"}
	g := newTestGateway(t, cfg, Deps{})

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"m","stream":true}`))
	req.RemoteAddr = "192.0.2.10:12345"
	req.Header.Set("Authorization", "Bearer jx-a")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	rec := httptest.NewRecorder()
	g.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want identity", got)
	}
	if !strings.Contains(rec.Body.String(), "message_delta") {
		t.Fatalf("plain SSE body missing event")
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
