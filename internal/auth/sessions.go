// Package auth implements the single-administrator authentication model:
// scrypt password verification, database-backed revocable sessions, per-session
// CSRF secrets and virtual-key member authentication.
package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
)

// Cookie names kept identical to the legacy implementation so an operator can
// migrate without re-learning the deployment.
const (
	TokenCookie = "tm_token"
	CSRFCookie  = "tm_csrf"
)

// ErrUnauthorized is returned when no valid session exists.
var ErrUnauthorized = errors.New("unauthorized")

// Session is one administrator login session.
type Session struct {
	Token      string
	CSRF       string
	Username   string
	IP         string
	UserAgent  string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}

// Manager owns sessions and password verification. It reads the admin
// credentials from the shared config snapshot so credential changes apply
// without restarting the process.
type Manager struct {
	db  *sql.DB
	d   *db.Dialect
	cfg *config.Manager
	now func() time.Time
	ttl time.Duration

	mu         sync.Mutex
	loginState map[string]*loginAttempt
}

type loginAttempt struct {
	count   int
	resetAt time.Time
}

// NewManager creates an auth manager backed by the admin_sessions table.
func NewManager(sqlDB *sql.DB, dialect *db.Dialect, cfg *config.Manager) *Manager {
	return &Manager{
		db:         sqlDB,
		d:          dialect,
		cfg:        cfg,
		now:        time.Now,
		ttl:        24 * time.Hour,
		loginState: map[string]*loginAttempt{},
	}
}

// SetClock overrides the clock (tests).
func (m *Manager) SetClock(now func() time.Time) { m.now = now }

// AuthDisabled reports whether no administrator password is configured. In that
// mode the legacy server allowed anonymous access; we keep that behaviour so a
// fresh deployment can be opened before credentials are set.
func (m *Manager) AuthDisabled() bool {
	c := m.cfg.Current()
	return strings.TrimSpace(c.Admin.PasswordHash) == "" && strings.TrimSpace(c.DashboardPassword) == ""
}

// VerifyPassword checks a plaintext password against the configured hash, the
// legacy plaintext field, or the legacy scrypt token hash.
func (m *Manager) VerifyPassword(password string) bool {
	c := m.cfg.Current()
	if hash := strings.TrimSpace(c.Admin.PasswordHash); hash != "" {
		return VerifyPassword(hash, password)
	}
	if legacy := c.DashboardPassword; legacy != "" {
		return ConstantTimeEqual(legacy, password)
	}
	return false
}

// Bootstrap migrates a legacy plaintext dashboard password into a scrypt hash
// in the config snapshot and persists it when a config file is configured.
func (m *Manager) Bootstrap(ctx context.Context) error {
	c := m.cfg.Current()
	if strings.TrimSpace(c.Admin.PasswordHash) != "" || strings.TrimSpace(c.DashboardPassword) == "" {
		return nil
	}
	hash, err := HashPassword(c.DashboardPassword)
	if err != nil {
		return fmt.Errorf("hash legacy admin password: %w", err)
	}
	return m.cfg.Update(ctx, func(next *config.Config) error {
		next.Admin.PasswordHash = hash
		next.Admin.Username = firstNonEmpty(next.Admin.Username, "admin")
		next.DashboardPassword = ""
		return nil
	})
}

// Create issues a new session. The caller sets the cookies.
func (m *Manager) Create(ctx context.Context, ip, userAgent string) (*Session, error) {
	token, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	csrf, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	now := m.now().UTC()
	ttl := m.sessionTTL()
	s := &Session{
		Token:      token,
		CSRF:       csrf,
		Username:   firstNonEmpty(m.cfg.Current().Admin.Username, "admin"),
		IP:         ip,
		UserAgent:  userAgent,
		CreatedAt:  now,
		LastSeenAt: now,
		ExpiresAt:  now.Add(ttl),
	}
	_, err = m.db.ExecContext(ctx, m.d.Rebind(
		`INSERT INTO admin_sessions (token, username, csrf_secret, ip, user_agent, created_at, last_seen_at, expires_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL)`),
		s.Token, s.Username, s.CSRF, s.IP, s.UserAgent,
		s.CreatedAt.Format(time.RFC3339), s.LastSeenAt.Format(time.RFC3339), s.ExpiresAt.Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}
	return s, nil
}

