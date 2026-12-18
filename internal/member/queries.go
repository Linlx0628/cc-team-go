package member

import (
	"cc-team-go/internal/points"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// This file holds the direct-SQL reads that internal/store does not expose yet.
// The store keeps DB and Dialect exported for exactly this purpose; queries are
// written with '?' placeholders and rebound per dialect.

// --- request logs (my-usage/requests) ------------------------------------
// request_logs holds one row per successful gateway request for both points
// and quota-pool billing. point_requests remains the points billing ledger.

type pointRequestRow struct {
	ID                    int64   `json:"id"`
	At                    string  `json:"at"`
	Day                   string  `json:"day"`
	Profile               string  `json:"profile"`
	ProfileName           string  `json:"profileName"`
	Model                 string  `json:"model"`
	Protocol              string  `json:"protocol"`
	Client                string  `json:"client"`
	TurnKind              string  `json:"turnKind"`
	InputTokens           int64   `json:"inputTokens"`
	OutputTokens          int64   `json:"outputTokens"`
	CacheReadTokens       int64   `json:"cacheReadTokens"`
	CacheCreationTokens   int64   `json:"cacheCreationTokens"`
	WeightedTokens        int64   `json:"weightedTokens"`
	BillingWeightedTokens int64   `json:"billingWeightedTokens"`
	PointRate             float64 `json:"pointRate"`
	Points                float64 `json:"points"`
	DurationMs            int64   `json:"durationMs"`
	ReasoningEffort       string  `json:"reasoningEffort"`
	PointsMode            bool    `json:"pointsMode"`
}

func (s *Server) requestLogFilters(userKey string, profiles []string, start, end string, beforeID int64) (string, []any) {
	conds := []string{"user_key = ?"}
	args := []any{userKey}
	if start != "" {
		conds = append(conds, "day >= ?")
		args = append(args, start)
	}
	if end != "" {
		conds = append(conds, "day <= ?")
		args = append(args, end)
	}
	if len(profiles) > 0 {
		conds = append(conds, "profile IN ("+placeholders(len(profiles))+")")
		for _, p := range profiles {
			args = append(args, p)
		}
	}
	if beforeID > 0 {
		conds = append(conds, "id < ?")
		args = append(args, beforeID)
	}
	return strings.Join(conds, " AND "), args
}

// listRequestLogs returns up to limit+1 rows so the caller can detect whether
// another page exists.
func (s *Server) listRequestLogs(ctx context.Context, userKey string, profiles []string, start, end string, beforeID int64, limit int) ([]pointRequestRow, error) {
	where, args := s.requestLogFilters(userKey, profiles, start, end, beforeID)
	q := `SELECT id, day, created_at, profile, COALESCE(model,''), COALESCE(protocol,''), COALESCE(client,''),
		COALESCE(turn_kind,''), points_mode, COALESCE(reasoning_effort,''),
		input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens,
		weighted_tokens, billing_weighted_tokens, point_rate, duration_ms
		FROM request_logs WHERE ` + where + ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pointRequestRow
	for rows.Next() {
		var r pointRequestRow
		var created int64
		var pointsMode int
		if err := rows.Scan(&r.ID, &r.Day, &created, &r.Profile, &r.Model, &r.Protocol, &r.Client,
			&r.TurnKind, &pointsMode, &r.ReasoningEffort,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheCreationTokens,
			&r.WeightedTokens, &r.BillingWeightedTokens, &r.PointRate, &r.DurationMs); err != nil {
			return nil, err
		}
		r.At = isoMillis(time.UnixMilli(created))
		r.Points = round2(points.FromBilling(r.BillingWeightedTokens))
		r.PointsMode = pointsMode != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) countRequestLogs(ctx context.Context, userKey string, profiles []string, start, end string) (int64, error) {
	where, args := s.requestLogFilters(userKey, profiles, start, end, 0)
	q := `SELECT COUNT(*) FROM request_logs WHERE ` + where
	var n int64
	err := s.st.DB.QueryRowContext(ctx, s.rebind(q), args...).Scan(&n)
	return n, err
}

func (s *Server) requestLogTotals(ctx context.Context, userKey string, profiles []string, start, end string) (billing, weighted, input, output int64, err error) {
	where, args := s.requestLogFilters(userKey, profiles, start, end, 0)
	q := `SELECT COALESCE(SUM(billing_weighted_tokens),0), COALESCE(SUM(weighted_tokens),0),
		COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0)
		FROM request_logs WHERE ` + where
	err = s.st.DB.QueryRowContext(ctx, s.rebind(q), args...).Scan(&billing, &weighted, &input, &output)
	return
}

// --- quota requests -------------------------------------------------------

type quotaRequestRow struct {
	ID        int64  `json:"id"`
	Reason    string `json:"reason"`
	Amount    int64  `json:"amount"`
	Status    string `json:"status"`
	AdminNote string `json:"adminNote"`
	CreatedAt string `json:"createdAt"`
	HandledAt string `json:"handledAt"`
	Pool      string `json:"pool"`
}

func (s *Server) ownQuotaRequests(ctx context.Context, userKey string, limit int) ([]quotaRequestRow, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := `SELECT id, COALESCE(reason,''), COALESCE(amount,0), status, COALESCE(admin_note,''),
		created_at, COALESCE(handled_at,''), COALESCE(pool,'')
		FROM quota_requests WHERE user_key = ? ORDER BY id DESC LIMIT ?`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), userKey, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quotaRequestRow
	for rows.Next() {
		var r quotaRequestRow
		if err := rows.Scan(&r.ID, &r.Reason, &r.Amount, &r.Status, &r.AdminNote, &r.CreatedAt, &r.HandledAt, &r.Pool); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) countQuotaRequestsSince(ctx context.Context, userKey, sinceISO, status string) (int64, error) {
	q := `SELECT COUNT(*) FROM quota_requests WHERE user_key = ? AND created_at >= ?`
	args := []any{userKey, sinceISO}
	if status != "" {
		q = `SELECT COUNT(*) FROM quota_requests WHERE user_key = ? AND status = ? AND COALESCE(handled_at,'') >= ?`
		args = []any{userKey, status, sinceISO}
	}
	var n int64
	err := s.st.DB.QueryRowContext(ctx, s.rebind(q), args...).Scan(&n)
	return n, err
}

// --- check-ins ------------------------------------------------------------

func (s *Server) poolCheckinTotals(ctx context.Context, userKey string) (int64, int64, error) {
	q := `SELECT COUNT(*), COALESCE(SUM(amount),0) FROM check_ins WHERE user_key = ?`
	var n, sum int64
	err := s.st.DB.QueryRowContext(ctx, s.rebind(q), userKey).Scan(&n, &sum)
	return n, sum, err
}

func (s *Server) pointCheckinTotals(ctx context.Context, userKey string) (int64, int64, int64, error) {
	q := `SELECT COUNT(*), COALESCE(SUM(points),0), COALESCE(SUM(billing_weighted_tokens),0) FROM point_check_ins WHERE user_key = ?`
	var n, pts, billing int64
	err := s.st.DB.QueryRowContext(ctx, s.rebind(q), userKey).Scan(&n, &pts, &billing)
	return n, pts, billing, err
}

// checkinDates returns the most recent check-in dates (newest first).
func (s *Server) checkinDates(ctx context.Context, table, userKey string) ([]string, error) {
	if table != "check_ins" && table != "point_check_ins" {
		return nil, fmt.Errorf("invalid check-in table %q", table)
	}
	q := `SELECT date FROM ` + table + ` WHERE user_key = ? ORDER BY date DESC LIMIT 4000`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), userKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// --- member notify preferences -------------------------------------------

type memberNotifyRow struct {
	Enabled           bool
	FeishuWebhook     string
	DingtalkWebhook   string
	WecomWebhook      string
	ServerchanSendKey string
	BarkDeviceKey     string
	BarkServer        string
	Email             string
	LastSeenReviewAt  string
	UpdatedAt         string
	Exists            bool
}

func (s *Server) getMemberNotify(ctx context.Context, userKey string) (memberNotifyRow, error) {
	q := `SELECT enabled, COALESCE(feishu_webhook,''), COALESCE(dingtalk_webhook,''), COALESCE(wecom_webhook,''),
		COALESCE(serverchan_send_key,''), COALESCE(bark_device_key,''), COALESCE(bark_server,''),
		COALESCE(email,''), COALESCE(last_seen_review_at,''), COALESCE(updated_at,'')
		FROM member_notify WHERE user_key = ?`
	var row memberNotifyRow
	err := s.st.DB.QueryRowContext(ctx, s.rebind(q), userKey).Scan(&row.Enabled, &row.FeishuWebhook,
		&row.DingtalkWebhook, &row.WecomWebhook, &row.ServerchanSendKey, &row.BarkDeviceKey,
		&row.BarkServer, &row.Email, &row.LastSeenReviewAt, &row.UpdatedAt)
	if err == sql.ErrNoRows {
		// Legacy default: notifications on, no channels configured.
		return memberNotifyRow{Enabled: true}, nil
	}
	if err != nil {
		return row, err
	}
	row.Exists = true
	return row, nil
}

// upsertMemberNotify persists the full prefs row (all columns overwritten).
func (s *Server) upsertMemberNotify(ctx context.Context, userKey string, p memberNotifyRow) error {
	cols := "(user_key, enabled, feishu_webhook, dingtalk_webhook, wecom_webhook, serverchan_send_key, bark_device_key, bark_server, email, last_seen_review_at, updated_at)"
	args := []any{userKey, boolToInt(p.Enabled), nullStr(p.FeishuWebhook), nullStr(p.DingtalkWebhook),
		nullStr(p.WecomWebhook), nullStr(p.ServerchanSendKey), nullStr(p.BarkDeviceKey), nullStr(p.BarkServer),
		nullStr(p.Email), nullStr(p.LastSeenReviewAt), nullStr(p.UpdatedAt)}
	var q string
	if s.st.D.Name() == "mysql" {
		q = "INSERT INTO member_notify " + cols + " VALUES (?,?,?,?,?,?,?,?,?,?,?) ON DUPLICATE KEY UPDATE " +
			"enabled=VALUES(enabled), feishu_webhook=VALUES(feishu_webhook), dingtalk_webhook=VALUES(dingtalk_webhook), " +
			"wecom_webhook=VALUES(wecom_webhook), serverchan_send_key=VALUES(serverchan_send_key), " +
			"bark_device_key=VALUES(bark_device_key), bark_server=VALUES(bark_server), email=VALUES(email), " +
			"last_seen_review_at=VALUES(last_seen_review_at), updated_at=VALUES(updated_at)"
	} else {
		q = "INSERT INTO member_notify " + cols + " VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT (user_key) DO UPDATE SET " +
			"enabled=excluded.enabled, feishu_webhook=excluded.feishu_webhook, dingtalk_webhook=excluded.dingtalk_webhook, " +
			"wecom_webhook=excluded.wecom_webhook, serverchan_send_key=excluded.serverchan_send_key, " +
			"bark_device_key=excluded.bark_device_key, bark_server=excluded.bark_server, email=excluded.email, " +
			"last_seen_review_at=excluded.last_seen_review_at, updated_at=excluded.updated_at"
	}
	_, err := s.exec(ctx, q, args...)
	return err
}

func (s *Server) touchReviewSeen(ctx context.Context, userKey, at string) error {
	if _, err := s.exec(ctx,
		`INSERT INTO member_notify (user_key, enabled) VALUES (?, 1) ON CONFLICT (user_key) DO NOTHING`, userKey); err != nil {
		// MySQL does not support ON CONFLICT; use INSERT IGNORE there.
		if s.st.D.Name() == "mysql" {
			if _, err2 := s.exec(ctx, `INSERT IGNORE INTO member_notify (user_key, enabled) VALUES (?, 1)`, userKey); err2 != nil {
				return err2
			}
		} else {
			return err
		}
	}
	_, err := s.exec(ctx, `UPDATE member_notify SET last_seen_review_at = ?, updated_at = ? WHERE user_key = ?`, at, at, userKey)
	return err
}

// --- notifications --------------------------------------------------------

type notificationRow struct {
	ID          int64  `json:"id"`
	Title       string `json:"title"`
	Content     string `json:"content"`
	TargetType  string `json:"targetType"`
	TargetKeys  string `json:"-"`
	Status      string `json:"-"`
	CreatedAt   string `json:"createdAt"`
	PublishedAt string `json:"publishedAt"`
	NoticeType  string `json:"noticeType"`
	Read        bool   `json:"read"`
	ReadAt      string `json:"readAt,omitempty"`
}

// publishedNotifications returns every published notice (newest first). The
// audience filter is applied in Go (the target_keys JSON is portable, whereas a
// JSON-contains SQL predicate is not).
func (s *Server) publishedNotifications(ctx context.Context) ([]notificationRow, error) {
	q := `SELECT id, title, content, target_type, COALESCE(target_keys,'[]'), status, created_at,
		COALESCE(published_at,''), COALESCE(notice_type,'notice')
		FROM notifications WHERE status = 'published' ORDER BY id DESC LIMIT 200`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []notificationRow
	for rows.Next() {
		var n notificationRow
		if err := rows.Scan(&n.ID, &n.Title, &n.Content, &n.TargetType, &n.TargetKeys, &n.Status,
			&n.CreatedAt, &n.PublishedAt, &n.NoticeType); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// visibleNotifications filters the published list down to the member's audience
// and attaches the read state.
func (s *Server) visibleNotifications(ctx context.Context, userKey string) ([]notificationRow, int, error) {
	all, err := s.publishedNotifications(ctx)
	if err != nil {
		return nil, 0, err
	}
	reads, err := s.notificationReads(ctx, userKey)
	if err != nil {
		return nil, 0, err
	}
	var out []notificationRow
	unread := 0
	for _, n := range all {
		if n.TargetType != "all" && !targetKeysContain(n.TargetKeys, userKey) {
			continue
		}
		if at, ok := reads[n.ID]; ok {
			n.Read = true
			n.ReadAt = at
		} else {
			unread++
		}
		out = append(out, n)
	}
	return out, unread, nil
}

func targetKeysContain(raw, key string) bool {
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return false
	}
	for _, k := range keys {
		if k == key {
			return true
		}
	}
	return false
}

func (s *Server) notificationReads(ctx context.Context, userKey string) (map[int64]string, error) {
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(`SELECT notification_id, read_at FROM notification_reads WHERE user_key = ?`), userKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var at string
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		out[id] = at
	}
	return out, rows.Err()
}

func (s *Server) insertNotificationRead(ctx context.Context, id int64, userKey, at string) error {
	sqliteOrPg := `INSERT INTO notification_reads (notification_id, user_key, read_at) VALUES (?, ?, ?) ON CONFLICT (notification_id, user_key) DO NOTHING`
	mysql := `INSERT IGNORE INTO notification_reads (notification_id, user_key, read_at) VALUES (?, ?, ?)`
	q := sqliteOrPg
	if s.st.D.Name() == "mysql" {
		q = mysql
	}
	_, err := s.exec(ctx, q, id, userKey, at)
	return err
}

// --- usage sessions / activity -------------------------------------------

type sessionRow struct {
	Session      string  `json:"session"`
	Profile      string  `json:"profile"`
	ProfileName  string  `json:"profileName"`
	Client       string  `json:"client"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CacheRead    int64   `json:"cacheRead"`
	CacheWrite   int64   `json:"cacheWrite"`
	Days         int64   `json:"days"`
	FirstSeen    string  `json:"firstSeen"`
	LastSeen     string  `json:"lastSeen"`
	CacheRate    float64 `json:"cacheRate"`
	Tokens       int64   `json:"tokens"`
}

// memberUsageKeys expands the authenticated member key into every user_key
// form that may hold this member's usage rows: the key itself plus the legacy
// 12-char stub the gateway writes when the presented API key is not in config
// (see gateway.resolveUserKey). The admin sessions page already matches both;
// the member page must too or those sessions silently disappear.
func memberUsageKeys(userKey string) []string {
	out := []string{userKey}
	if len(userKey) > 12 {
		out = append(out, userKey[:12])
	}
	return out
}

func (s *Server) usageSessions(ctx context.Context, userKey string, profiles []string, start, end string, limit int) ([]sessionRow, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	keys := memberUsageKeys(userKey)
	conds := []string{"user_key IN (" + placeholders(len(keys)) + ")", "date >= ?", "date <= ?"}
	args := make([]any, 0, len(keys)+2)
	for _, k := range keys {
		args = append(args, k)
	}
	args = append(args, start, end)
	// Note: no profile filter here on purpose. usage_session.profile is the
	// profile that actually served the request (failover / direct-connect),
	// which can be one the member is not currently mapped to; the admin page
	// shows those rows, so hiding them here only produces "admin sees it,
	// member page shows 0" confusion. Rows are already scoped to this member.
	_ = profiles
	q := `SELECT session, profile, COALESCE(client,''), SUM(requests), SUM(input_tokens), SUM(output_tokens),
		SUM(cache_read), SUM(cache_creation), COUNT(DISTINCT date), MIN(first_seen), MAX(last_seen)
		FROM usage_session WHERE ` + strings.Join(conds, " AND ") + `
		GROUP BY profile, session ORDER BY MAX(last_seen) DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionRow
	for rows.Next() {
		var r sessionRow
		if err := rows.Scan(&r.Session, &r.Profile, &r.Client, &r.Requests, &r.InputTokens, &r.OutputTokens,
			&r.CacheRead, &r.CacheWrite, &r.Days, &r.FirstSeen, &r.LastSeen); err != nil {
			return nil, err
		}
		r.Tokens = r.InputTokens + r.OutputTokens + r.CacheRead + r.CacheWrite
		base := float64(r.InputTokens + r.OutputTokens + r.CacheRead)
		if base > 0 {
			r.CacheRate = round2(float64(r.CacheRead) / base * 100)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// activityRows aggregates usage_session by (profile, client) as a placeholder
// for the project dimension until the production event table is migrated.
func (s *Server) activityRows(ctx context.Context, userKey string, profiles []string, start, end string) ([]map[string]any, error) {
	conds := []string{"user_key = ?", "date >= ?", "date <= ?"}
	args := []any{userKey, start, end}
	if len(profiles) > 0 {
		conds = append(conds, "profile IN ("+placeholders(len(profiles))+")")
		for _, p := range profiles {
			args = append(args, p)
		}
	}
	q := `SELECT profile, COALESCE(client,''), COUNT(DISTINCT session), SUM(requests),
		SUM(input_tokens), SUM(output_tokens), MIN(first_seen), MAX(last_seen)
		FROM usage_session WHERE ` + strings.Join(conds, " AND ") + `
		GROUP BY profile, client ORDER BY SUM(requests) DESC LIMIT 200`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var profile, client, first, last string
		var sessions, requests, in, outTok int64
		if err := rows.Scan(&profile, &client, &sessions, &requests, &in, &outTok, &first, &last); err != nil {
			return nil, err
		}
		if client == "" {
			client = "unknown"
		}
		out = append(out, map[string]any{
			"profile":   profile,
			"client":    client,
			"sessions":  sessions,
			"requests":  requests,
			"tokens":    in + outTok,
			"firstSeen": first,
			"lastSeen":  last,
		})
	}
	return out, rows.Err()
}

// --- leaderboard ----------------------------------------------------------

type leaderboardRow struct {
	Rank     int     `json:"rank"`
	UserKey  string  `json:"userKey"`
	UserName string  `json:"userName"`
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	Value    float64 `json:"value"`
	IsMe     bool    `json:"isMe"`
}

func (s *Server) leaderboardRows(ctx context.Context, cfg *config.Config, me string, start, end, dimension string) ([]leaderboardRow, error) {
	q := `SELECT user_key, SUM(requests), SUM(input_tokens + output_tokens), SUM(cache_read)
		FROM usage_daily WHERE date >= ? AND date <= ? GROUP BY user_key`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type agg struct{ requests, tokens, cacheRead int64 }
	byUser := map[string]agg{}
	for rows.Next() {
		var key string
		var a agg
		if err := rows.Scan(&key, &a.requests, &a.tokens, &a.cacheRead); err != nil {
			return nil, err
		}
		byUser[key] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []leaderboardRow
	for key, a := range byUser {
		row := leaderboardRow{UserKey: key, Requests: a.requests, Tokens: a.tokens, IsMe: key == me}
		row.UserName = userName(cfg, key)
		switch dimension {
		case "tokens":
			row.Value = float64(a.tokens)
		case "cacheRate":
			base := float64(a.tokens)
			if base > 0 {
				row.Value = round2(float64(a.cacheRead) / base * 100)
			}
		case "output":
			row.Value = float64(a.tokens - a.cacheRead) // input+output only approximation
		default: // requests
			row.Value = float64(a.requests)
		}
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Value == out[j].Value {
			return out[i].UserKey < out[j].UserKey
		}
		return out[i].Value > out[j].Value
	})
	if len(out) > 50 {
		out = out[:50]
	}
	for i := range out {
		out[i].Rank = i + 1
	}
	return out, nil
}

func userName(cfg *config.Config, key string) string {
	if u := cfg.Users[key]; u != nil && strings.TrimSpace(u.Username) != "" {
		return u.Username
	}
	return key
}

// --- code review ----------------------------------------------------------

type reviewRunRow struct {
	ID            int64  `json:"id"`
	RepoID        string `json:"repoId"`
	RepoName      string `json:"repoName"`
	Branch        string `json:"branch"`
	Trigger       string `json:"trigger"`
	Status        string `json:"status"`
	CommentsCount int64  `json:"commentsCount"`
	FilesReviewed int64  `json:"filesReviewed"`
	CreatedAt     string `json:"createdAt"`
	Resolved      bool   `json:"resolved"`
	ResolvedBy    string `json:"resolvedBy,omitempty"`
}

type reviewCommentRow struct {
	ID            int64  `json:"id"`
	Idx           int64  `json:"idx"`
	Path          string `json:"path"`
	StartLine     int64  `json:"startLine"`
	EndLine       int64  `json:"endLine"`
	Content       string `json:"content"`
	ExistingCode  string `json:"existingCode,omitempty"`
	Suggestion    string `json:"suggestionCode,omitempty"`
	Thinking      string `json:"thinking,omitempty"`
	Truncated     bool   `json:"truncated"`
	Dismissed     bool   `json:"dismissed"`
	DismissReason string `json:"dismissReason,omitempty"`
	DismissedBy   string `json:"dismissedBy,omitempty"`
}

func inClause(ids []string) (string, []any) {
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	return placeholders(len(ids)), args
}

func (s *Server) reviewRuns(ctx context.Context, repoIDs []string, limit int) ([]reviewRunRow, error) {
	if len(repoIDs) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	ph, args := inClause(repoIDs)
	args = append(args, limit)
	q := `SELECT id, repo_id, repo_name, COALESCE(branch,''), trigger, status, COALESCE(comments_count,0),
		COALESCE(files_reviewed,0), created_at, COALESCE(resolved,0), COALESCE(resolved_by,'')
		FROM code_review_runs
		WHERE repo_id IN (` + ph + `) AND status NOT IN ('failed','timeout','canceled')
		ORDER BY id DESC LIMIT ?`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []reviewRunRow
	for rows.Next() {
		var r reviewRunRow
		var resolved int64
		if err := rows.Scan(&r.ID, &r.RepoID, &r.RepoName, &r.Branch, &r.Trigger, &r.Status,
			&r.CommentsCount, &r.FilesReviewed, &r.CreatedAt, &resolved, &r.ResolvedBy); err != nil {
			return nil, err
		}
		r.Resolved = resolved != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Server) reviewRunDetail(ctx context.Context, repoIDs []string, id int64) (reviewRunRow, []reviewCommentRow, bool, error) {
	empty := reviewRunRow{}
	if len(repoIDs) == 0 {
		return empty, nil, false, nil
	}
	ph, args := inClause(repoIDs)
	args = append(args, id)
	q := `SELECT id, repo_id, repo_name, COALESCE(branch,''), trigger, status, COALESCE(comments_count,0),
		COALESCE(files_reviewed,0), created_at, COALESCE(resolved,0), COALESCE(resolved_by,'')
		FROM code_review_runs WHERE repo_id IN (` + ph + `) AND id = ?`
	var r reviewRunRow
	var resolved int64
	err := s.st.DB.QueryRowContext(ctx, s.rebind(q), args...).Scan(&r.ID, &r.RepoID, &r.RepoName, &r.Branch,
		&r.Trigger, &r.Status, &r.CommentsCount, &r.FilesReviewed, &r.CreatedAt, &resolved, &r.ResolvedBy)
	if err == sql.ErrNoRows {
		return empty, nil, false, nil
	}
	if err != nil {
		return empty, nil, false, err
	}
	r.Resolved = resolved != 0
	if r.Status == "failed" || r.Status == "timeout" || r.Status == "canceled" {
		return empty, nil, false, nil
	}
	comments, err := s.reviewComments(ctx, id, 200)
	if err != nil {
		return empty, nil, false, err
	}
	return r, comments, true, nil
}

// reviewPendingCount is the sidebar badge numerator: unresolved runs that carry
// at least one comment. Legacy used the same口径 (pendingFindings) so the badge
// only goes away after the member marks the run resolved.
func (s *Server) reviewPendingCount(ctx context.Context, repoIDs []string) (int64, error) {
	if len(repoIDs) == 0 {
		return 0, nil
	}
	ph, args := inClause(repoIDs)
	q := `SELECT COUNT(*) FROM code_review_runs
		WHERE repo_id IN (` + ph + `) AND status NOT IN ('failed','timeout','canceled')
		AND COALESCE(comments_count,0) > 0 AND COALESCE(resolved,0) = 0`
	var n int64
	if err := s.st.DB.QueryRowContext(ctx, s.rebind(q), args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (s *Server) reviewComments(ctx context.Context, runID int64, limit int) ([]reviewCommentRow, error) {
	q := `SELECT id, idx, path, COALESCE(start_line,0), COALESCE(end_line,0), COALESCE(content,''),
		COALESCE(existing_code,''), COALESCE(suggestion_code,''), COALESCE(thinking,''),
		COALESCE(truncated,0), COALESCE(dismissed,0), COALESCE(dismiss_reason,''), COALESCE(dismissed_by,'')
		FROM code_review_comments WHERE run_id = ? ORDER BY idx LIMIT ?`
	rows, err := s.st.DB.QueryContext(ctx, s.rebind(q), runID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []reviewCommentRow
	for rows.Next() {
		var c reviewCommentRow
		var truncated, dismissed int64
		if err := rows.Scan(&c.ID, &c.Idx, &c.Path, &c.StartLine, &c.EndLine, &c.Content,
			&c.ExistingCode, &c.Suggestion, &c.Thinking, &truncated, &dismissed, &c.DismissReason, &c.DismissedBy); err != nil {
			return nil, err
		}
		c.Truncated = truncated != 0
		c.Dismissed = dismissed != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Server) resolveReviewRun(ctx context.Context, repoIDs []string, id int64, resolved bool, by, at string) (bool, error) {
	if len(repoIDs) == 0 {
		return false, nil
	}
	ph, args := inClause(repoIDs)
	var q string
	if resolved {
		q = `UPDATE code_review_runs SET resolved = 1, resolved_at = ?, resolved_by = ?
			WHERE id = ? AND repo_id IN (` + ph + `)`
		args = append([]any{at, by, id}, args...)
	} else {
		q = `UPDATE code_review_runs SET resolved = 0, resolved_at = NULL, resolved_by = NULL
			WHERE id = ? AND repo_id IN (` + ph + `)`
		args = append([]any{id}, args...)
	}
	res, err := s.exec(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Server) dismissReviewComment(ctx context.Context, repoIDs []string, id int64, dismissed bool, reason, by, at string) (bool, error) {
	if len(repoIDs) == 0 {
		return false, nil
	}
	ph, args := inClause(repoIDs)
	q := `UPDATE code_review_comments SET dismissed = ?, dismissed_at = ?, dismissed_by = ?, dismiss_reason = ?
		WHERE id = ? AND run_id IN (SELECT id FROM code_review_runs WHERE repo_id IN (` + ph + `))`
	newArgs := append([]any{boolToInt(dismissed), at, by, nullStr(reason), id}, args...)
	res, err := s.exec(ctx, q, newArgs...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- small helpers --------------------------------------------------------

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
