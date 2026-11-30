package app

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccessLogSamplesByRate(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	old := accessSampleRand
	t.Cleanup(func() { accessSampleRand = old })

	accessSampleRand = func() float64 { return 0 } // always sample
	handler := accessLog(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
	}), log, 1)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/messages", nil))
	if !strings.Contains(buf.String(), "http_request") ||
		!strings.Contains(buf.String(), "status=201") ||
		!strings.Contains(buf.String(), "bytes=2") {
		t.Fatalf("unexpected log: %s", buf.String())
	}

	buf.Reset()
	accessSampleRand = func() float64 { return 0.9 } // above rate -> skip
	accessLog(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}), log, 0.5).
		ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/health", nil))
	if buf.Len() != 0 {
		t.Fatalf("expected no log, got %q", buf.String())
	}

	if accessLog(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), log, 0) == nil {
		t.Fatal("nil handler")
	}
}
