// Package httpgzip compresses control-plane responses on the fly for clients
// that advertise gzip. The data plane (/v1/*) is intentionally never wrapped:
// SSE and WebSocket upgrades must stay uncompressed and unbuffered.
package httpgzip

import (
	"compress/gzip"
	"mime"
	"net/http"
	"strings"
	"sync"

	"cc-team-go/internal/httpzip"
)

var pool = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// Middleware wraps next and gzips compressible responses.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r) || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		httpzip.AddVary(w.Header(), "Accept-Encoding")
		cw := &compressWriter{ResponseWriter: w}
		defer cw.close()
		next.ServeHTTP(cw, r)
	})
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		if strings.TrimSpace(strings.SplitN(part, ";", 2)[0]) == "gzip" {
			return true
		}
	}
	return false
}

func compressible(ct string) bool {
	if ct == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	switch mt {
	case "application/json", "application/javascript", "application/xml",
		"application/xhtml+xml", "image/svg+xml", "application/manifest+json":
		return true
	}
	return false
}

type compressWriter struct {
	http.ResponseWriter
	gz       *gzip.Writer
	status   int
	decided  bool
	compress bool
}

func (c *compressWriter) WriteHeader(code int) {
	if c.decided {
		return
	}
	c.decided = true
	c.status = code
	if code == http.StatusNoContent || code == http.StatusNotModified || code < 200 {
		c.ResponseWriter.WriteHeader(code)
		return
	}
	ct := c.Header().Get("Content-Type")
	if c.Header().Get("Content-Encoding") != "" || !compressible(ct) {
		c.ResponseWriter.WriteHeader(code)
		return
	}
	c.compress = true
	c.Header().Del("Content-Length")
	c.Header().Set("Content-Encoding", "gzip")
	c.ResponseWriter.WriteHeader(code)
}

func (c *compressWriter) Write(p []byte) (int, error) {
	if !c.decided {
		if c.Header().Get("Content-Type") == "" {
			c.Header().Set("Content-Type", http.DetectContentType(p))
		}
		c.WriteHeader(http.StatusOK)
	}
	if !c.compress {
		return c.ResponseWriter.Write(p)
	}
	if c.gz == nil {
		c.gz = pool.Get().(*gzip.Writer)
		c.gz.Reset(c.ResponseWriter)
	}
	return c.gz.Write(p)
}

func (c *compressWriter) Flush() {
	if c.gz != nil {
		_ = c.gz.Flush()
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (c *compressWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *compressWriter) close() {
	if c.gz != nil {
		_ = c.gz.Close()
		pool.Put(c.gz)
		c.gz = nil
	}
}
