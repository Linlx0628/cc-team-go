package admin

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestStaticAssetsGzipAndImmutable(t *testing.T) {
	raw := strings.Repeat("console.log('x');\n", 200)
	fsys := fstest.MapFS{
		"index.html":           &fstest.MapFile{Data: []byte("<html>" + strings.Repeat("<div>ok</div>", 200) + "</html>")},
		"assets/app-abc123.js": &fstest.MapFile{Data: []byte(raw)},
	}
	h := newStaticFSHandler(fsys, nil)

	req := httptest.NewRequest(http.MethodGet, "/assets/app-abc123.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("Content-Encoding = %q", ce)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("Cache-Control = %q", cc)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	got, _ := io.ReadAll(zr)
	if string(got) != raw {
		t.Fatalf("decoded asset mismatch")
	}

	// Conditional request with the returned ETag must be a 304.
	req2 := httptest.NewRequest(http.MethodGet, "/assets/app-abc123.js", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	req2.Header.Set("If-None-Match", rec.Header().Get("ETag"))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", rec2.Code)
	}

	// index.html is never cached immutably but must still gzip.
	req3 := httptest.NewRequest(http.MethodGet, "/", nil)
	req3.Header.Set("Accept-Encoding", "gzip")
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != 200 || rec3.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("index gzip failed: %d %q", rec3.Code, rec3.Header().Get("Content-Encoding"))
	}
}
