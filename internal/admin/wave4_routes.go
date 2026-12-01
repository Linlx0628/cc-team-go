package admin

// wave4_routes.go wires the wave4 control-plane endpoints into the admin mux.
//
// Integration contract: admin.go's Register must call
//
//	s.registerDataRoutes(mux)
//
// immediately before the final `mux.Handle("/", s.static)` line. Keeping the
// whole wave4 surface behind one helper keeps the patch against the committed
// admin.go to a single added line (see staging/admin-wave4/NOTES.md).

import "net/http"

// registerDataRoutes mounts every wave4 route. Authentication follows the
// existing split: reads use adminRead (session only), writes use adminWrite
// (session + CSRF).
func (s *Server) registerDataRoutes(mux *http.ServeMux) {
	// ---- upstream quota (旧 server.mjs:5153-5320) ----
	mux.Handle("GET /api/upstream-quota", s.adminRead(s.handleUpstreamQuotaSnapshot))
	mux.Handle("GET /api/upstream-quota/config", s.adminRead(s.handleUpstreamQuotaConfig))
	mux.Handle("POST /api/upstream-quota/save", s.adminWrite(s.handleUpstreamQuotaSave))
	mux.Handle("POST /api/upstream-quota/refresh", s.adminWrite(s.handleUpstreamQuotaRefresh))
	// 浏览器授权的回调走根路径（?state=），由 app 的 Wrap 转给 TryConsoleLoginCallback；
	// 这三个是管理员发起/轮询/清除会话的受保护端点。
	mux.Handle("POST /api/upstream-quota/console-login/start", s.adminWrite(s.handleConsoleLoginStart))
	mux.Handle("POST /api/upstream-quota/console-login/poll", s.adminWrite(s.handleConsoleLoginPoll))
	mux.Handle("POST /api/upstream-quota/console-login/clear", s.adminWrite(s.handleConsoleLoginClear))

	// ---- data management (旧 server.mjs:5345-5430) ----
	mux.Handle("POST /api/data-import/preview", s.adminWrite(s.handleDataImportPreview))
	mux.Handle("POST /api/data-import/apply", s.adminWrite(s.handleDataImportApply))
	mux.Handle("POST /api/data-clear", s.adminWrite(s.handleDataClear))
	mux.Handle("GET /api/data-export", s.adminRead(s.handleDataExport))

	// ---- stats cleanup (旧 server.mjs:8377-8450) ----
	mux.Handle("GET /api/stats-cleanup/list", s.adminRead(s.handleStatsCleanupList))
	mux.Handle("POST /api/stats-user/delete", s.adminWrite(s.handleStatsUserDelete))
	mux.Handle("POST /api/stats-model/delete", s.adminWrite(s.handleStatsModelDelete))

	// ---- operator actions (旧 server.mjs:7068-7140 / :6785) ----
	mux.Handle("POST /api/clear-errors", s.adminWrite(s.handleClearErrors))
	mux.Handle("POST /api/sticky/clear", s.adminWrite(s.handleStickyClear))
	mux.Handle("POST /api/rate-limit/clear", s.adminWrite(s.handleRateLimitClear))
	mux.Handle("POST /api/rate-limit/override", s.adminWrite(s.handleRateLimitOverride))
	mux.Handle("POST /api/circuit-breaker-reset", s.adminWrite(s.handleCircuitBreakerReset))
	mux.Handle("POST /api/image-bridge/cache/clear", s.adminWrite(s.handleImageBridgeCacheClear))

	// ---- misc: point usage + profile connectivity test ----
	mux.Handle("GET /api/point-usage", s.adminRead(s.handlePointUsage))
	mux.Handle("POST /api/profile/test", s.adminWrite(s.handleProfileTest))
}
