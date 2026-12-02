package admin

// wave4_ops.go implements the operator-facing wave4 endpoints:
//
//	GET  /api/stats-cleanup/list        统计清理列表（用户/模型）
//	POST /api/stats-user/delete         按用户删除统计（先备份，返回每表计数）
//	POST /api/stats-model/delete        按模型删除统计（先备份，返回每表计数）
//	POST /api/clear-errors              清空错误记录
//	POST /api/sticky/clear              清空粘性会话（Go 版无进程内状态）
//	POST /api/rate-limit/clear          清空限流状态（Go 版无进程内状态）
//	POST /api/circuit-breaker-reset     重置熔断器（Go 版无进程内状态）
//	POST /api/image-bridge/cache/clear  清空图片桥缓存
//	GET  /api/point-usage               点数用量明细（day/week/month）
//	POST /api/profile/test              方案连通性测试（恒 200，不泄露 Key）

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// 删除统计时涉及的表（与旧版 server.mjs 完全一致）。
var (
	userDeleteTables = []string{
		"users", "usage_daily", "usage_daily_model", "usage_daily_client",
		"usage_daily_hourly", "usage_hourly_model", "errors",
		"quota_adjust_history", "quota_daily_ops",
	}
	modelDeleteTables = []string{"usage_model", "usage_daily_model", "usage_hourly_model"}
)

// ---------------------------------------------------------------------------
// stats cleanup
// ---------------------------------------------------------------------------

// handleStatsCleanupList serves GET /api/stats-cleanup/list. Shape matches the
// legacy endpoint: {users:[{key,name,requests,lastActive,existsInConfig}],
// models:[{model,tokens,requests}]}.
func (s *Server) handleStatsCleanupList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.cfg.Current()
	globalKeys := map[string]bool{}
	for key := range cfg.Users {
		globalKeys[key] = true
	}
	for _, profile := range cfg.Profiles {
		if profile == nil {
			continue
		}
		for key := range profile.Users {
			globalKeys[key] = true
		}
	}

	type cleanupUser struct {
		Key            string `json:"key"`
		Name           string `json:"name"`
		Requests       int64  `json:"requests"`
		LastActive     string `json:"lastActive"`
		ExistsInConfig bool   `json:"existsInConfig"`
	}
	users := make([]cleanupUser, 0)
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT user_key, COALESCE(MAX(name),''), COALESCE(SUM(total_requests),0), COALESCE(MAX(last_active),'') "+
			"FROM users GROUP BY user_key ORDER BY SUM(total_requests) DESC"))
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	for rows.Next() {
		var item cleanupUser
		if err := rows.Scan(&item.Key, &item.Name, &item.Requests, &item.LastActive); err != nil {
			_ = rows.Close()
			s.writeAPIError(w, r, err)
			return
		}
		if item.Name == "" {
			item.Name = shortKey(item.Key)
		}
		item.ExistsInConfig = globalKeys[item.Key]
		users = append(users, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		s.writeAPIError(w, r, err)
		return
	}
	_ = rows.Close()

	type cleanupModel struct {
		Model    string `json:"model"`
		Tokens   int64  `json:"tokens"`
		Requests int64  `json:"requests"`
	}
	models := make([]cleanupModel, 0)
	modelRows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT model, COALESCE(SUM(tokens),0), COALESCE(SUM(requests),0) FROM usage_model GROUP BY model ORDER BY SUM(requests) DESC"))
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	for modelRows.Next() {
		var item cleanupModel
		if err := modelRows.Scan(&item.Model, &item.Tokens, &item.Requests); err != nil {
			_ = modelRows.Close()
			s.writeAPIError(w, r, err)
			return
		}
		models = append(models, item)
	}
	if err := modelRows.Err(); err != nil {
		_ = modelRows.Close()
		s.writeAPIError(w, r, err)
		return
	}
	_ = modelRows.Close()

	writeJSON(w, http.StatusOK, map[string]any{"users": users, "models": models})
}

