package gateway

import (
	"net/http"
	"testing"
)

func TestIsEncodingRejectionRecognisesFastAPIBodyParseError(t *testing.T) {
	// BigModel's Anthropic endpoint (FastAPI) answers gzip request bodies with
	// this opaque 400. It names neither gzip nor JSON, so it must be matched
	// explicitly or the profile keeps compressing and every request fails.
	body := []byte(`{"detail":"There was an error parsing the body"}`)
	if !isEncodingRejection(http.StatusBadRequest, body) {
		t.Fatalf("FastAPI body-parse error not recognised as encoding rejection")
	}
}

func TestIsGzipSuspectStatus(t *testing.T) {
	for _, st := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity} {
		if !isGzipSuspectStatus(st) {
			t.Fatalf("status %d should be gzip-suspect", st)
		}
	}
	for _, st := range []int{http.StatusOK, http.StatusUnauthorized, http.StatusNotFound, http.StatusTooManyRequests, http.StatusInternalServerError} {
		if isGzipSuspectStatus(st) {
			t.Fatalf("status %d should not be gzip-suspect", st)
		}
	}
}
