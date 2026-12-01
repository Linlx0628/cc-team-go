package production

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
)

// Alert kinds (legacy production_alerts.kind).
const (
	AlertIdleBurn         = "idle_burn"
	AlertErrorLoop        = "error_loop"
	AlertEditFailureBurst = "edit_failure_burst"
)

var alertKindLabels = map[string]string{
	AlertIdleBurn:         "空转消耗",
	AlertErrorLoop:        "错误循环",
	AlertEditFailureBurst: "失败爆发",
}

// Alert is one production-quality alert row.
type Alert struct {
	ID         int64  `json:"id"`
	Time       string `json:"time"`
	UserKey    string `json:"user_key"`
	UserName   string `json:"user_name"`
	Kind       string `json:"kind"`
	Detail     string `json:"detail"`
	Seen       bool   `json:"seen"`
	KindLabel  string `json:"kindLabel"`
	DetailText string `json:"detailText"`
}

// ScanAlerts evaluates the three alert rules and persists newly fired alerts.
func (s *Service) ScanAlerts(ctx context.Context) ([]Alert, error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return nil, err
	}
	t := settings.Alerts
	now := s.Now()
	today := biztime.Date(now)
	hourPrefix := now.Format("15") + ":"

	type candidate struct {
		key, name, detail string
		kind              string
		cooldown          time.Duration
	}
	var candidates []candidate

	// 1) Idle burn: current-hour output above threshold with no recent file edit.
	q := `SELECT user_key, SUM(output_tokens)
		FROM usage_daily_hourly WHERE date = ? AND hour LIKE ? GROUP BY user_key HAVING SUM(output_tokens) >= ?`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), today, hourPrefix+"%", t.IdleHourTokens)
	if err != nil {
		return nil, fmt.Errorf("production: idle scan: %w", err)
	}
	idleRows := [][3]any{}
	for rs.Next() {
		var key string
		var tokens int64
		if err := rs.Scan(&key, &tokens); err != nil {
			rs.Close()
			return nil, fmt.Errorf("production: idle scan row: %w", err)
		}
		if strings.HasPrefix(key, "jx-review-") {
			continue
		}
		idleRows = append(idleRows, [3]any{key, s.userName(ctx, key), tokens})
	}
	rs.Close()
	windowStart := now.Add(-60 * time.Minute).UTC().Format(time.RFC3339)
	for _, row := range idleRows {
		key := row[0].(string)
		name := row[1].(string)
		tokens := row[2].(int64)
		edits, err := s.countFileEvents(ctx, key, windowStart, now.UTC().Format(time.RFC3339), nil)
		if err != nil {
			return nil, err
		}
		if edits > 0 {
			continue
		}
		hourKey := now.Format("15") + ":00"
		if !s.beginEpisode(key, hourKey, now, time.Duration(t.IdleEpisodeTTLMinutes)*time.Minute) {
			continue
		}
		if !s.allowCooldown(key+":"+AlertIdleBurn, now, time.Duration(t.CooldownMinutes)*time.Minute) {
			continue
		}
		detail, _ := json.Marshal(map[string]any{"hour": hourKey, "output_tokens": tokens})
		candidates = append(candidates, candidate{
			key: key, name: name, kind: AlertIdleBurn, detail: string(detail),
			cooldown: time.Duration(t.CooldownMinutes) * time.Minute,
		})
	}

	// 2) Error loop: the same error kind repeated inside the loop window.
	loopStart := now.Add(-time.Duration(t.LoopWindowMinutes) * time.Minute).UTC().Format(time.RFC3339)
	q = `SELECT user_key, COALESCE(MAX(user_name), ''), error_kind, COUNT(*)
		FROM tool_events WHERE time >= ? AND time < ? AND outcome = 'error' AND error_kind IS NOT NULL AND error_kind <> ''
		AND error_kind NOT IN ('tool_error') GROUP BY user_key, error_kind HAVING COUNT(*) >= ?`
	rs, err = s.db.QueryContext(ctx, s.d.Rebind(q), loopStart, now.UTC().Format(time.RFC3339), t.LoopCount)
	if err != nil {
		return nil, fmt.Errorf("production: error loop scan: %w", err)
	}
	loopRows := [][3]any{}
	for rs.Next() {
		var key, name, kind string
		var count int64
		if err := rs.Scan(&key, &name, &kind, &count); err != nil {
			rs.Close()
			return nil, fmt.Errorf("production: error loop row: %w", err)
		}
		loopRows = append(loopRows, [3]any{key, name, kind + "|" + fmt.Sprint(count)})
	}
	rs.Close()
	for _, row := range loopRows {
		key := row[0].(string)
		name := row[1].(string)
		parts := strings.SplitN(row[2].(string), "|", 2)
		kind := parts[0]
		count := parts[1]
		success, err := s.countFileEvents(ctx, key, loopStart, now.UTC().Format(time.RFC3339), []string{"ok"})
		if err != nil {
			return nil, err
		}
		if success > 0 {
			continue
		}
		if !s.allowCooldown(key+":"+AlertErrorLoop+":"+kind, now, time.Duration(t.ErrorLoopCooldownMinutes)*time.Minute) {
			continue
		}
		detail, _ := json.Marshal(map[string]any{"window_minutes": t.LoopWindowMinutes, "error_kind": kind, "count": count})
		candidates = append(candidates, candidate{
			key: key, name: name, kind: AlertErrorLoop, detail: string(detail),
			cooldown: time.Duration(t.ErrorLoopCooldownMinutes) * time.Minute,
		})
	}

	// 3) Edit-failure burst: many edits with a high failure rate.
	burstStart := now.Add(-time.Duration(t.BurstWindowMinutes) * time.Minute).UTC().Format(time.RFC3339)
	toolSQL, toolArgs := fileToolPredicate()
	q = `SELECT user_key, COALESCE(MAX(user_name), ''), COUNT(*),
		SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END)
		FROM tool_events WHERE time >= ? AND ` + toolSQL + `
		GROUP BY user_key HAVING COUNT(*) >= ? AND SUM(CASE WHEN outcome = 'error' THEN 1 ELSE 0 END) * 1.0 / COUNT(*) > ?`
	args := append([]any{burstStart}, toolArgs...)
	args = append(args, t.BurstMinEdits, t.BurstFailRate)
	rs, err = s.db.QueryContext(ctx, s.d.Rebind(q), args...)
	if err != nil {
		return nil, fmt.Errorf("production: burst scan: %w", err)
	}
	burstRows := [][3]any{}
	for rs.Next() {
		var key, name string
		var calls, errs int64
		if err := rs.Scan(&key, &name, &calls, &errs); err != nil {
			rs.Close()
			return nil, fmt.Errorf("production: burst row: %w", err)
		}
		burstRows = append(burstRows, [3]any{key, name, fmt.Sprintf("%d|%d", calls, errs)})
	}
	rs.Close()
	for _, row := range burstRows {
		key := row[0].(string)
		name := row[1].(string)
		parts := strings.SplitN(row[2].(string), "|", 2)
		var calls, errs int64
		fmt.Sscan(parts[0], &calls)
		fmt.Sscan(parts[1], &errs)
		if !s.allowCooldown(key+":"+AlertEditFailureBurst, now, time.Duration(t.CooldownMinutes)*time.Minute) {
			continue
		}
		rate := float64(errs) / float64(calls)
		detail, _ := json.Marshal(map[string]any{
			"window_minutes": t.BurstWindowMinutes, "edits": calls, "errors": errs, "fail_rate": rate,
		})
		candidates = append(candidates, candidate{
			key: key, name: name, kind: AlertEditFailureBurst, detail: string(detail),
			cooldown: time.Duration(t.CooldownMinutes) * time.Minute,
		})
	}

	fired := []Alert{}
	for _, c := range candidates {
		ts := now.UTC().Format(time.RFC3339)
		res, err := s.db.ExecContext(ctx, s.d.Rebind(`INSERT INTO production_alerts (time, user_key, user_name, kind, detail, seen)
			VALUES (?, ?, ?, ?, ?, 0)`), ts, c.key, nullString(c.name), c.kind, c.detail)
		if err != nil {
			return fired, fmt.Errorf("production: insert alert: %w", err)
		}
		id, _ := res.LastInsertId()
		fired = append(fired, alertFromRow(id, ts, c.key, c.name, c.kind, c.detail, false))
		s.log.Info("production alert", "kind", c.kind, "user", c.key)
	}
	return fired, nil
}