// handleStatsUserDelete serves POST /api/stats-user/delete.
func (s *Server) handleStatsUserDelete(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	key := strings.TrimSpace(stringField(body, "key", "userKey"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 key")
		return
	}
	if deleted, ok := s.deleteStats(w, r, "stats-user-delete", userDeleteTables, "user_key", key); ok {
		s.auditEvent(r, "stats.user.delete", key, jsonDetail(map[string]any{"deleted": deleted}))
	}
}

// handleStatsModelDelete serves POST /api/stats-model/delete.
func (s *Server) handleStatsModelDelete(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	model := strings.TrimSpace(stringField(body, "model"))
	if model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 model")
		return
	}
	if deleted, ok := s.deleteStats(w, r, "stats-model-delete", modelDeleteTables, "model", model); ok {
		s.auditEvent(r, "stats.model.delete", model, jsonDetail(map[string]any{"deleted": deleted}))
	}
}

// deleteStats backs up the database, then deletes rows matching column=value in
// every given table inside one transaction and writes the response itself.
// The returned map is also useful for the audit trail.
func (s *Server) deleteStats(w http.ResponseWriter, r *http.Request, reason string, tables []string, column, value string) (map[string]int64, bool) {
	ctx := r.Context()
	backups, err := s.backupState(ctx, reason)
	if err != nil {
		s.writeAPIError(w, r, err)
		return nil, false
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.writeAPIError(w, r, err)
		return nil, false
	}
	defer func() { _ = tx.Rollback() }()

	deleted := map[string]int64{}
	for _, table := range tables {
		res, err := tx.ExecContext(ctx, s.d.Rebind("DELETE FROM "+table+" WHERE "+column+" = ?"), value)
		if err != nil {
			s.writeAPIError(w, r, err)
			return nil, false
		}
		if n, err := res.RowsAffected(); err == nil {
			deleted[table] = n
		}
	}
	if err := tx.Commit(); err != nil {
		s.writeAPIError(w, r, err)
		return nil, false
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "backups": backups})
	return deleted, true
}

// ---------------------------------------------------------------------------
// operator actions
// ---------------------------------------------------------------------------

// handleClearErrors serves POST /api/clear-errors.
func (s *Server) handleClearErrors(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, "DELETE FROM errors")
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	cleared, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "ops.clear-errors", "errors", fmt.Sprintf("cleared=%d", cleared))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared})
}

// handleStickyClear serves POST /api/sticky/clear. Sticky sessions live in the
// gateway process (Redis in the target architecture); the admin process has no
// state of its own, so the endpoint reports zero instead of disappearing.
func (s *Server) handleStickyClear(w http.ResponseWriter, r *http.Request) {
	s.auditEvent(r, "ops.sticky.clear", "sticky", "cleared=0")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"cleared": 0,
		"note":    "粘性会话状态由 gateway 持有，admin 进程无进程内状态可清",
	})
}

// handleRateLimitClear serves POST /api/rate-limit/clear.
func (s *Server) handleRateLimitClear(w http.ResponseWriter, r *http.Request) {
	s.auditEvent(r, "ops.rate-limit.clear", "rate-limit", "cleared=0")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"cleared": 0,
		"note":    "限流计数由 gateway/Redis 持有，admin 进程无进程内状态可清",
	})
}

// handleCircuitBreakerReset serves POST /api/circuit-breaker-reset.
func (s *Server) handleCircuitBreakerReset(w http.ResponseWriter, r *http.Request) {
	s.auditEvent(r, "ops.circuit-breaker.reset", "circuit-breaker", "cleared=0")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"cleared": 0,
		"note":    "熔断器由 gateway 持有，admin 进程无进程内状态可重置",
	})
}

// handleImageBridgeCacheClear serves POST /api/image-bridge/cache/clear.
func (s *Server) handleImageBridgeCacheClear(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	var cleared int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM image_bridge_cache").Scan(&cleared); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM image_bridge_cache"); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "ops.image-bridge.cache.clear", "image_bridge_cache", fmt.Sprintf("cleared=%d", cleared))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared})
}

