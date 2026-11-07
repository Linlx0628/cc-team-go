package admin

// wave4_helpers.go holds the small, shared building blocks used by the wave4
// control-plane endpoints: dialect-portable UPSERT SQL, a configuration+SQLite
// backup helper, the lazily-built upstream-quota service and a few JSON /
// profile lookup utilities.
//
// Nothing here mutates existing admin.go helpers on purpose: wave4 is delivered
// as new files so the patch against admin.Register stays a single line.
// See staging/admin-wave4/NOTES.md.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/upstreamquota"
)

// ---------------------------------------------------------------------------
// dialect helpers
// ---------------------------------------------------------------------------

// isMySQL reports whether the active database is MySQL/MariaDB.
func (s *Server) isMySQL() bool { return s.d != nil && s.d.Name() == "mysql" }

// excl returns the dialect-specific "excluded row" reference for a column, used
// in INSERT ... ON CONFLICT / ON DUPLICATE KEY UPDATE statements.
func (s *Server) excl(col string) string {
	if s.isMySQL() {
		return "VALUES(" + col + ")"
	}
	return "excluded." + col
}

// placeholders renders "?,?,?" for n columns.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// upsertSQL builds a single-row UPSERT that works on all three dialects:
//
//	sqlite/postgres: INSERT ... ON CONFLICT (pk) DO UPDATE SET ...
//	mysql:          INSERT ... ON DUPLICATE KEY UPDATE ...
//
// cols contains every inserted column (in order), pk the conflict target and
// updates one assignment per column that should change on conflict. Callers
// write updates with the dialect reference obtained from s.excl().
func (s *Server) upsertSQL(table string, cols, pk, updates []string) string {
	q := "INSERT INTO " + table + " (" + strings.Join(cols, ", ") +
		") VALUES (" + placeholders(len(cols)) + ")"
	if s.isMySQL() {
		return s.d.Rebind(q + "\nON DUPLICATE KEY UPDATE " + strings.Join(updates, ", "))
	}
	return s.d.Rebind(q + "\nON CONFLICT (" + strings.Join(pk, ", ") +
		") DO UPDATE SET " + strings.Join(updates, ", "))
}

// execCount executes a dialect-rebound statement and returns the affected rows.
func (s *Server) execCount(ctx context.Context, q string, args ...any) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.d.Rebind(q), args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---------------------------------------------------------------------------
// backup helper
// ---------------------------------------------------------------------------

// backupState copies config.json and (for SQLite) the database into
// <config dir>/backups/<stamp>-<reason>-{config.json,data.db}. It mirrors the
// legacy backupFileSync/backupDatabaseSync pair so destructive endpoints keep
// their "backup first" contract. Non-SQLite drivers are reported as skipped:
// database dumps there are the operator's responsibility (pg_dump/mysqldump),
// as documented in staging/admin-wave4/NOTES.md.
//
// When the configuration is memory-only (Manager created with an empty path,
// as in unit tests) the whole backup is skipped and a note is returned.
func (s *Server) backupState(ctx context.Context, reason string) (map[string]any, error) {
	info := map[string]any{}
	cfgPath := ""
	if s.cfg != nil {
		cfgPath = s.cfg.Path()
	}
	if cfgPath == "" {
		info["skipped"] = "配置为内存模式（无落盘路径），跳过备份"
		return info, nil
	}

	dir := filepath.Join(filepath.Dir(cfgPath), "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建备份目录失败: %w", err)
	}
	stamp := s.now().UTC().Format("20060102-150405.000")
	stamp = strings.NewReplacer(":", "-", ".", "-").Replace(stamp)
	prefix := stamp + "-" + reason

	raw, err := json.MarshalIndent(s.cfg.Current(), "", "  ")
	if err != nil {
		return nil, fmt.Errorf("序列化配置失败: %w", err)
	}
	files := make([]string, 0, 2)
	configBackup := filepath.Join(dir, prefix+"-config.json")
	if err := os.WriteFile(configBackup, raw, 0o600); err != nil {
		return nil, fmt.Errorf("备份配置失败: %w", err)
	}
	files = append(files, configBackup)

	if s.d != nil && s.d.Name() == "sqlite" {
		dbBackup := filepath.Join(dir, prefix+"-data.db")
		// VACUUM INTO needs a string literal; the path never comes from a user.
		quoted := strings.ReplaceAll(dbBackup, "'", "''")
		if _, err := s.db.ExecContext(ctx, "VACUUM INTO '"+quoted+"'"); err != nil {
			return nil, fmt.Errorf("备份数据库失败: %w", err)
		}
		files = append(files, dbBackup)
	} else {
		info["databaseSkipped"] = "非 sqlite 驱动：请使用 pg_dump/mysqldump 备份数据库"
	}

	info["dir"] = dir
	info["files"] = files
	info["reason"] = reason
	return info, nil
}