func alertFromRow(id int64, ts, key, name, kind, detail string, seen bool) Alert {
	return Alert{
		ID: id, Time: ts, UserKey: key, UserName: name, Kind: kind, Detail: detail, Seen: seen,
		KindLabel: alertKindLabels[kind], DetailText: alertDetailText(kind, detail),
	}
}

// alertDetailText renders the stored JSON detail into a human sentence.
func alertDetailText(kind, detail string) string {
	var payload map[string]any
	if json.Unmarshal([]byte(detail), &payload) != nil {
		return detail
	}
	num := func(key string) int64 {
		switch v := payload[key].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		}
		return 0
	}
	switch kind {
	case AlertIdleBurn:
		return fmt.Sprintf("当前小时输出 %d tokens，60 分钟内无文件编辑", num("output_tokens"))
	case AlertErrorLoop:
		return fmt.Sprintf("%d 分钟内同一错误类型出现 %d 次（%v）", num("window_minutes"), num("count"), payload["error_kind"])
	case AlertEditFailureBurst:
		return fmt.Sprintf("%d 分钟内编辑 %d 次，失败率 %d%%", num("window_minutes"), num("edits"), num("fail_rate")*100)
	}
	return detail
}

// countFileEvents counts file-tool calls for a member in a UTC time window,
// optionally filtered by outcome.
func (s *Service) countFileEvents(ctx context.Context, userKey, start, end string, outcome []string) (int64, error) {
	toolSQL, toolArgs := fileToolPredicate()
	q := `SELECT COUNT(*) FROM tool_events WHERE user_key = ? AND time >= ? AND time < ? AND ` + toolSQL
	args := []any{userKey, start, end}
	args = append(args, toolArgs...)
	if len(outcome) > 0 {
		ph := make([]string, len(outcome))
		for i, o := range outcome {
			ph[i] = "?"
			args = append(args, o)
		}
		q += " AND outcome IN (" + strings.Join(ph, ",") + ")"
	}
	var n int64
	if err := s.db.QueryRowContext(ctx, s.d.Rebind(q), args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("production: count file events: %w", err)
	}
	return n, nil
}

