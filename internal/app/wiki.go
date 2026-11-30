package app

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// resolveWikiDir finds the docsify user manual shipped with the distribution.
// CC_WIKI_DIR wins, then the repo/wiki conventions used by local builds.
func resolveWikiDir() string {
	if v := strings.TrimSpace(os.Getenv("CC_WIKI_DIR")); v != "" {
		return v
	}
	for _, dir := range []string{"wiki", "../wiki", "docs/wiki"} {
		if fi, err := os.Stat(filepath.Join(dir, "index.html")); err == nil && !fi.IsDir() {
			return dir
		}
	}
	return ""
}

// newWikiHandler serves the docsify bundle. API/proxy paths never reach here
// because the caller only routes /wiki/* to this handler.
func newWikiHandler(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		rel := strings.TrimPrefix(r.URL.Path, "/wiki/")
		if rel == "" {
			rel = "index.html"
		}
		if strings.HasSuffix(rel, ".md") || strings.HasSuffix(rel, ".html") {
			w.Header().Set("Cache-Control", "no-cache")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + rel
		files.ServeHTTP(w, r2)
	})
}
