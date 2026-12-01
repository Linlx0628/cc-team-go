package admin

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/version"
)

// sensitiveKeyParts marks configuration field names whose values must never
// leave the process inside a diagnostics bundle.
var sensitiveKeyParts = []string{
	"password", "secret", "token", "apikey", "api_key", "authorization",
	"webhook", "credential", "cookie", "session", "providerkey", "memberkey",
	"barkdevicekey", "sendkey", "accesskey", "realkey", "devicekey",
}

// jxKeyPattern matches virtual/real keys embedded in free text (logs, paths).
var jxKeyPattern = regexp.MustCompile(`jx-[A-Za-z0-9_-]{6,}`)

// urlCredentialPattern masks userinfo and common credential query parameters in
// upstream URLs (the rest of the URL stays useful for support).
var (
	urlUserinfoPattern = regexp.MustCompile(`://[^/@\s]+@`)
	urlSecretPattern   = regexp.MustCompile(`(?i)([?&](?:api[_-]?key|token|key|secret|signature)=)[^&\s]+`)
)

func sanitizeURL(raw string) string {
	out := urlUserinfoPattern.ReplaceAllString(raw, "://***@")
	out = urlSecretPattern.ReplaceAllString(out, "${1}***")
	return maskString(out)
}

// maskKeyedMap keeps a map's structure but renames key-shaped entries so real
// member keys never appear in the bundle. map[string]any values are sanitized
// by the caller afterwards.
// jxKey reports whether a map key looks like a virtual key. Unlike the free
// text pattern it accepts short keys (e2e fixtures use jx-e2e).
func jxKey(k string) bool { return strings.HasPrefix(strings.ToLower(k), "jx-") }

func maskKeyedMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	i := 0
	for k, v := range in {
		if jxKey(k) {
			i++
			out["jx-***-"+strconv.Itoa(i)] = v
			continue
		}
		out[k] = v
	}
	return out
}

func sensitiveKey(name string) bool {
	lower := strings.ToLower(name)
	for _, part := range sensitiveKeyParts {
		if strings.Contains(lower, part) {
			return true
		}
	}
	return false
}

// maskString removes any key-looking token from a free-text field.
func maskString(s string) string { return jxKeyPattern.ReplaceAllString(s, "jx-***") }

// maskValue recursively redacts sensitive fields and key-shaped values.
func maskValue(key string, value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		i := 0
		for k, item := range v {
			name := k
			if jxKey(k) {
				i++
				name = "jx-***-" + strconv.Itoa(i)
			}
			if sensitiveKey(k) {
				out[name] = "***"
				continue
			}
			out[name] = maskValue(k, item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = maskValue(key, item)
		}
		return out
	case string:
		return maskString(v)
	default:
		return value
	}
}

