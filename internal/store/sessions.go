package store

// sessions.go —— 「会话使用情况」端点的只读查询。
//
// 三个数据源与旧 Node 版（lib/db.mjs 的 sessionRows / usageTotalsByUser，
// production.mjs 的 sessionToolStats / clusterSessions）保持同一口径：
//   · usage_session  —— 按 (user_key, session, profile) 聚合 token / 缓存；
//   · tool_events    —— 按 (user_key, session) 聚合工具调用、错误、编辑与净产出；
//   · usage_daily    —— 窗口内的原始总量，用作「已归属率」的分母。
//
// 时间窗一律按北京日期：usage_session.date / usage_daily.date 本身就是北京日期串，
// tool_events.time 是 UTC RFC3339，这里换算成 [from 00:00, to+1 00:00) 的 UTC 边界，
// 与 production.utcBounds 完全一致。
//
// 文件工具谓词（codeFile）跟着旧版 SQL 走：tool 落在文件工具集合内且 ext 不属于
// 文档扩展名。Go 落库的 ext 是小写无点形式，所以这里按无点比较。

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
)

// SessionScope narrows a sessions query. From/To are inclusive Beijing dates.
// UserKeys limits to specific raw keys (nil means all). ProfileWhere/ProfileBinds
// carry the admin profile/protocol filter verbatim ("" means all profiles).
type SessionScope struct {
	From, To     string
	UserKeys     []string
	ProfileWhere string
	ProfileBinds []any
	// FileTools / DocExts feed the code-file predicate; both are lower-case,
	// DocExts without a leading dot. Empty FileTools yields no file rows.
	FileTools []string
	DocExts   []string
}

// SessionUsageRow is one (user, session, profile) aggregate from usage_session.
type SessionUsageRow struct {
	UserKey       string
	Session       string
	Profile       string
	Input         int64
	Output        int64
	Requests      int64
	CacheCreation int64
	CacheRead     int64
	Client        string
	HasClient     bool
	FirstSeen     string
	LastSeen      string
	Days          int64
}

// SessionToolStat is one (user, session) aggregate from tool_events.
type SessionToolStat struct {
	UserKey   string
	Session   string
	ToolCalls int64
	Edits     int64
	LinesAdd  int64
	LinesDel  int64
	Files     int64
	Errors    int64
	FirstTime string
	LastTime  string
}

// SessionFileRow is one (user, session, file) code-edit aggregate. Path is the
// raw file_path; project labelling cleans it.
type SessionFileRow struct {
	UserKey  string
	Session  string
	Path     string
	LinesAdd int64
	LinesDel int64
}

// UsageTotalRow is one user's raw usage_daily total in the window.
type UsageTotalRow struct {
	UserKey  string
	Tokens   int64
	Requests int64
}

// sessionBounds converts inclusive Beijing dates into the UTC [start, end)
// bounds used by tool_events.time.
func sessionBounds(from, to string) (string, string, error) {
	start, err := biztime.ParseDate(from)
	if err != nil {
		return "", "", fmt.Errorf("invalid from date %q", from)
	}
	end, err := biztime.ParseDate(to)
	if err != nil {
		return "", "", fmt.Errorf("invalid to date %q", to)
	}
	return start.UTC().Format(time.RFC3339), end.AddDate(0, 0, 1).UTC().Format(time.RFC3339), nil
}

// sessionScopeWhere builds the shared user/profile predicate and its binds.
func sessionScopeWhere(scope SessionScope) (string, []any) {
	parts := make([]string, 0, 3)
	binds := make([]any, 0, len(scope.UserKeys)+len(scope.ProfileBinds))
	if len(scope.UserKeys) > 0 {
		ph := make([]string, len(scope.UserKeys))
		for i, k := range scope.UserKeys {
			ph[i] = "?"
			binds = append(binds, k)
		}
		parts = append(parts, "user_key IN ("+strings.Join(ph, ",")+")")
	}
	if scope.ProfileWhere != "" {
		parts = append(parts, scope.ProfileWhere)
		binds = append(binds, scope.ProfileBinds...)
	}
	return strings.Join(parts, " AND "), binds
}

// codeFilePredicate returns the legacy codeFileSql predicate and its binds.
// It is parenthesised so it can be embedded five times in one SELECT.
func codeFilePredicate(scope SessionScope) (string, []any) {
	if len(scope.FileTools) == 0 {
		return "1=0", nil
	}
	toolPH := make([]string, len(scope.FileTools))
	args := make([]any, 0, len(scope.FileTools)+len(scope.DocExts))
	for i, t := range scope.FileTools {
		toolPH[i] = "?"
		args = append(args, strings.ToLower(t))
	}
	pred := "LOWER(tool) IN (" + strings.Join(toolPH, ",") + ")"
	if len(scope.DocExts) > 0 {
		docPH := make([]string, len(scope.DocExts))
		for i, ext := range scope.DocExts {
			docPH[i] = "?"
			args = append(args, strings.ToLower(ext))
		}
		pred += " AND (ext IS NULL OR LOWER(ext) NOT IN (" + strings.Join(docPH, ",") + "))"
	}
	return "(" + pred + ")", args
}