// ---------------------------------------------------------------------------
// JSON / audit helpers
// ---------------------------------------------------------------------------

// jsonDetail renders v as a compact JSON string for audit details, truncated so
// a single row stays readable.
func jsonDetail(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(raw) > 400 {
		return string(raw[:400]) + "…"
	}
	return string(raw)
}

// sha256Hex is the fingerprint helper used by the data-import idempotency key.
func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// writeNotImplemented answers 501 for endpoints whose behaviour depended on
// process-local state that has no place in the multi-instance Go server.
func (s *Server) writeNotImplemented(w http.ResponseWriter, r *http.Request, detail string) {
	s.auditEvent(r, "wave4.not_implemented", r.URL.Path, detail)
	writeError(w, http.StatusNotImplemented, "not_implemented",
		"该功能尚未迁移到 Go 版本："+detail)
}

// ---------------------------------------------------------------------------
// upstream quota service
// ---------------------------------------------------------------------------

var (
	upstreamSvcMu sync.Mutex
	upstreamSvc   *upstreamquota.Service
)

// upstreamService lazily builds the shared upstream-quota service. The service
// caches remotely fetched balance snapshots; one instance per process is enough
// because the cache lives behind Redis/HTTP in later waves.
func (s *Server) upstreamService() *upstreamquota.Service {
	upstreamSvcMu.Lock()
	defer upstreamSvcMu.Unlock()
	if upstreamSvc == nil {
		timeout := 10 * time.Second
		if ms := s.cfg.Current().UpstreamQuota.TimeoutMS; ms > 0 {
			timeout = time.Duration(ms) * time.Millisecond
		}
		upstreamSvc = upstreamquota.New(upstreamquota.Deps{
			HTTPClient: &http.Client{Timeout: timeout},
			Config:     func() *config.Config { return s.cfg.Current() },
			Logger:     s.log,
		})
		upstreamSvc.SetClock(func() time.Time { return s.now() })
	}
	return upstreamSvc
}

// writeUpstreamError maps upstreamquota sentinel errors onto HTTP responses.
func (s *Server) writeUpstreamError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, upstreamquota.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "上游额度平台不存在")
	case errors.Is(err, upstreamquota.ErrNotImplemented):
		writeError(w, http.StatusNotImplemented, "not_implemented", err.Error())
	default:
		s.writeAPIError(w, r, err)
	}
}

// updateUpstreamQuota mutates and persists the upstreamQuota configuration and
// re-runs provider validation inside the same Manager.Update transaction.
func (s *Server) updateUpstreamQuota(ctx context.Context, mutate func(uq *config.UpstreamQuotaConfig) error) error {
	return s.cfg.Update(ctx, func(c *config.Config) error {
		if err := mutate(&c.UpstreamQuota); err != nil {
			return err
		}
		return upstreamquota.Validate(c.UpstreamQuota)
	})
}

// ---------------------------------------------------------------------------
// profile helpers
// ---------------------------------------------------------------------------

// findProfile resolves a profile by suffix or display name. It returns the map
// key (suffix) and the profile; when nothing matches both are zero values.
func findProfile(cfg *config.Config, key string) (string, *config.Profile) {
	if cfg == nil {
		return "", nil
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", nil
	}
	if p, ok := cfg.ProfileBySuffix(normalizeSuffix(key)); ok && p != nil {
		return p.Suffix, p
	}
	for suffix, p := range cfg.Profiles {
		if p == nil {
			continue
		}
		if strings.EqualFold(p.Name, key) || strings.EqualFold(suffix, key) || strings.EqualFold(p.Suffix, key) {
			return suffix, p
		}
	}
	return "", nil
}

// firstProfileKey returns the first usable (non-empty, non-disabled) virtual
// key of a profile; used by the lightweight connectivity test.
func firstProfileKey(p *config.Profile) string {
	if p == nil {
		return ""
	}
	keys := sortedKeys(p.Users)
	for _, k := range keys {
		u := p.Users[k]
		if u == nil || u.Disabled {
			continue
		}
		if strings.TrimSpace(u.Key) != "" {
			return strings.TrimSpace(u.Key)
		}
	}
	return ""
}

// availableSuffixes returns the normalised suffixes of all configured profiles.
func availableSuffixes(cfg *config.Config) map[string]bool {
	out := map[string]bool{}
	if cfg == nil {
		return out
	}
	for key, p := range cfg.Profiles {
		if p == nil {
			continue
		}
		out[normalizeSuffix(key)] = true
		if p.Suffix != "" {
			out[normalizeSuffix(p.Suffix)] = true
		}
	}
	return out
}