// Get loads a valid session by token. Expired or revoked sessions return
// ErrUnauthorized.
func (m *Manager) Get(ctx context.Context, token string) (*Session, error) {
	if token == "" {
		return nil, ErrUnauthorized
	}
	row := m.db.QueryRowContext(ctx, m.d.Rebind(
		`SELECT token, username, csrf_secret, COALESCE(ip,''), COALESCE(user_agent,''), created_at, last_seen_at, expires_at
		 FROM admin_sessions WHERE token = ? AND revoked_at IS NULL`), token)
	var s Session
	var created, lastSeen, expires string
	if err := row.Scan(&s.Token, &s.Username, &s.CSRF, &s.IP, &s.UserAgent, &created, &lastSeen, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	s.CreatedAt, _ = time.Parse(time.RFC3339, created)
	s.LastSeenAt, _ = time.Parse(time.RFC3339, lastSeen)
	s.ExpiresAt, _ = time.Parse(time.RFC3339, expires)
	now := m.now().UTC()
	if s.ExpiresAt.Before(now) {
		return nil, ErrUnauthorized
	}
	// Throttle last_seen writes to once per minute per session.
	if now.Sub(s.LastSeenAt) > time.Minute {
		_, _ = m.db.ExecContext(ctx, m.d.Rebind(`UPDATE admin_sessions SET last_seen_at = ? WHERE token = ?`),
			now.Format(time.RFC3339), s.Token)
		s.LastSeenAt = now
	}
	return &s, nil
}

// Revoke marks a session revoked.
func (m *Manager) Revoke(ctx context.Context, token string) error {
	_, err := m.db.ExecContext(ctx, m.d.Rebind(
		`UPDATE admin_sessions SET revoked_at = ? WHERE token = ? AND revoked_at IS NULL`),
		m.now().UTC().Format(time.RFC3339), token)
	return err
}

// RevokeAll revokes every active session (used after a password change).
func (m *Manager) RevokeAll(ctx context.Context) error {
	_, err := m.db.ExecContext(ctx, m.d.Rebind(
		`UPDATE admin_sessions SET revoked_at = ? WHERE revoked_at IS NULL`),
		m.now().UTC().Format(time.RFC3339))
	return err
}

// SessionFromRequest returns the session carried by the request cookie.
func (m *Manager) SessionFromRequest(r *http.Request) (*Session, error) {
	c, err := r.Cookie(TokenCookie)
	if err != nil || c.Value == "" {
		return nil, ErrUnauthorized
	}
	return m.Get(r.Context(), c.Value)
}

func (m *Manager) sessionTTL() time.Duration {
	if h := m.cfg.Current().Admin.SessionTTLHours; h > 0 {
		m.ttl = time.Duration(h) * time.Hour
	}
	return m.ttl
}

// SetCookies writes the auth and CSRF cookies.
func SetCookies(w http.ResponseWriter, r *http.Request, s *Session, cfg *config.Config) {
	secure := cookieSecure(r, cfg)
	maxAge := int(time.Until(s.ExpiresAt).Seconds())
	if maxAge <= 0 {
		maxAge = 86400
	}
	http.SetCookie(w, &http.Cookie{
		Name: TokenCookie, Value: s.Token, Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: secure, MaxAge: maxAge,
	})
	http.SetCookie(w, &http.Cookie{
		Name: CSRFCookie, Value: s.CSRF, Path: "/",
		SameSite: http.SameSiteStrictMode, Secure: secure, MaxAge: maxAge,
	})
}

// ClearCookies expires both cookies.
func ClearCookies(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: TokenCookie, Value: "", Path: "/", HttpOnly: true, MaxAge: -1})
	http.SetCookie(w, &http.Cookie{Name: CSRFCookie, Value: "", Path: "/", MaxAge: -1})
}

func cookieSecure(r *http.Request, cfg *config.Config) bool {
	switch strings.ToLower(cfg.Admin.CookieSecure) {
	case "always":
		return true
	case "never":
		return false
	}
	if r.TLS != nil {
		return true
	}
	if cfg.Server.TrustProxyHeaders && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		return true
	}
	return false
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