// SessionUsageRows returns usage_session aggregates grouped by
// (user_key, session, profile), exactly like the legacy sessionRows statement.
func (s *Store) SessionUsageRows(ctx context.Context, scope SessionScope) ([]SessionUsageRow, error) {
	where, binds := sessionScopeWhere(scope)
	q := `SELECT user_key, session,
		COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(requests),0), COALESCE(SUM(cache_creation),0),
		COALESCE(SUM(cache_read),0),
		MIN(client), MIN(first_seen), MAX(last_seen), COUNT(DISTINCT date)
		FROM usage_session WHERE date BETWEEN ? AND ?`
	args := []any{scope.From, scope.To}
	if where != "" {
		q += " AND " + where
		args = append(args, binds...)
	}
	q += " GROUP BY user_key, session ORDER BY MAX(last_seen) DESC, user_key, session"

	rows, err := s.DB.QueryContext(ctx, s.D.Rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("store: session usage query: %w", err)
	}
	defer rows.Close()

	out := make([]SessionUsageRow, 0, 64)
	for rows.Next() {
		var r SessionUsageRow
		var client sql.NullString
		if err := rows.Scan(&r.UserKey, &r.Session, &r.Input, &r.Output,
			&r.Requests, &r.CacheCreation, &r.CacheRead, &client,
			&r.FirstSeen, &r.LastSeen, &r.Days); err != nil {
			return nil, fmt.Errorf("store: session usage scan: %w", err)
		}
		if client.Valid {
			r.Client, r.HasClient = client.String, true
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: session usage rows: %w", err)
	}
	return out, nil
}

// SessionToolStats returns tool_events aggregates grouped by (user_key, session).
// The failure-rate denominator is every tool call, not just file edits — the
// most visible failures are commands and searches that never touch a file.
func (s *Store) SessionToolStats(ctx context.Context, scope SessionScope) ([]SessionToolStat, error) {
	pred, predArgs := codeFilePredicate(scope)
	start, end, err := sessionBounds(scope.From, scope.To)
	if err != nil {
		return nil, err
	}
	where, whereBinds := sessionScopeWhere(scope)
	q := `SELECT user_key, session, COUNT(*),
		COALESCE(SUM(CASE WHEN ` + pred + ` THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN ` + pred + ` THEN lines_add ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN ` + pred + ` THEN lines_del ELSE 0 END),0),
		COUNT(DISTINCT CASE WHEN ` + pred + ` THEN file_path END),
		COALESCE(SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END),0),
		MIN(time), MAX(time)
		FROM tool_events WHERE time >= ? AND time < ?`
	args := make([]any, 0, len(predArgs)*4+2+len(whereBinds))
	// 四个带 codeFile 谓词的聚合（edits / lines_add / lines_del / files）。
	for i := 0; i < 4; i++ {
		args = append(args, predArgs...)
	}
	args = append(args, start, end)
	if where != "" {
		q += " AND " + where
		args = append(args, whereBinds...)
	}
	q += " GROUP BY user_key, session"

	rows, err := s.DB.QueryContext(ctx, s.D.Rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("store: session tool stats query: %w", err)
	}
	defer rows.Close()

	out := make([]SessionToolStat, 0, 64)
	for rows.Next() {
		var r SessionToolStat
		if err := rows.Scan(&r.UserKey, &r.Session, &r.ToolCalls, &r.Edits,
			&r.LinesAdd, &r.LinesDel, &r.Files, &r.Errors, &r.FirstTime, &r.LastTime); err != nil {
			return nil, fmt.Errorf("store: session tool stats scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: session tool stats rows: %w", err)
	}
	return out, nil
}

// SessionFileRows returns code-file edit totals grouped by
// (user_key, session, file_path), the input to project labelling.
func (s *Store) SessionFileRows(ctx context.Context, scope SessionScope) ([]SessionFileRow, error) {
	pred, predArgs := codeFilePredicate(scope)
	start, end, err := sessionBounds(scope.From, scope.To)
	if err != nil {
		return nil, err
	}
	where, whereBinds := sessionScopeWhere(scope)
	q := `SELECT user_key, COALESCE(session,''), file_path,
		COALESCE(SUM(lines_add),0), COALESCE(SUM(lines_del),0)
		FROM tool_events WHERE time >= ? AND time < ? AND file_path IS NOT NULL AND file_path <> '' AND ` + pred
	args := []any{start, end}
	args = append(args, predArgs...)
	if where != "" {
		q += " AND " + where
		args = append(args, whereBinds...)
	}
	q += " GROUP BY user_key, session, file_path"

	rows, err := s.DB.QueryContext(ctx, s.D.Rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("store: session file query: %w", err)
	}
	defer rows.Close()

	out := make([]SessionFileRow, 0, 64)
	for rows.Next() {
		var r SessionFileRow
		if err := rows.Scan(&r.UserKey, &r.Session, &r.Path, &r.LinesAdd, &r.LinesDel); err != nil {
			return nil, fmt.Errorf("store: session file scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: session file rows: %w", err)
	}
	return out, nil
}

// UsageTotalsByUser returns raw usage_daily totals per user for the window.
func (s *Store) UsageTotalsByUser(ctx context.Context, scope SessionScope) ([]UsageTotalRow, error) {
	where, binds := sessionScopeWhere(scope)
	q := `SELECT user_key, COALESCE(SUM(input_tokens + output_tokens),0),
		COALESCE(SUM(requests),0)
		FROM usage_daily WHERE date BETWEEN ? AND ?`
	args := []any{scope.From, scope.To}
	if where != "" {
		q += " AND " + where
		args = append(args, binds...)
	}
	q += " GROUP BY user_key ORDER BY user_key"

	rows, err := s.DB.QueryContext(ctx, s.D.Rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("store: usage totals query: %w", err)
	}
	defer rows.Close()

	out := make([]UsageTotalRow, 0, 16)
	for rows.Next() {
		var r UsageTotalRow
		if err := rows.Scan(&r.UserKey, &r.Tokens, &r.Requests); err != nil {
			return nil, fmt.Errorf("store: usage totals scan: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: usage totals rows: %w", err)
	}
	return out, nil
}
