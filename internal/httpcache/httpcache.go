// Package httpcache adds content-derived weak ETags and 304 revalidation to
// idempotent JSON GET endpoints. Admin dashboards poll the same large payloads
// every 30s; answering unchanged snapshots with 304 removes nearly all of that
// egress.
package httpcache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"cc-team-go/internal/httpzip"
)

// maxBuffer is the largest body that is held for hashing. Larger payloads
// (exports, file downloads) stream through untouched.
const maxBuffer = 2 << 20

// Middleware wraps JSON GET handlers with weak ETags.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path == "" {
			next.ServeHTTP(w, r)
			return
		}
		bw := &bufferedWriter{ResponseWriter: w, header: make(http.Header)}
		next.ServeHTTP(bw, r)
		if bw.passthrough {
			return
		}
		if bw.status == 0 {
			bw.status = http.StatusOK
		}
		ct := bw.header.Get("Content-Type")
		if bw.status != http.StatusOK || bw.header.Get("Content-Encoding") != "" ||
			bw.header.Get("Set-Cookie") != "" || !httpzip.Compressible(ct) {
			bw.commit()
			return
		}
		sum := sha256.Sum256(etagPayload(ct, bw.buf.Bytes()))
		etag := `W/"` + hex.EncodeToString(sum[:16]) + `"`
		bw.header.Set("ETag", etag)
		bw.header.Set("Cache-Control", "no-cache")
		bw.header.Add("Vary", "Accept-Encoding")
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			copyHeader(w.Header(), bw.header)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		bw.commit()
	})
}

type bufferedWriter struct {
	http.ResponseWriter
	status      int
	header      http.Header
	buf         bytes.Buffer
	passthrough bool
}

func (b *bufferedWriter) Header() http.Header { return b.header }
func (b *bufferedWriter) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}
func (b *bufferedWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	if b.passthrough {
		return b.ResponseWriter.Write(p)
	}
	if b.buf.Len()+len(p) > maxBuffer {
		b.commitHeaderOnly()
		b.passthrough = true
		if b.buf.Len() > 0 {
			_, _ = b.ResponseWriter.Write(b.buf.Bytes())
			b.buf.Reset()
		}
		return b.ResponseWriter.Write(p)
	}
	return b.buf.Write(p)
}
func (b *bufferedWriter) Flush() {
	if !b.passthrough {
		b.commitHeaderOnly()
		b.passthrough = true
		if b.buf.Len() > 0 {
			_, _ = b.ResponseWriter.Write(b.buf.Bytes())
			b.buf.Reset()
		}
	}
	if f, ok := b.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (b *bufferedWriter) Unwrap() http.ResponseWriter { return b.ResponseWriter }

func (b *bufferedWriter) commitHeaderOnly() {
	copyHeader(b.ResponseWriter.Header(), b.header)
	b.ResponseWriter.WriteHeader(b.status)
}

func (b *bufferedWriter) commit() {
	b.commitHeaderOnly()
	if b.buf.Len() > 0 {
		_, _ = b.ResponseWriter.Write(b.buf.Bytes())
	}
}

// volatileKeys are server timestamps that change on every response and must
// not invalidate an otherwise unchanged snapshot.
var volatileKeys = []string{"generatedAt", "generated_at", "serverTime", "server_time"}

func etagPayload(contentType string, body []byte) []byte {
	if !strings.Contains(contentType, "json") {
		return body
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		return body
	}
	changed := false
	for _, k := range volatileKeys {
		if _, ok := doc[k]; ok {
			delete(doc, k)
			changed = true
		}
	}
	if !changed {
		return body
	}
	normalized, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return normalized
}

func copyHeader(dst, src http.Header) {
	for k, vv := range src {
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func etagMatches(ifNoneMatch, etag string) bool {
	for _, part := range strings.Split(ifNoneMatch, ",") {
		part = strings.TrimSpace(part)
		if part == "*" || part == etag || strings.TrimPrefix(part, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}
