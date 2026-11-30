package admin

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"cc-team-go/internal/httpzip"
)

// reservedStaticPaths are owned by the platform bootstrap. The catch-all must
// never answer them from the SPA.
var reservedStaticPaths = map[string]bool{
	"/health":  true,
	"/readyz":  true,
	"/metrics": true,
}

// isAPIPath reports whether a path belongs to the JSON API or proxy surface
// and must never fall back to index.html.
func isAPIPath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/") ||
		p == "/v1" || strings.HasPrefix(p, "/v1/")
}

var hashedAssetNameRe = regexp.MustCompile(`(?i)[0-9a-f]{8,}`)

// resolveWebDir picks the SPA build directory. Explicit options win, then the
// CC_WEB_DIR environment variable, then conventional build locations.
func resolveWebDir(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if v := strings.TrimSpace(os.Getenv("CC_WEB_DIR")); v != "" {
		return v
	}
	for _, dir := range []string{"web", "../cc-team-vue/dist", "dist", "../web", "/usr/share/cc-team/web", "/var/lib/cc-team/web"} {
		if fi, err := os.Stat(filepath.Join(dir, "index.html")); err == nil && !fi.IsDir() {
			return dir
		}
	}
	return ""
}

// newStaticDirHandler serves a SPA build from a directory on disk. A missing
// directory degrades to the not-built response instead of crashing the role.
func newStaticDirHandler(dir string, logger *slog.Logger) http.Handler {
	if dir == "" {
		return &staticHandler{log: logger}
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		if logger != nil {
			logger.Warn("admin: web directory not found, SPA assets will not be served", "dir", dir)
		}
		return &staticHandler{log: logger}
	}
	return newStaticFSHandler(os.DirFS(dir), logger)
}

// newStaticFSHandler serves a SPA build from an embedded filesystem.
func newStaticFSHandler(fsys fs.FS, logger *slog.Logger) http.Handler {
	h := &staticHandler{fsys: fsys, log: logger}
	raw, err := fs.ReadFile(fsys, "index.html")
	if err != nil {
		if logger != nil {
			logger.Warn("admin: SPA index.html not found in web assets", "err", err)
		}
		h.fsys = nil
		return h
	}
	h.index = raw
	sum := sha256.Sum256(raw)
	h.etag = `"` + hex.EncodeToString(sum[:8]) + `"`
	return h
}

type staticHandler struct {
	fsys  fs.FS
	index []byte
	etag  string
	log   *slog.Logger
	gz    sync.Map // asset name -> gzip bytes (computed once per process)
}

func (h *staticHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
	default:
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}

	p := r.URL.Path
	notBuilt := h.fsys == nil || h.index == nil
	if notBuilt && (isAPIPath(p) || reservedStaticPaths[p]) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	if notBuilt {
		writeError(w, http.StatusServiceUnavailable, "spa_unavailable", "SPA assets are not built")
		return
	}

	name := strings.TrimPrefix(path.Clean("/"+p), "/")
	if name != "" && name != "." {
		if raw, err := fs.ReadFile(h.fsys, name); err == nil {
			h.serveFile(w, r, name, raw)
			return
		}
	}
	if isAPIPath(p) || reservedStaticPaths[p] {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	h.serveIndex(w, r)
}

func (h *staticHandler) serveFile(w http.ResponseWriter, r *http.Request, name string, raw []byte) {
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	if hashedAssetName(name) {
		w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	if ifNoneMatch(r, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		w.WriteHeader(http.StatusOK)
		return
	}
	if httpzip.Accepts(r) && httpzip.Compressible(contentType) {
		if enc := h.gzipped(name, raw); enc != nil {
			w.Header().Set("Content-Encoding", "gzip")
			httpzip.AddVary(w.Header(), "Accept-Encoding")
			w.Header().Set("Content-Length", strconv.Itoa(len(enc)))
			_, _ = w.Write(enc)
			return
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	_, _ = w.Write(raw)
}

// gzipped returns a process-lifetime cached gzip encoding for a build asset.
func (h *staticHandler) gzipped(name string, raw []byte) []byte {
	if v, ok := h.gz.Load(name); ok {
		return v.([]byte)
	}
	enc, ok := httpzip.Bytes(raw)
	if !ok {
		return nil
	}
	actual, _ := h.gz.LoadOrStore(name, enc)
	return actual.([]byte)
}

func ifNoneMatch(r *http.Request, etag string) bool {
	match := strings.TrimSpace(r.Header.Get("If-None-Match"))
	if match == "" {
		return false
	}
	for _, part := range strings.Split(match, ",") {
		part = strings.TrimSpace(part)
		if part == etag || part == "W/"+etag || strings.TrimPrefix(part, "W/") == etag {
			return true
		}
	}
	return false
}

func (h *staticHandler) serveIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", h.etag)
	if ifNoneMatch(r, h.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(h.index)))
		w.WriteHeader(http.StatusOK)
		return
	}
	if httpzip.Accepts(r) {
		if enc := h.gzipped("index.html", h.index); enc != nil {
			w.Header().Set("Content-Encoding", "gzip")
			httpzip.AddVary(w.Header(), "Accept-Encoding")
			w.Header().Set("Content-Length", strconv.Itoa(len(enc)))
			_, _ = w.Write(enc)
			return
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(h.index)))
	_, _ = w.Write(h.index)
}

// hashedAssetName reports whether a build asset can be cached immutably:
// everything under /assets/ plus content-hashed file names.
func hashedAssetName(name string) bool {
	if strings.HasPrefix(name, "assets/") {
		return true
	}
	base := path.Base(name)
	stem := strings.TrimSuffix(base, path.Ext(base))
	return hashedAssetNameRe.MatchString(stem)
}