// handleDiagnostics streams a redacted troubleshooting bundle as a zip. It is
// an on-demand operator action: no part of the request hot path calls it.
func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	bundle, err := s.BuildDiagnostics(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "diagnostics_failed", err.Error())
		return
	}
	filename := "cc-team-diagnostics-" + time.Now().Format("20060102-150405") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.Header().Set("Content-Length", fmt.Sprint(len(bundle)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(bundle)
	if s.audit != nil {
		s.auditCategory(r, "admin", "diagnostics.bundle", "diagnostics", "生成诊断包")
	}
}

// BuildDiagnostics builds the redacted support bundle in memory. It is shared
// by the HTTP endpoint and the CLI (-diagnostics) so both produce identical
// archives. Callers own the timeout.
func (s *Server) BuildDiagnostics(ctx context.Context) ([]byte, error) {
	files := map[string]any{}
	problems := []string{}
	addProblem := func(part string, err error) {
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", part, err))
		}
	}

	cfg := s.cfg.Current()
	meta := map[string]any{
		"generatedAt": time.Now().UTC().Format(time.RFC3339),
		"version":     version.String(),
		"goVersion":   runtime.Version(),
		"goos":        runtime.GOOS,
		"goarch":      runtime.GOARCH,
		"numCPU":      runtime.NumCPU(),
		"database":    cfg.Database.Driver,
		"stateDriver": cfg.State.Driver,
	}
	files["meta.json"] = meta

	// Configuration: drop the user key map (only a count is useful) and mask
	// every credential-shaped value.
	cfgRaw, err := json.Marshal(cfg)
	if err != nil {
		addProblem("config", err)
	} else {
		var cfgMap map[string]any
		if err := json.Unmarshal(cfgRaw, &cfgMap); err != nil {
			addProblem("config", err)
		} else {
			if users, ok := cfgMap["users"].(map[string]any); ok {
				cfgMap["users"] = map[string]any{"count": len(users)}
			}
			for _, key := range []string{"pointBudgets", "profilePointLimits"} {
				if m, ok := cfgMap[key].(map[string]any); ok {
					cfgMap[key] = maskKeyedMap(m)
				}
			}
			if profiles, ok := cfgMap["profiles"].(map[string]any); ok {
				for _, rawProfile := range profiles {
					pm, ok := rawProfile.(map[string]any)
					if !ok {
						continue
					}
					if us, ok := pm["users"].(map[string]any); ok {
						pm["userCount"] = len(us)
						pm["users"] = map[string]any{}
					}
					if upstream, ok := pm["upstream"].(string); ok {
						pm["upstream"] = sanitizeURL(upstream)
					}
				}
			}
			if pools, ok := cfgMap["quotaPools"].(map[string]any); ok {
				for _, rawPool := range pools {
					if pm, ok := rawPool.(map[string]any); ok {
						if us, ok := pm["users"].(map[string]any); ok {
							pm["userCount"] = len(us)
							pm["users"] = map[string]any{}
						}
					}
				}
			}
			files["config.json"] = maskValue("config", cfgMap)
		}
	}

	// Connectivity + migrations + lightweight table counts.
	checks := map[string]any{}
	start := time.Now()
	if err := s.db.PingContext(ctx); err != nil {
		checks["db"] = map[string]any{"ok": false, "error": err.Error()}
	} else {
		checks["db"] = map[string]any{"ok": true, "latencyMs": time.Since(start).Milliseconds()}
	}
	if s.st != nil {
		start = time.Now()
		if err := s.st.Ping(ctx); err != nil {
			checks["state"] = map[string]any{"ok": false, "driver": cfg.State.Driver, "error": err.Error()}
		} else {
			checks["state"] = map[string]any{"ok": true, "driver": cfg.State.Driver, "latencyMs": time.Since(start).Milliseconds()}
		}
	} else {
		checks["state"] = map[string]any{"ok": false, "error": "state store unavailable"}
	}
	if rows, err := s.db.QueryContext(ctx, s.d.Rebind(`SELECT version, applied_at FROM schema_migrations ORDER BY version`)); err != nil {
		addProblem("migrations", err)
	} else {
		defer rows.Close()
		type migration struct {
			Version   string `json:"version"`
			AppliedAt string `json:"appliedAt"`
		}
		var list []migration
		for rows.Next() {
			var m migration
			if err := rows.Scan(&m.Version, &m.AppliedAt); err == nil {
				list = append(list, m)
			}
		}
		checks["migrations"] = list
	}
	if counts, err := s.diagnosticsTableCounts(ctx); err != nil {
		addProblem("tableCounts", err)
	} else {
		checks["tableCounts"] = counts
	}
	files["checks.json"] = checks

	// Recent errors (redacted).
	if list, err := s.diagnosticsErrors(ctx, 100); err != nil {
		addProblem("errors", err)
	} else {
		files["errors.json"] = list
	}

	// Audit tail (detail/target redacted).
	if list, err := s.diagnosticsAudit(ctx, 50); err != nil {
		addProblem("audit", err)
	} else {
		files["audit.json"] = list
	}

	// Process/runtime snapshot.
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	metrics := map[string]any{
		"goroutines":     runtime.NumGoroutine(),
		"allocBytes":     mem.Alloc,
		"heapInuseBytes": mem.HeapInuse,
		"sysBytes":       mem.Sys,
		"gcCycles":       mem.NumGC,
		"dbStats":        s.db.Stats(),
	}
	if s.diag != nil {
		if raw, err := s.diag(); err != nil {
			addProblem("dataPlane", err)
		} else {
			var dp any
			if err := json.Unmarshal(raw, &dp); err != nil {
				addProblem("dataPlane", err)
			} else {
				metrics["dataPlane"] = dp
			}
		}
	}
	files["metrics.json"] = metrics
	files["problems.json"] = problems

	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	for name, payload := range files {
		f, err := zw.Create(name)
		if err != nil {
			addProblem(name, err)
			continue
		}
		enc := json.NewEncoder(f)
		enc.SetIndent("", "  ")
		if err := enc.Encode(payload); err != nil {
			addProblem(name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("build zip: %w", err)
	}
	return buf.Bytes(), nil
}

// diagnosticsTableCounts returns approximate row counts for the high-signal
// tables, capped by a short timeout so a huge table cannot block the bundle.
func (s *Server) diagnosticsTableCounts(ctx context.Context) (map[string]int64, error) {
	tables := []string{"users", "usage_daily", "usage_daily_model", "errors", "audit_log", "notifications", "code_review_runs", "usage_session"}
	out := map[string]int64{}
	for _, table := range tables {
		var count int64
		qctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		err := s.db.QueryRowContext(qctx, s.d.Rebind(`SELECT COUNT(*) FROM `+table)).Scan(&count)
		cancel()
		if err != nil {
			return out, fmt.Errorf("count %s: %w", table, err)
		}
		out[table] = count
	}
	return out, nil
}

type diagErrorRow struct {
	ID         int64  `json:"id"`
	Profile    string `json:"profile"`
	Time       string `json:"time"`
	UserName   string `json:"userName,omitempty"`
	UserKey    string `json:"userKey,omitempty"`
	StatusCode int    `json:"statusCode"`
	Error      string `json:"error"`
	Path       string `json:"path"`
	Model      string `json:"model"`
}

func (s *Server) diagnosticsErrors(ctx context.Context, limit int) ([]diagErrorRow, error) {
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		`SELECT id, profile, time, COALESCE(user_name,''), COALESCE(user_key,''), COALESCE(status_code,0), COALESCE(error,''), COALESCE(path,''), COALESCE(model,'')
		 FROM errors ORDER BY id DESC LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []diagErrorRow{}
	for rows.Next() {
		var row diagErrorRow
		if err := rows.Scan(&row.ID, &row.Profile, &row.Time, &row.UserName, &row.UserKey,
			&row.StatusCode, &row.Error, &row.Path, &row.Model); err != nil {
			return nil, err
		}
		row.UserKey = maskString(row.UserKey)
		row.Path = maskString(row.Path)
		row.Error = maskString(row.Error)
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *Server) diagnosticsAudit(ctx context.Context, limit int) ([]map[string]any, error) {
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		`SELECT id, time, actor, action, COALESCE(target,''), COALESCE(detail,''), COALESCE(ip,''), COALESCE(category,'')
		 FROM audit_log ORDER BY id DESC LIMIT ?`), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int64
		var at, actor, action, target, detail, ip, category string
		if err := rows.Scan(&id, &at, &actor, &action, &target, &detail, &ip, &category); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "time": at, "action": action,
			"target": maskString(target), "detail": maskString(detail),
			"ip": ip, "category": category,
		})
	}
	return out, rows.Err()
}
