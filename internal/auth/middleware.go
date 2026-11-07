package auth

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// ctxKey is the private context key type for the authenticated session.
type ctxKey struct{}

// SessionFromContext returns the session attached by Middleware.
func SessionFromContext(ctx context.Context) *Session {
	s, _ := ctx.Value(ctxKey{}).(*Session)
	return s
}

// Middleware authenticates administrator requests. When no password is
// configured it injects a synthetic session and marks CSRF enforcement off,
// matching the legacy "empty password means open dashboard" behaviour.
func (m *Manager) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.AuthDisabled() {
			w.Header().Set("X-CC-Auth-Disabled", "1")
			s := &Session{Username: "admin"}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s)))
			return
		}
		s, err := m.SessionFromRequest(r)
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKey{}, s)))
	})
}

// RequireCSRF enforces a per-session CSRF token on unsafe methods. It accepts
// the token in the x-csrf-token header, the _csrf form field, or via the
// double-submit cookie used by the legacy dashboard.
func (m *Manager) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if m.AuthDisabled() {
			next.ServeHTTP(w, r)
			return
		}
		s := SessionFromContext(r.Context())
		if s == nil || s.CSRF == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
			return
		}
		token := r.Header.Get("X-CSRF-Token")
		if token == "" {
			token = r.Header.Get("X-CSRFToken")
		}
		if token == "" {
			_ = r.ParseForm()
			token = r.Form.Get("_csrf")
		}
		if token == "" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "missing csrf token"})
			return
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(s.CSRF)) != 1 {
			// Legacy double-submit: a client may echo the tm_csrf cookie value in
			// the header/form instead of the per-session secret.
			cookieOK := false
			if c, err := r.Cookie(CSRFCookie); err == nil && c.Value != "" {
				cookieOK = subtle.ConstantTimeCompare([]byte(token), []byte(c.Value)) == 1
			}
			if !cookieOK {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "invalid csrf token"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// loginAttempt struct is shared with the Manager's in-memory limiter.

const (
	maxLoginAttempts = 5
	loginWindow      = 15 * time.Minute
)

// LoginHandler implements POST /api/login using the legacy request/response
// shape (JSON {password} in, {ok:true} or {error,...} out).
func (m *Manager) LoginHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		ip := ClientIP(r, m.cfg.Current().Server.TrustProxyHeaders)
		wait, ok := m.loginAllowed(ip)
		if !ok {
			secs := int(wait.Seconds())
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":      "Too many login attempts. Please try again later.",
				"retryAfter": secs,
			})
			return
		}

		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil && err.Error() != "EOF" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
			return
		}

		if !m.AuthDisabled() && !m.VerifyPassword(body.Password) {
			remaining := m.recordFailure(ip)
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"error":             "wrong password",
				"attemptsRemaining": remaining,
			})
			return
		}

		m.recordSuccess(ip)
		s, err := m.Create(r.Context(), ip, r.UserAgent())
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to create session"})
			return
		}
		cfg := m.cfg.Current()
		SetCookies(w, r, s, cfg)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "username": s.Username})
	}
}

// LogoutHandler implements POST /api/logout: it revokes the session and clears
// cookies. It is intentionally idempotent.
func (m *Manager) LogoutHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		if c, err := r.Cookie(TokenCookie); err == nil && c.Value != "" {
			_ = m.Revoke(r.Context(), c.Value)
		}
		ClearCookies(w)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (m *Manager) loginAllowed(ip string) (time.Duration, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.loginState[ip]
	if a == nil || a.resetAt.Before(m.now()) {
		return 0, true
	}
	if a.count < maxLoginAttempts {
		return 0, true
	}
	return a.resetAt.Sub(m.now()), false
}

func (m *Manager) recordFailure(ip string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	a := m.loginState[ip]
	if a == nil || a.resetAt.Before(now) {
		a = &loginAttempt{resetAt: now.Add(loginWindow)}
		m.loginState[ip] = a
	}
	a.count++
	if a.count >= maxLoginAttempts {
		return 0
	}
	return maxLoginAttempts - a.count
}

func (m *Manager) recordSuccess(ip string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.loginState, ip)
}

// CleanupLogins drops expired rate-limit entries; call periodically.
func (m *Manager) CleanupLogins() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for ip, a := range m.loginState {
		if a.resetAt.Before(now) {
			delete(m.loginState, ip)
		}
	}
}

// ClientIP resolves the caller address, honouring X-Forwarded-For only when the
// deployment trusts proxy headers.
func ClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first := strings.TrimSpace(strings.Split(xff, ",")[0])
			if ip := net.ParseIP(first); ip != nil {
				return ip.String()
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ExtractVirtualKey returns the virtual key presented by a proxy client.
// Legacy precedence: Authorization Bearer first, then x-api-key, then ?key=.
func ExtractVirtualKey(r *http.Request) string {
	if h := r.Header.Get("Authorization"); h != "" {
		const prefix = "Bearer "
		if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
			return strings.TrimSpace(h[len(prefix):])
		}
	}
	if k := strings.TrimSpace(r.Header.Get("x-api-key")); k != "" {
		return k
	}
	return strings.TrimSpace(r.URL.Query().Get("key"))
}

// Member is an authenticated member identity (virtual key holder).
type Member struct {
	Key      string
	Name     string
	Super    bool
	Disabled bool
	Expires  string
}

// AuthenticateMember validates a virtual key against the global users map.
// Keys are the full jx-* values; profile-level assignments reference them.
func AuthenticateMember(cfg *config.Config, key string) (*Member, bool) {
	if key == "" {
		return nil, false
	}
	u, ok := cfg.Users[key]
	if !ok || u == nil {
		return nil, false
	}
	if u.Disabled {
		return &Member{Key: key, Name: u.Username, Super: u.SuperUser, Disabled: true}, false
	}
	expires := ""
	if u.ExpiresAt != nil {
		expires = strings.TrimSpace(*u.ExpiresAt)
	}
	if expires != "" {
		if at, err := time.Parse(time.RFC3339, expires); err == nil && at.Before(time.Now()) {
			return nil, false
		}
	}
	return &Member{Key: key, Name: u.Username, Super: u.SuperUser, Expires: expires}, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// TrustProxyFromConfig reports whether X-Forwarded-* headers may be trusted.
func TrustProxyFromConfig(cfg *config.Config) bool { return cfg != nil && cfg.Server.TrustProxyHeaders }
