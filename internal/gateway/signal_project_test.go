package gateway

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractProjectSignal(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/messages", nil)
	r.Header.Set("X-CC-Project", "  charging-pile  ")
	if got := extractProjectSignal(r); got != "charging-pile" {
		t.Fatalf("project = %q", got)
	}
	long := strings.Repeat("项", 200)
	r.Header.Set("X-CC-Project", long)
	if got := extractProjectSignal(r); len([]rune(got)) != 120 {
		t.Fatalf("truncated project length = %d", len([]rune(got)))
	}
	empty := httptest.NewRequest("POST", "/v1/messages", nil)
	if got := extractProjectSignal(empty); got != "" {
		t.Fatalf("empty project = %q", got)
	}
}
