package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
)

// Options wires the control-plane server to its dependencies. All fields
// except Logger/StaticDir/StaticFS are required.
type Options struct {
	// Config is the live configuration manager. All writes go through
	// Config.Update so validation, persistence and listeners are honoured.
	Config *config.Manager
	// DB is the shared SQL connection pool (audit_log and sessions).
	DB *sql.DB
	// Dialect adapts SQL placeholders for the configured database.
	Dialect *db.Dialect
	// Auth provides session middleware, login/logout handlers and CSRF.
	Auth *auth.Manager
	// Logger receives operational logs (audit failures, static issues).
	Logger *slog.Logger
	// StaticDir is the SPA build directory served for browser routes. When
	// empty CC_WEB_DIR and the conventional ./web and ../cc-team-vue/dist
	// locations are probed.
	StaticDir string
	// StaticFS overrides StaticDir with an embedded filesystem.
	StaticFS fs.FS
}

// Server is the control-plane HTTP handler set.
type Server struct {
	cfg    *config.Manager
	db     *sql.DB
	d      *db.Dialect
	auth   *auth.Manager
	log    *slog.Logger
	audit  *auditor
	static http.Handler
}

// New validates the options and builds the control-plane server.
func New(opts Options) (*Server, error) {
	switch {
	case opts.Config == nil:
		return nil, errors.New("admin: Options.Config is required")
	case opts.DB == nil:
		return nil, errors.New("admin: Options.DB is required")
	case opts.Dialect == nil:
		return nil, errors.New("admin: Options.Dialect is required")
	case opts.Auth == nil:
		return nil, errors.New("admin: Options.Auth is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{
		cfg:   opts.Config,
		db:    opts.DB,
		d:     opts.Dialect,
		auth:  opts.Auth,
		log:   logger,
		audit: &auditor{db: opts.DB, d: opts.Dialect},
	}
	if opts.StaticFS != nil {
		s.static = newStaticFSHandler(opts.StaticFS, logger)
	} else {
		s.static = newStaticDirHandler(resolveWebDir(opts.StaticDir), logger)
	}
	return s, nil
}

// Handler returns the standalone control-plane handler, including the SPA
// catch-all. Tests and single-process deployments use this directly.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	s.Register(mux)
	return mux
}

// Register mounts the control-plane routes on mux. GET /health is owned by the
// platform bootstrap and is deliberately not registered here; the SPA
// catch-all ignores platform-reserved paths so a mounted mux never shadows
// /health, /readyz or /metrics.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/login", s.auth.LoginHandler())
	mux.HandleFunc("POST /api/logout", s.auth.LogoutHandler())
	mux.HandleFunc("GET /api/session", s.handleSession)

	// Reads: authenticated; safe methods do not require CSRF.
	mux.Handle("GET /api/settings", s.adminRead(s.handleSettingsGet))
	mux.Handle("GET /api/profile/export", s.adminRead(s.handleProfileExport))
	mux.Handle("GET /api/audit-log", s.adminRead(s.handleAuditLog))

	// Writes: authenticated + CSRF.
	mux.Handle("POST /api/settings", s.adminWrite(s.handleSettingsSave))
	mux.Handle("POST /api/settings-save", s.adminWrite(s.handleSettingsSave))
	mux.Handle("POST /api/restrict-group-suffix", s.adminWrite(s.handleRestrictGroupSuffix))
	mux.Handle("POST /api/profile/save", s.adminWrite(s.handleProfileSave))
	mux.Handle("POST /api/profile/delete", s.adminWrite(s.handleProfileDelete))
	mux.Handle("POST /api/profile/rename", s.adminWrite(s.handleProfileRename))
	mux.Handle("POST /api/profile/clone", s.adminWrite(s.handleProfileClone))
	mux.Handle("POST /api/profile/default", s.adminWrite(s.handleProfileDefault))
	mux.Handle("POST /api/profile/switch", s.adminWrite(s.handleProfileSwitch))
	mux.Handle("POST /api/profile/default-group", s.adminWrite(s.handleProfileDefaultGroup))
	mux.Handle("POST /api/profile/export", s.adminWrite(s.handleProfileExport))
	mux.Handle("POST /api/profile/import", s.adminWrite(s.handleProfileImport))
	mux.Handle("POST /api/global-user/save", s.adminWrite(s.handleGlobalUserSave))
	mux.Handle("POST /api/global-user/delete", s.adminWrite(s.handleGlobalUserDelete))

	// Browser routes: SPA files and history fallback.
	mux.Handle("/", s.static)
}

