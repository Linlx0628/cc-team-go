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
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/biztime"
	"cc-team-go/internal/blob"
	"cc-team-go/internal/budget"
	"cc-team-go/internal/concurrency"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/gateway"
	"cc-team-go/internal/notifier"
	"cc-team-go/internal/report"
	"cc-team-go/internal/review"
	"cc-team-go/internal/state"
	"cc-team-go/internal/store"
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
	// Store provides quota daily ops, points grants, quota requests and the
	// audit log helpers. When nil a store bound to DB/Dialect is created.
	Store *store.Store
	// Notifier sends the settings-page test notification. When nil a notifier
	// reading the live configuration is created.
	Notifier *notifier.Notifier
	// Now overrides the clock (tests); defaults to biztime.Now.
	Now func() time.Time
	// Blob optionally stores generated artifacts (export reports) in object
	// storage instead of the local export directory. Nil keeps local files.
	Blob blob.Store
	// Concurrency 提供秒级并发内存环（null 时 /api/concurrency 秒级桶不可用）。
	Concurrency *concurrency.Tracker
	// Logger receives operational logs (audit failures, static issues).
	Logger *slog.Logger
	// StaticDir is the SPA build directory served for browser routes. When
	// empty CC_WEB_DIR and the conventional ./web and ../cc-team-vue/dist
	// locations are probed.
	StaticDir string
	// StaticFS overrides StaticDir with an embedded filesystem.
	StaticFS fs.FS
	// Review is the code-review service. When nil the code-review endpoints
	// answer 503 code_review_unavailable instead of crashing the admin server.
	Review *review.Service
	// Runtime exposes live per-profile state (in-flight requests, breaker).
	// When nil the profile summaries report static zero values.
	Runtime RuntimeStatus
	// State is the shared cross-request KV store (same instance the gateway
	// uses). It backs the operator rate-limit override endpoint; when nil that
	// endpoint answers 503 and everything else keeps working.
	State state.Store
	// Diagnostics returns a JSON snapshot of the data plane for the support
	// bundle. Nil omits the data-plane section. Called only on demand.
	Diagnostics func() ([]byte, error)
	// Budget evaluates monthly budgets/anomalies and persists alert history.
	// Nil makes the budget endpoints answer 503.
	Budget *budget.Manager
	// Reports sends scheduled weekly/monthly digests.
	Reports *report.Manager
	// Gateway exposes live routing health for the smart routing page.
	Gateway *gateway.Gateway
}

// RuntimeStatus is the data-plane's live status surface consumed by the admin
// 方案中心. Implemented by gateway.Gateway; kept as an interface so the control
// plane never imports the data-plane package.
type RuntimeStatus interface {
	ProfileRuntime(suffix string) (inflight int, breakerState string, cooldownSeconds int)
}