// ---------------------------------------------------------------------------
// point usage
// ---------------------------------------------------------------------------

// handlePointUsage serves GET /api/point-usage with the legacy parameter set:
// granularity=day|week|month (default day), key, from, to, limit (default 400,
// max 5000). Response rows use the same keys as the Node implementation.
func (s *Server) handlePointUsage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()
	granularity := strings.TrimSpace(query.Get("granularity"))
	if granularity == "" {
		granularity = "day"
	}
	switch granularity {
	case "day", "week", "month":
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "granularity 必须是 day、week 或 month")
		return
	}
	userKey := strings.TrimSpace(query.Get("key"))
	from := strings.TrimSpace(query.Get("from"))
	if from == "" {
		from = "0000-01-01"
	}
	to := strings.TrimSpace(query.Get("to"))
	if to == "" {
		to = "9999-12-31"
	}
	limit := int64(400)
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit 必须是正整数")
			return
		}
		limit = n
	}
	if limit > 5000 {
		limit = 5000
	}

	sqlText := "SELECT user_key, granularity, bucket_start, billing_weighted_tokens, requests, updated_at FROM point_usage WHERE granularity = ?"
	args := []any{granularity}
	if userKey != "" {
		sqlText += " AND user_key = ?"
		args = append(args, userKey)
	}
	sqlText += " AND bucket_start >= ? AND bucket_start <= ? ORDER BY bucket_start DESC, user_key LIMIT ?"
	args = append(args, from, to, limit)

	rows, err := s.db.QueryContext(ctx, s.d.Rebind(sqlText), args...)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	defer rows.Close()

	cfg := s.cfg.Current()
	type pointUsageRow struct {
		Key                  string  `json:"key"`
		Username             string  `json:"username"`
		Granularity          string  `json:"granularity"`
		BucketStart          string  `json:"bucketStart"`
		Points               float64 `json:"points"`
		PointsExact          float64 `json:"pointsExact"`
		BillingWeightedToken int64   `json:"billingWeightedTokens"`
		Requests             int64   `json:"requests"`
		UpdatedAt            string  `json:"updatedAt"`
	}
	out := make([]pointUsageRow, 0)
	for rows.Next() {
		var item pointUsageRow
		var billing, requests, updated int64
		if err := rows.Scan(&item.Key, &item.Granularity, &item.BucketStart, &billing, &requests, &updated); err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		item.BillingWeightedToken = billing
		item.Points = pointsRounded(billing)
		item.PointsExact = float64(billing) / 10000
		item.Requests = requests
		item.UpdatedAt = time.UnixMilli(updated).UTC().Format(time.RFC3339)
		item.Username = item.Key
		if u, ok := cfg.Users[item.Key]; ok && u != nil && strings.TrimSpace(u.Username) != "" {
			item.Username = u.Username
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rows": out})
}

// ---------------------------------------------------------------------------
// profile connectivity test
// ---------------------------------------------------------------------------

// handleProfileTest serves POST /api/profile/test. It performs a deliberately
// tiny upstream request and always answers HTTP 200 with a result object; the
// credential is never echoed back and only the status/latency is audited.
func (s *Server) handleProfileTest(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 64<<10)
	if !ok {
		return
	}
	name := strings.TrimSpace(stringField(body, "profile", "suffix", "key"))
	suffix, profile := findProfile(s.cfg.Current(), name)
	if profile == nil {
		writeError(w, http.StatusNotFound, "not_found", "方案不存在")
		return
	}
	if strings.TrimSpace(profile.Upstream) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "方案未配置上游地址")
		return
	}
	credential := firstProfileKey(profile)
	if credential == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "方案未配置可用 Key")
		return
	}
	model := ""
	if len(profile.AllowedModels) > 0 {
		model = profile.AllowedModels[0]
	}
	if model == "" {
		for alias := range profile.ModelAliases {
			model = alias
			break
		}
	}
	if model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "方案未配置模型")
		return
	}

	endpoint, payload := profileTestRequest(profile, model)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "上游地址无效："+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	switch profile.Protocol {
	case config.ProtocolAnthropic:
		req.Header.Set("x-api-key", credential)
		req.Header.Set("anthropic-version", "2023-06-01")
	case config.ProtocolResponses:
		req.Header.Set("Authorization", "Bearer "+credential)
	default:
		req.Header.Set("Authorization", "Bearer "+credential)
	}

	client := &http.Client{Timeout: 20 * time.Second}
	started := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(started).Milliseconds()
	result := map[string]any{"ok": false, "latencyMs": latency, "model": model}
	if err != nil {
		result["error"] = err.Error()
		s.auditEvent(r, "profile.test", suffix, jsonDetail(map[string]any{"ok": false, "latencyMs": latency, "error": err.Error()}))
		writeJSON(w, http.StatusOK, result)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	result["status"] = resp.StatusCode
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		result["ok"] = true
		if text := extractUpstreamText(raw); text != "" {
			result["text"] = text
		}
	} else {
		result["error"] = fmt.Sprintf("上游返回 HTTP %d: %s", resp.StatusCode, truncateText(string(raw), 300))
	}
	s.auditEvent(r, "profile.test", suffix, jsonDetail(map[string]any{
		"ok": result["ok"], "status": resp.StatusCode, "latencyMs": latency, "model": model,
	}))
	writeJSON(w, http.StatusOK, result)
}

