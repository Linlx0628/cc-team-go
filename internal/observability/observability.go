// Package observability provides access logging, request IDs and a small
// Prometheus-compatible metrics registry for the gateway and admin services.
package observability

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// requestIDKey is the context key for the request ID.
type requestIDKey struct{}

// RequestIDFromContext returns the request ID attached by RequestID.
func RequestIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(requestIDKey{}).(string)
	return v
}

// RequestID assigns (or honours) an X-Request-Id header and stores it on the
// request context and response header.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" || len(id) > 128 {
			var b [16]byte
			if _, err := rand.Read(b[:]); err == nil {
				id = hex.EncodeToString(b[:])
			} else {
				id = strconv.FormatInt(time.Now().UnixNano(), 36)
			}
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

// statusRecorder captures the response status and body size for logging.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
	done   bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.done {
		return
	}
	s.status = code
	s.done = true
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if !s.done {
		s.WriteHeader(http.StatusOK)
	}
	n, err := s.ResponseWriter.Write(p)
	s.bytes += int64(n)
	return n, err
}

// Flush implements http.Flusher so SSE responses through the middleware flush
// immediately.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// AccessLog is a small interface over slog to avoid importing slog in tests.
type AccessLog interface {
	Info(msg string, args ...any)
}

// Access records one structured log line per request.
func Access(log AccessLog, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		log.Info("http_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"bytes", rec.bytes,
			"ms", time.Since(start).Milliseconds(),
			"ip", clientIP(r),
			"request_id", RequestIDFromContext(r.Context()),
			"user_agent", r.UserAgent(),
		)
	})
}

func clientIP(r *http.Request) string {
	if r.RemoteAddr == "" {
		return ""
	}
	host := r.RemoteAddr
	for i := len(host) - 1; i >= 0; i-- {
		if host[i] == ':' && i > 0 && host[i-1] != ']' {
			host = host[:i]
			break
		}
	}
	return host
}

// Metrics is a lightweight counter/gauge registry that renders Prometheus text
// exposition. Labels are pre-flattened by callers ("method","path" pairs) to
// keep the implementation allocation-free on the hot path.
type Metrics struct {
	requests  atomic.Int64
	errors    atomic.Int64
	inFlight  atomic.Int64
	upstream  atomic.Int64
	latencyMS atomic.Int64
	reqBytes  atomic.Int64
	respBytes atomic.Int64
}

// IncRequest counts an inbound request.
func (m *Metrics) IncRequest() { m.requests.Add(1) }

// IncError counts a 5xx/failed request.
func (m *Metrics) IncError() { m.errors.Add(1) }

// IncUpstream counts an upstream dispatch.
func (m *Metrics) IncUpstream() { m.upstream.Add(1) }

// AddLatency accumulates request latency for averaging.
func (m *Metrics) AddLatency(d time.Duration) { m.latencyMS.Add(d.Milliseconds()) }

// AddResponseBytes accumulates response body bytes (post-compression).
func (m *Metrics) AddResponseBytes(n int64) { m.respBytes.Add(n) }

// AddRequestBytes accumulates request body bytes.
func (m *Metrics) AddRequestBytes(n int64) { m.reqBytes.Add(n) }

// InFlight tracks currently active proxy requests.
func (m *Metrics) InFlight() *atomic.Int64 { return &m.inFlight }

// Middleware counts requests and errors and tracks latency around next.
func (m *Metrics) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		m.requests.Add(1)
		m.inFlight.Add(1)
		if r.ContentLength > 0 {
			m.reqBytes.Add(r.ContentLength)
		}
		defer func() {
			m.inFlight.Add(-1)
			m.AddLatency(time.Since(start))
			m.respBytes.Add(rec.bytes)
			if rec.status >= 500 {
				m.errors.Add(1)
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// TextHandler renders the registry as Prometheus text exposition.
func (m *Metrics) TextHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	write := func(name, help, value string) {
		_, _ = w.Write([]byte("# HELP " + name + " " + help + "\n# TYPE " + name + " gauge\n" + name + " " + value + "\n"))
	}
	write("cc_team_http_requests_total", "Total inbound HTTP requests.", strconv.FormatInt(m.requests.Load(), 10))
	write("cc_team_http_errors_total", "Total HTTP responses with status >= 500.", strconv.FormatInt(m.errors.Load(), 10))
	write("cc_team_http_in_flight", "Currently active HTTP requests.", strconv.FormatInt(m.inFlight.Load(), 10))
	write("cc_team_upstream_requests_total", "Total upstream dispatches.", strconv.FormatInt(m.upstream.Load(), 10))
	write("cc_team_http_latency_ms_total", "Accumulated request latency in milliseconds.", strconv.FormatInt(m.latencyMS.Load(), 10))
	write("cc_team_http_request_bytes_total", "Accumulated inbound request body bytes.", strconv.FormatInt(m.reqBytes.Load(), 10))
	write("cc_team_http_response_bytes_total", "Accumulated outbound response body bytes (after gzip).", strconv.FormatInt(m.respBytes.Load(), 10))
}
