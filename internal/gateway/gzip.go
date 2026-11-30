package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"regexp"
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
var encodingRejectionRe = regexp.MustCompile(`(?i)content-encoding|gzip|gunzip|decompress|invalid[_ ]?json|malformed|error parsing the body|parsing the body|无法解析|编码|解压`)

func (g *Gateway) gzipDisabled(profile string) bool {
	raw, ok := g.deps.State.Get(context.Background(), stKey("gzip", profile))
	return ok && raw == "no"
}

func (g *Gateway) markGzipDisabled(profile string) {
	g.deps.State.Set(context.Background(), stKey("gzip", profile), "no", upstreamGzipDisableTTL)
}

// gzipRequestBody compresses a request body when it is large enough and the
// result is actually smaller.
func gzipRequestBody(body []byte) ([]byte, bool) {
	if len(body) < upstreamGzipMinBytes {
		return body, false
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return body, false
	}
	if _, err := zw.Write(body); err != nil {
		return body, false
	}
	if err := zw.Close(); err != nil {
		return body, false
	}
	if buf.Len() >= len(body) {
		return body, false
	}
	return buf.Bytes(), true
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
