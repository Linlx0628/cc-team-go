package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"cc-team-go/internal/store"
)

// quotaRequestStatuses are the accepted member request states.
var quotaRequestStatuses = map[string]bool{"pending": true, "handled": true, "rejected": true}

// quotaRequestRow loads one request by id.
func (s *Server) quotaRequestRow(ctx context.Context, id int64) (store.QuotaRequest, error) {
	var row store.QuotaRequest
	err := s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT id, user_key, COALESCE(username,''), COALESCE(reason,''),
		COALESCE(amount,0), status, COALESCE(admin_note,''), created_at, COALESCE(handled_at,''), COALESCE(pool,'')
		FROM quota_requests WHERE id = ?`), id).Scan(
		&row.ID, &row.UserKey, &row.Username, &row.Reason, &row.Amount, &row.Status,
		&row.AdminNote, &row.CreatedAt, &row.HandledAt, &row.Pool,
	)
	return row, err
}

// handleQuotaRequests serves GET /api/quota-requests.
func (s *Server) handleQuotaRequests(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	status := strings.ToLower(strings.TrimSpace(query.Get("status")))
	if status != "" && !quotaRequestStatuses[status] {
		writeError(w, http.StatusBadRequest, "invalid_request", "status must be pending, handled or rejected")
		return
	}
	limit := 200
	if value, valid := numberInt64(query.Get("limit")); valid {
		limit = int(value)
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := s.store.ListQuotaRequests(r.Context(), status, limit)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	cfg := s.cfg.Current()
	requests := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		view, _ := toAny(row).(map[string]any)
		if view == nil {
			view = map[string]any{}
		}
		if pool := cfg.QuotaPools[row.Pool]; pool != nil {
			view["poolLabel"] = pool.Label
		}
		requests = append(requests, view)
	}
	pending, err := s.store.ListQuotaRequests(r.Context(), "pending", 500)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"requests": requests,
		"count":    len(requests),
		"pending":  len(pending),
		"statuses": []string{"pending", "handled", "rejected"},
	})
}

// handleQuotaRequestUpdate serves POST /api/quota-request/update.
func (s *Server) handleQuotaRequestUpdate(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	raw, present := body["id"]
	if !present {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	id, valid := numberInt64(raw)
	if !valid || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id must be a positive integer")
		return
	}
	status := strings.ToLower(stringField(body, "status"))
	stored := ""
	switch status {
	case "approved", "approve", "handled":
		stored = "handled"
	case "rejected", "reject":
		stored = "rejected"
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "status must be approved or rejected")
		return
	}
	note := stringField(body, "admin_note", "adminNote", "note")
	if len([]rune(note)) > 200 {
		writeError(w, http.StatusBadRequest, "invalid_request", "admin_note must be at most 200 characters")
		return
	}
	row, err := s.quotaRequestRow(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("quota request %d does not exist", id))
		return
	}
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if row.Status != "pending" {
		writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("quota request %d is already %s", id, row.Status))
		return
	}
	if err := s.store.UpdateQuotaRequestStatus(r.Context(), id, stored, note, s.nowISO()); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	action := "request.handle"
	if stored == "rejected" {
		action = "request.reject"
	}
	s.auditCategory(r, "request", action, fmt.Sprintf("request %d", id), fmt.Sprintf("user=%s status=%s", row.UserKey, stored))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "status": stored, "adminNote": note})
}

// handleQuotaRequestGrant serves POST /api/quota-request/grant. It approves a
// pending request and adds the granted tokens to today's quota daily op row.
func (s *Server) handleQuotaRequestGrant(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	raw, present := body["id"]
	if !present {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	id, valid := numberInt64(raw)
	if !valid || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id must be a positive integer")
		return
	}
	row, err := s.quotaRequestRow(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("quota request %d does not exist", id))
		return
	}
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if row.Status != "pending" {
		writeError(w, http.StatusConflict, "conflict", fmt.Sprintf("quota request %d is already %s", id, row.Status))
		return
	}
	if row.Pool == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "quota request has no quota pool")
		return
	}
	cfg := s.cfg.Current()
	pool := cfg.QuotaPools[row.Pool]
	if pool == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("quota pool %q does not exist", row.Pool))
		return
	}
	if pool.DailyTokenLimit == nil || *pool.DailyTokenLimit <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("quota pool %q is unlimited; there is nothing to grant", row.Pool))
		return
	}
	amount := row.Amount
	if rawAmount, ok := body["amount"]; ok {
		parsed, valid := numberInt64(rawAmount)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_request", "amount must be an integer")
			return
		}
		amount = parsed
	}
	if amount <= 0 || amount > quotaDailyOpBonusMax {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("amount must be between 1 and %d", quotaDailyOpBonusMax))
		return
	}
	date := s.today()
	existing, _, err := s.store.GetQuotaDailyOps(r.Context(), row.Pool, row.UserKey, date)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	op := store.QuotaDailyOps{
		Pool:          row.Pool,
		UserKey:       row.UserKey,
		Date:          date,
		Bonus:         existing.Bonus + amount,
		ResetBaseline: existing.ResetBaseline,
		ResetTime:     existing.ResetTime,
		UpdatedAt:     s.nowISO(),
	}
	if err := s.store.UpsertQuotaDailyOps(r.Context(), []store.QuotaDailyOps{op}); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if err := s.store.UpdateQuotaRequestStatus(r.Context(), id, "handled", "granted "+fmt.Sprint(amount), s.nowISO()); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "request", "request.grant", fmt.Sprintf("request %d", id),
		fmt.Sprintf("user=%s pool=%s amount=%d", row.UserKey, row.Pool, amount))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"id":      id,
		"status":  "handled",
		"user":    row.UserKey,
		"pool":    row.Pool,
		"date":    date,
		"amount":  amount,
		"bonus":   op.Bonus,
		"dailyOp": op,
	})
}