func (s *Server) adminRead(h http.HandlerFunc) http.Handler {
	return s.auth.Middleware(h)
}

func (s *Server) adminWrite(h http.HandlerFunc) http.Handler {
	return s.auth.Middleware(s.auth.RequireCSRF(h))
}

// handleSession reports the current login state for the SPA guard.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	disabled := s.auth.AuthDisabled()
	authenticated := disabled
	username := ""
	if disabled {
		username = adminUsername(s.cfg.Current())
	} else if session, err := s.auth.SessionFromRequest(r); err == nil && session != nil {
		authenticated = true
		username = session.Username
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": authenticated,
		"username":      username,
		"authDisabled":  disabled,
	})
}

// apiError is an error with an HTTP status and a stable machine code.
type apiError struct {
	status  int
	code    string
	message string
}

func (e *apiError) Error() string { return e.message }

func apiErrorf(status int, code, format string, args ...any) *apiError {
	return &apiError{status: status, code: code, message: fmt.Sprintf(format, args...)}
}

// writeAPIError converts err into the shared JSON error envelope. Unexpected
// errors are logged and returned as 500 without leaking internals.
func (s *Server) writeAPIError(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	if errors.As(err, &ae) {
		writeError(w, ae.status, ae.code, ae.message)
		return
	}
	if strings.Contains(err.Error(), "persist config") {
		s.log.Error("persist config failed", "path", r.URL.Path, "err", err)
		writeError(w, http.StatusInternalServerError, "persist_failed", "failed to persist configuration")
		return
	}
	s.log.Error("admin request failed", "path", r.URL.Path, "err", err)
	writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
}

func (s *Server) actor(r *http.Request) string {
	if session := auth.SessionFromContext(r.Context()); session != nil && session.Username != "" {
		return session.Username
	}
	return "admin"
}

// auditEvent records an administrative action. Audit failures never fail the
// request they describe; they are logged and dropped.
func (s *Server) auditEvent(r *http.Request, action, target, detail string) {
	entry := auditEntry{
		Actor:    s.actor(r),
		Action:   action,
		Target:   target,
		Detail:   detail,
		IP:       auth.ClientIP(r, s.cfg.Current().Server.TrustProxyHeaders),
		Category: "admin",
	}
	if err := s.audit.insert(r.Context(), entry); err != nil {
		s.log.Warn("audit insert failed", "action", action, "err", err)
	}
}

// writeJSON writes a JSON response body.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes the shared JSON error envelope {"error","code"}.
func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": message, "code": code})
}

// readJSON decodes a JSON request body with a size cap. It writes the error
// response itself and reports false when decoding fails.
func readJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid_request", "request body is required")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return false
	}
	return true
}

// readBody reads a request body with a size cap.
func readBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// adminUsername returns the configured administrator username (legacy default
// "admin").
func adminUsername(cfg *config.Config) string {
	if cfg != nil && strings.TrimSpace(cfg.Admin.Username) != "" {
		return strings.TrimSpace(cfg.Admin.Username)
	}
	return "admin"
}

// hasPassword reports whether either credential form is configured.
func hasPassword(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return strings.TrimSpace(cfg.Admin.PasswordHash) != "" || strings.TrimSpace(cfg.DashboardPassword) != ""
}

// toMap decodes any value into a JSON object map (empty map on failure).
func toMap(v any) map[string]any {
	m, ok := toAny(v).(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return m
}

// toAny decodes any value into its generic JSON representation.
func toAny(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// cloneMap deep-copies a JSON object map.
func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

// mergeMaps deep-merges patch into base and returns a new map.
func mergeMaps(base, patch map[string]any) map[string]any {
	out := cloneMap(base)
	for k, v := range patch {
		patchMap, patchIsMap := v.(map[string]any)
		baseMap, baseIsMap := out[k].(map[string]any)
		if patchIsMap && baseIsMap {
			out[k] = mergeMaps(baseMap, patchMap)
			continue
		}
		out[k] = v
	}
	return out
}

// unmarshalInto re-encodes v as JSON and decodes it into dst.
func unmarshalInto(v any, dst any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}