// fileToolPredicate returns "tool IN (?,...)" and its arguments.
func fileToolPredicate() (string, []any) {
	ph := make([]string, len(DefaultFileTools))
	args := make([]any, len(DefaultFileTools))
	for i, tool := range DefaultFileTools {
		ph[i] = "?"
		args[i] = tool
	}
	return "tool IN (" + strings.Join(ph, ",") + ")", args
}

// beginEpisode implements the idle-alert episode state machine: the same hour
// only alerts once; a new hour (or TTL expiry) opens a fresh episode.
func (s *Service) beginEpisode(key, hour string, now time.Time, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep := s.episodes[key]
	if ep != nil {
		if ep.hour == hour {
			ep.lastSeen = now
			return false
		}
		if now.Sub(ep.lastSeen) < ttl {
			return false
		}
	}
	s.episodes[key] = &idleEpisode{hour: hour, lastSeen: now}
	return true
}

// allowCooldown reports whether an alert key may fire again.
func (s *Service) allowCooldown(key string, now time.Time, cooldown time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if until, ok := s.cooldown[key]; ok && now.Before(until) {
		return false
	}
	s.cooldown[key] = now.Add(cooldown)
	return true
}

// Alerts lists alerts in a Beijing-date range, newest first.
func (s *Service) Alerts(ctx context.Context, from, to string, limit int) ([]Alert, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	day := s.dayExpr()
	q := fmt.Sprintf(`SELECT id, time, COALESCE(user_key, ''), COALESCE(user_name, ''), COALESCE(kind, ''), COALESCE(detail, ''), seen
		FROM production_alerts WHERE %s >= ? AND %s <= ?
		ORDER BY time DESC LIMIT ?`, day, day)
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to, limit)
	if err != nil {
		return nil, fmt.Errorf("production: alerts query: %w", err)
	}
	defer rs.Close()
	rows := []Alert{}
	for rs.Next() {
		var id int64
		var ts, key, name, kind, detail string
		var seen int64
		if err := rs.Scan(&id, &ts, &key, &name, &kind, &detail, &seen); err != nil {
			return nil, fmt.Errorf("production: alerts scan: %w", err)
		}
		rows = append(rows, alertFromRow(id, ts, key, name, kind, detail, seen != 0))
	}
	return rows, nil
}