// profileTestRequest builds the minimal request for the plan protocol.
func profileTestRequest(profile *config.Profile, model string) (string, []byte) {
	base := strings.TrimRight(strings.TrimSpace(profile.Upstream), "/")
	trimmed := strings.TrimSuffix(base, "/v1")
	trimmed = strings.TrimSuffix(trimmed, "/")
	switch profile.Protocol {
	case config.ProtocolAnthropic:
		payload, _ := json.Marshal(map[string]any{
			"model":      model,
			"max_tokens": 16,
			"messages":   []map[string]any{{"role": "user", "content": "ping"}},
		})
		return joinUpstream(trimmed, "/v1/messages"), payload
	case config.ProtocolResponses:
		payload, _ := json.Marshal(map[string]any{
			"model":             model,
			"input":             "ping",
			"max_output_tokens": 16,
		})
		return joinUpstream(trimmed, "/v1/responses"), payload
	default:
		payload, _ := json.Marshal(map[string]any{
			"model":      model,
			"max_tokens": 16,
			"messages":   []map[string]any{{"role": "user", "content": "ping"}},
		})
		return joinUpstream(base, "/chat/completions"), payload
	}
}

// joinUpstream joins a base URL and a path without doubling slashes or "v1".
func joinUpstream(base, path string) string {
	if base == "" {
		return path
	}
	if strings.HasSuffix(base, path) {
		return base
	}
	return base + path
}

// extractUpstreamText pulls a tiny best-effort text preview out of an upstream
// response. It never fails; unknown shapes yield "".
func extractUpstreamText(raw []byte) string {
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return truncateText(string(raw), 200)
	}
	if content, ok := payload["content"].([]any); ok {
		for _, part := range content {
			if m, ok := part.(map[string]any); ok {
				if text, ok := m["text"].(string); ok && text != "" {
					return truncateText(text, 200)
				}
			}
		}
	}
	if choices, ok := payload["choices"].([]any); ok && len(choices) > 0 {
		if choice, ok := choices[0].(map[string]any); ok {
			if message, ok := choice["message"].(map[string]any); ok {
				if text, ok := message["content"].(string); ok {
					return truncateText(text, 200)
				}
			}
		}
	}
	return ""
}

// truncateText shortens s to at most n runes.
func truncateText(s string, n int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n]) + "…"
}