// Server is the control-plane HTTP handler set.
type Server struct {
	cfg      *config.Manager
	db       *sql.DB
	d        *db.Dialect
	auth     *auth.Manager
	log      *slog.Logger
	audit    *auditor
	static   http.Handler
	store    *store.Store
	notifier *notifier.Notifier
	now      func() time.Time
	concur   *concurrency.Tracker
	review   *reviewRoutes
	titles   *sessionTitles
	blob     blob.Store
	runtime  RuntimeStatus
	st       state.Store
	diag     func() ([]byte, error)
	budget   *budget.Manager
	reports  *report.Manager
	gw       *gateway.Gateway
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
		concur:  opts.Concurrency,
		cfg:     opts.Config,
		db:      opts.DB,
		d:       opts.Dialect,
		auth:    opts.Auth,
		log:     logger,
		st:      opts.State,
		diag:    opts.Diagnostics,
		budget:  opts.Budget,
		reports: opts.Reports,
		gw:      opts.Gateway,
	}
	s.store = opts.Store
	if s.store == nil {
		s.store = store.New(opts.DB, opts.Dialect)
	}
	s.notifier = opts.Notifier
	if s.notifier == nil {
		s.notifier = notifier.New(func() config.NotifierConfig { return s.cfg.Current().Notifier }, nil, logger)
	}
	s.now = opts.Now
	if s.now == nil {
		s.now = biztime.Now
	}
	s.audit = &auditor{db: opts.DB, d: opts.Dialect, store: s.store}
	s.review = newReviewRoutes(s, opts.Review)
	s.titles = newSessionTitles(logger)
	s.blob = opts.Blob
	s.runtime = opts.Runtime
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
	mux.Handle("GET /api/stats", s.adminRead(s.handleStats))
	s.registerSetupRoutes(mux)
	mux.Handle("GET /api/profile/export", s.adminRead(s.handleProfileExport))
	mux.Handle("GET /api/audit-log", s.adminRead(s.handleAuditLog))
	mux.Handle("GET /api/diagnostics", s.adminRead(s.handleDiagnostics))
	mux.Handle("GET /api/review/quality", s.adminRead(s.handleReviewQuality))
	mux.Handle("GET /api/cost-attribution", s.adminRead(s.handleCostAttribution))
	mux.Handle("GET /api/cache-insights", s.adminRead(s.handleCacheInsights))
	mux.HandleFunc("GET /api/review/gate", s.handleReviewGate)
	s.registerBudgetRoutes(mux)
	s.registerReportRoutes(mux)
	s.registerSmartRoutes(mux)
	s.registerMigrationRoutes(mux)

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

	// Wave 3: quota pools, points, scheduling, notifications and quota
	// requests. Reads are authenticated; writes also require CSRF.
	mux.Handle("GET /api/quota-pools", s.adminRead(s.handleQuotaPools))
	mux.Handle("GET /api/point-budgets", s.adminRead(s.handlePointBudgets))
	mux.Handle("GET /api/point-grants", s.adminRead(s.handlePointGrants))
	mux.Handle("GET /api/schedule", s.adminRead(s.handleScheduleGet))
	mux.Handle("GET /api/notifier", s.adminRead(s.handleNotifierGet))
	mux.Handle("GET /api/quota-requests", s.adminRead(s.handleQuotaRequests))

	mux.Handle("POST /api/quota-pool/save", s.adminWrite(s.handleQuotaPoolSave))
	mux.Handle("POST /api/quota-pool/create", s.adminWrite(s.handleQuotaPoolCreate))
	mux.Handle("POST /api/quota-pool/delete", s.adminWrite(s.handleQuotaPoolDelete))
	mux.Handle("POST /api/quota/daily-op", s.adminWrite(s.handleQuotaDailyOp))
	mux.Handle("POST /api/point-budget/save", s.adminWrite(s.handlePointBudgetSave))
	mux.Handle("POST /api/point-budget/bulk", s.adminWrite(s.handlePointBudgetBulk))
	mux.Handle("POST /api/point-budget/settings", s.adminWrite(s.handlePointBudgetSettings))
	mux.Handle("POST /api/profile-point-limits/save", s.adminWrite(s.handleProfilePointLimitsSave))
	mux.Handle("POST /api/point-budget/grant", s.adminWrite(s.handlePointBudgetGrant))
	mux.Handle("POST /api/point-budget/grant/revoke", s.adminWrite(s.handlePointBudgetGrantRevoke))
	mux.Handle("POST /api/point-budget/reset", s.adminWrite(s.handlePointBudgetReset))
	mux.Handle("POST /api/schedule/groups", s.adminWrite(s.handleScheduleGroupsSet))
	mux.Handle("POST /api/schedule/groups-delete", s.adminWrite(s.handleScheduleGroupDelete))
	mux.Handle("POST /api/schedule/groups-rename", s.adminWrite(s.handleScheduleGroupRename))
	mux.Handle("POST /api/schedule/rules", s.adminWrite(s.handleScheduleRulesSet))
	mux.Handle("POST /api/schedule/override", s.adminWrite(s.handleScheduleOverrideSet))
	mux.Handle("POST /api/notifier/save", s.adminWrite(s.handleNotifierSave))
	mux.Handle("POST /api/notifier/test", s.adminWrite(s.handleNotifierTest))
	mux.Handle("POST /api/quota-request/update", s.adminWrite(s.handleQuotaRequestUpdate))
	mux.Handle("POST /api/quota-request/grant", s.adminWrite(s.handleQuotaRequestGrant))

	// Code review: admin + member endpoints (503 when Service is nil).
	s.review.register(mux)

	// Browser routes: SPA files and history fallback.
	s.RegisterProduction(mux)
	s.RegisterPlanAnalysis(mux)
	s.RegisterExport(mux)
	s.registerDataRoutes(mux)
	s.RegisterMisc(mux)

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
	s.auditCategory(r, "admin", action, target, detail)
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