// UnreadIdle counts unseen idle-burn alerts (dashboard badge).
func (s *Service) UnreadIdle(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT COUNT(*) FROM production_alerts WHERE kind = ? AND seen = 0`), AlertIdleBurn).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("production: unread alerts: %w", err)
	}
	return n, nil
}

// AlertCounts returns the unseen alert count per member for the range.
func (s *Service) AlertCounts(ctx context.Context, from, to string) (map[string]int64, error) {
	day := s.dayExpr()
	q := fmt.Sprintf(`SELECT COALESCE(user_key, ''), COUNT(*) FROM production_alerts
		WHERE seen = 0 AND %s >= ? AND %s <= ? GROUP BY user_key`, day, day)
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return nil, fmt.Errorf("production: alert counts: %w", err)
	}
	defer rs.Close()
	out := map[string]int64{}
	for rs.Next() {
		var key string
		var n int64
		if err := rs.Scan(&key, &n); err != nil {
			return nil, fmt.Errorf("production: alert counts row: %w", err)
		}
		out[key] = n
	}
	return out, nil
}

// MarkSeen marks one alert (id > 0) or every alert (id == 0) as seen and
// reports whether anything changed.
func (s *Service) MarkSeen(ctx context.Context, id int64) (bool, error) {
	var res sql.Result
	var err error
	if id > 0 {
		res, err = s.db.ExecContext(ctx, s.d.Rebind(`UPDATE production_alerts SET seen = 1 WHERE id = ? AND seen = 0`), id)
	} else {
		res, err = s.db.ExecContext(ctx, s.d.Rebind(`UPDATE production_alerts SET seen = 1 WHERE seen = 0`))
	}
	if err != nil {
		return false, fmt.Errorf("production: mark alert seen: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Prune deletes production data older than days (Beijing days).
func (s *Service) Prune(ctx context.Context, days int) (map[string]int64, error) {
	if days <= 0 {
		days = DefaultRetentionDays
	}
	cutoff := s.Now().AddDate(0, 0, -days).UTC().Format(time.RFC3339)
	out := map[string]int64{}
	res, err := s.db.ExecContext(ctx, s.d.Rebind(`DELETE FROM tool_events WHERE time < ?`), cutoff)
	if err != nil {
		return nil, fmt.Errorf("production: prune tool events: %w", err)
	}
	out["tool_events"], _ = res.RowsAffected()
	res, err = s.db.ExecContext(ctx, s.d.Rebind(`DELETE FROM production_alerts WHERE time < ?`), cutoff)
	if err != nil {
		return out, fmt.Errorf("production: prune alerts: %w", err)
	}
	out["production_alerts"], _ = res.RowsAffected()

	s.mu.Lock()
	for key, ep := range s.episodes {
		if s.Now().Sub(ep.lastSeen) > 24*time.Hour {
			delete(s.episodes, key)
		}
	}
	s.mu.Unlock()
	return out, nil
}

// sortAlerts is kept for deterministic test output.
func sortAlerts(rows []Alert) {
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID > rows[j].ID })
}
