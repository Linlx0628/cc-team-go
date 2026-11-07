package admin

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/db"
	"cc-team-go/internal/store"
)

// auditCategories are the accepted category filters for the audit log.
var auditCategories = map[string]bool{
	"auth":    true,
	"system":  true,
	"admin":   true,
	"checkin": true,
	"request": true,
}

type auditEntry struct {
	Actor    string
	Action   string
	Target   string
	Detail   string
	IP       string
	Category string
}

type auditor struct {
	db    *sql.DB
	d     *db.Dialect
	store *store.Store
}

// insert appends one audit row. Audit writes are best-effort: callers log and
// continue when the database is unavailable.
func (a *auditor) insert(ctx context.Context, e auditEntry) error {
	if strings.TrimSpace(e.Actor) == "" {
		e.Actor = "system"
	}
	if e.Category == "" {
		e.Category = "admin"
	}
	if a.store != nil {
		return a.store.InsertAudit(ctx, store.AuditEntry{
			Time:     time.Now().UTC().Format(time.RFC3339),
			Actor:    e.Actor,
			Action:   e.Action,
			Target:   e.Target,
			Detail:   e.Detail,
			IP:       e.IP,
			Category: e.Category,
		})
	}
	query := `INSERT INTO audit_log (time, actor, action, target, detail, ip, category)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	_, err := a.db.ExecContext(ctx, a.d.Rebind(query),
		time.Now().UTC().Format(time.RFC3339),
		e.Actor, e.Action, e.Target, e.Detail, e.IP, e.Category,
	)
	return err
}

// list returns audit rows filtered by actor/category together with the total
// row count matching the same filter.
func (a *auditor) list(ctx context.Context, actor, category string, limit, offset int) ([]map[string]any, int, error) {
	var conditions []string
	var args []any
	if actor != "" {
		conditions = append(conditions, "actor = ?")
		args = append(args, actor)
	}
	if category != "" {
		conditions = append(conditions, "category = ?")
		args = append(args, category)
	}
	where := ""
	if len(conditions) > 0 {
		where = " WHERE " + strings.Join(conditions, " AND ")
	}

	total := 0
	if err := a.db.QueryRowContext(ctx, a.d.Rebind(`SELECT COUNT(*) FROM audit_log`+where), args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	query := `SELECT id, time, actor, action, target, detail, ip, category FROM audit_log` +
		where + ` ORDER BY id DESC LIMIT ? OFFSET ?`
	rows, err := a.db.QueryContext(ctx, a.d.Rebind(query), append(args, limit, offset)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]map[string]any, 0, limit)
	for rows.Next() {
		var (
			id       int64
			at       string
			actorVal string
			action   string
			target   sql.NullString
			detail   sql.NullString
			ip       sql.NullString
			cat      string
		)
		if err := rows.Scan(&id, &at, &actorVal, &action, &target, &detail, &ip, &cat); err != nil {
			return nil, 0, err
		}
		out = append(out, map[string]any{
			"id":       id,
			"time":     at,
			"actor":    actorVal,
			"action":   action,
			"target":   target.String,
			"detail":   detail.String,
			"ip":       ip.String,
			"category": cat,
		})
	}
	return out, total, rows.Err()
}

// handleAuditLog serves GET /api/audit-log.
func (s *Server) handleAuditLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	actor := strings.TrimSpace(q.Get("actor"))
	category := strings.TrimSpace(q.Get("category"))
	if category != "" && !auditCategories[category] {
		writeError(w, http.StatusBadRequest, "invalid_category", "unknown audit category")
		return
	}
	limit := 100
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 500")
			return
		}
		limit = n
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "invalid_offset", "offset must be >= 0")
			return
		}
		offset = n
	}
	rows, total, err := s.audit.list(r.Context(), actor, category, limit, offset)
	if err != nil {
		s.log.Error("audit list failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to list audit log")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rows": rows, "total": total})
}
