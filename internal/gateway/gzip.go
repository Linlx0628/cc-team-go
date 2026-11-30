package gateway

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"regexp"
	"sync"
	"time"
)

const (
	// upstreamGzipMinBytes mirrors the legacy gProxy.upstreamGzipMinBytes.
	upstreamGzipMinBytes = 4096
	// upstreamGzipDisableTTL is how long a profile stays on plaintext after
	// the upstream rejected a gzip request body (legacy: 6h sticky disable).
	upstreamGzipDisableTTL = 6 * time.Hour
)

// encodingRejectionRe recognises an upstream complaining about the request
// Content-Encoding instead of the JSON payload.
var encodingRejectionRe = regexp.MustCompile(`(?i)content-encoding|gzip|gunzip|decompress|invalid[_ ]?json|malformed|error parsing the body|parsing the body|failed to parse|parse the request body|parse input body|无法解析|编码|解压`)

// compressProbeBody gzips the small probe payload unconditionally (the size
// gate in gzipRequestBody would skip it).
func compressProbeBody(body []byte) []byte {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return body
	}
	if _, err := zw.Write(body); err != nil {
		return body
	}
	_ = zw.Close()
	return buf.Bytes()
}

// Pooled encoder state keeps per-request allocations to the compressed result
// only. Claude Code replays the whole conversation every turn (hundreds of KB
// to several MB), so allocating an ~800KB scratch buffer per request created
// avoidable GC pressure at high concurrency.
var (
	reqGzipBufPool = sync.Pool{New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 64<<10))
	}}
	reqGzipWriterPool = sync.Pool{New: func() any {
		w, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
		return w
	}}
)

// gzipRequestBody compresses a request body when it is large enough and the
// result is actually smaller.
func gzipRequestBody(body []byte) ([]byte, bool) {
	if len(body) < upstreamGzipMinBytes {
		return body, false
	}
	buf := reqGzipBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	zw := reqGzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(buf)
	_, werr := zw.Write(body)
	cerr := zw.Close()
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	// Keep pooled buffers bounded: a one-off multi-MB body must not pin memory.
	if buf.Cap() <= 1<<20 {
		reqGzipBufPool.Put(buf)
	}
	reqGzipWriterPool.Put(zw)
	if werr != nil || cerr != nil || len(out) >= len(body) {
		return body, false
	}
	return out, true
}

// isGzipSuspectStatus reports statuses where a compressed request body may be
// the cause of the rejection. Used as a last-resort fallback: some upstreams
// (FastAPI relays such as BigModel) answer 400 with an opaque message like
// {"detail":"There was an error parsing the body"} that names neither gzip nor
// JSON, so pattern matching alone is not enough.
func isGzipSuspectStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// isEncodingRejection reports whether an upstream error status looks like a
// rejected request Content-Encoding.
func isEncodingRejection(status int, body []byte) bool {
	switch status {
	case 400, 415, 422:
	default:
		return false
	}
	return encodingRejectionRe.Match(body)
}
