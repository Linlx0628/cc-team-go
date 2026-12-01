package admin

import (
	"net/http"
	"strings"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
	"cc-team-go/internal/setup"
)

// registerSetupRoutes mounts the four public installer endpoints. They are the
// curl|sh / irm|iex targets printed on the SPA setup page, so they intentionally
// stay outside the admin session middleware.
func (s *Server) registerSetupRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/claude-setup/{key}", s.handleSetupScript(setupClaude, false))
	mux.Handle("GET /api/claude-setup-win/{key}", s.handleSetupScript(setupClaude, true))
	mux.Handle("GET /api/codex-setup/{key}", s.handleSetupScript(setupCodex, false))
	mux.Handle("GET /api/codex-setup-win/{key}", s.handleSetupScript(setupCodex, true))
}

type setupKind int

const (
	setupClaude setupKind = iota
	setupCodex
)

// handleSetupScript renders one member's installer. Invalid or unassigned keys
// get a 404 with a shell comment body, matching the legacy endpoints (never a
// JSON error, since the body is piped to a shell).
func (s *Server) handleSetupScript(kind setupKind, windows bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := s.cfg.Current()
		key := strings.TrimSpace(r.PathValue("key"))
		member, ok := auth.AuthenticateMember(cfg, key)
		if !ok {
			writeSetupReject(w, "无效的虚拟 Key")
			return
		}
		host := requestHost(r)
		proto := requestScheme(r)
		var script string
		switch kind {
		case setupClaude:
			hints := setup.AnthropicHints(cfg, *member, pointsMemberForKey(cfg, member.Key))
			if len(hints.Profiles) == 0 {
				writeSetupReject(w, "无效的虚拟 Key 或该 Key 未分配到任意方案")
				return
			}
			if windows {
				script = setup.BuildClaudeScriptWin(key, host, member.Name, proto, hints.BasePath)
			} else {
				script = setup.BuildClaudeScript(key, host, member.Name, proto, hints.BasePath)
			}
		case setupCodex:
			catalog := setup.BuildCodexCatalog(cfg, *member)
			if len(catalog.Entries) == 0 {
				writeSetupReject(w, "无效的虚拟 Key 或该 Key 未分配到 Responses(Codex) 方案")
				return
			}
			if windows {
				script = setup.BuildCodexScriptWinWithCatalog(key, host, member.Name, proto, "", catalog.JSON, catalog.DefaultModel)
			} else {
				script = setup.BuildCodexScriptWithCatalog(key, host, member.Name, proto, "", catalog.JSON, catalog.DefaultModel)
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte(script))
	}
}

// pointsMemberForKey reports whether the member is billed through a points
// budget (enabled). Mirrors policy.Engine.PointsMode so the setup hints use the
// same "points billing" gate as the gateway's group-suffix exemption.
func pointsMemberForKey(cfg *config.Config, key string) bool {
	if cfg == nil || key == "" {
		return false
	}
	budget := cfg.PointBudgets[key]
	return budget != nil && budget.Enabled
}

func writeSetupReject(w http.ResponseWriter, reason string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("# " + reason + "\n"))
}

// requestHost resolves the externally visible host, honouring the reverse
// proxy headers the legacy server trusted.
func requestHost(r *http.Request) string {
	if host := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); host != "" {
		if i := strings.IndexByte(host, ','); i >= 0 {
			host = strings.TrimSpace(host[:i])
		}
		return host
	}
	return r.Host
}

// requestScheme mirrors auth.isSecureRequest: TLS or X-Forwarded-Proto wins.
func requestScheme(r *http.Request) string {
	if proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); proto != "" {
		if i := strings.IndexByte(proto, ','); i >= 0 {
			proto = strings.TrimSpace(proto[:i])
		}
		return strings.ToLower(proto)
	}
	if r.TLS != nil {
		return "https"
	}
	return "http"
}
