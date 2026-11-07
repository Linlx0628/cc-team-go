package store

import (
	"context"
	"database/sql"
	"time"
)

// --- quota daily operations (admin bonus / baseline reset) -----------------

// QuotaDailyOps is one (pool, user, day) adjustment row. Bonus and
// ResetBaseline are absolute values, not deltas (the old server upserted them
// with excluded values).
type QuotaDailyOps struct {
	Pool          string `json:"pool"`
	UserKey       string `json:"userKey"`
	Date          string `json:"date"`
	Bonus         int64  `json:"bonus"`
	ResetBaseline int64  `json:"resetBaseline"`
	ResetTime     string `json:"resetTime"`
	UpdatedAt     string `json:"updatedAt"`
}

// UpsertQuotaDailyOps writes the given rows, overwriting every column.
func (s *Store) UpsertQuotaDailyOps(ctx context.Context, ops []QuotaDailyOps) error {
	if len(ops) == 0 {
		return nil
	}
	t := upsertTable{
		name: "quota_daily_ops",
		cols: []string{"pool", "user_key", "date", "bonus", "reset_baseline", "reset_time", "updated_at"},
		pk:   []string{"pool", "user_key", "date"},
		updates: []string{
			"bonus = {x}bonus",
			"reset_baseline = {x}reset_baseline",
			"reset_time = {x}reset_time",
			"updated_at = {x}updated_at",
		},
	}
	rows := make([][]any, 0, len(ops))
	for _, o := range ops {
		rows = append(rows, []any{o.Pool, o.UserKey, o.Date, o.Bonus, o.ResetBaseline, nullStr(o.ResetTime), nullStr(o.UpdatedAt)})
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return s.execUpsert(ctx, tx, t, rows)
	})
}

// GetQuotaDailyOps reads one quota operation row.
func (s *Store) GetQuotaDailyOps(ctx context.Context, pool, userKey, date string) (QuotaDailyOps, bool, error) {
	q := s.rebind(`SELECT pool, user_key, date, bonus, reset_baseline, COALESCE(reset_time,''), COALESCE(updated_at,'')
		FROM quota_daily_ops WHERE pool = ? AND user_key = ? AND date = ?`)
	var o QuotaDailyOps
	err := s.DB.QueryRowContext(ctx, q, pool, userKey, date).Scan(&o.Pool, &o.UserKey, &o.Date, &o.Bonus, &o.ResetBaseline, &o.ResetTime, &o.UpdatedAt)
	if err == sql.ErrNoRows {
		return QuotaDailyOps{}, false, nil
	}
	return o, err == nil, err
}

// --- daily check-ins -------------------------------------------------------

// CheckIn is one user sign-in for a day. The table has no id column, so
// inserting the same (user_key, date) twice is a no-op.
type CheckIn struct {
	UserKey   string `json:"userKey"`
	Date      string `json:"date"`
	Amount    int64  `json:"amount"`
	Pools     string `json:"pools"`
	CreatedAt string `json:"createdAt"`
}

// CreateCheckIn inserts a check-in and reports whether it was new.
func (s *Store) CreateCheckIn(ctx context.Context, c CheckIn) (bool, error) {
	if c.CreatedAt == "" {
		c.CreatedAt = isoMillis(time.Now())
	}
	if c.Pools == "" {
		c.Pools = "[]"
	}
	var q string
	if s.dialectName() == "mysql" {
		q = "INSERT IGNORE INTO check_ins (user_key, date, amount, pools, created_at) VALUES (?, ?, ?, ?, ?)"
	} else {
		q = "INSERT INTO check_ins (user_key, date, amount, pools, created_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT (user_key, date) DO NOTHING"
	}
	q = s.rebind(q)
	var created bool
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, q, c.UserKey, c.Date, c.Amount, c.Pools, c.CreatedAt)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		created = n > 0
		return err
	})
	return created, err
}

// GetCheckIn reads one check-in row.
func (s *Store) GetCheckIn(ctx context.Context, userKey, date string) (CheckIn, bool, error) {
	q := s.rebind(`SELECT user_key, date, amount, pools, COALESCE(created_at,'') FROM check_ins WHERE user_key = ? AND date = ?`)
	var c CheckIn
	err := s.DB.QueryRowContext(ctx, q, userKey, date).Scan(&c.UserKey, &c.Date, &c.Amount, &c.Pools, &c.CreatedAt)
	if err == sql.ErrNoRows {
		return CheckIn{}, false, nil
	}
	return c, err == nil, err
}

// ListCheckIns lists check-ins for one user in an inclusive date range.
func (s *Store) ListCheckIns(ctx context.Context, userKey, from, to string) ([]CheckIn, error) {
	w := &whereBuilder{}
	w.add("user_key = ?", userKey)
	if from != "" {
		w.add("date >= ?", from)
	}
	if to != "" {
		w.add("date <= ?", to)
	}
	q := w.query(`SELECT user_key, date, amount, pools, COALESCE(created_at,'') FROM check_ins`) + ` ORDER BY date DESC`
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CheckIn
	for rows.Next() {
		var c CheckIn
		if err := rows.Scan(&c.UserKey, &c.Date, &c.Amount, &c.Pools, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PointCheckIn is one points sign-in for a day (idempotent per day).
type PointCheckIn struct {
	UserKey               string `json:"userKey"`
	Date                  string `json:"date"`
	Points                int64  `json:"points"`
	BillingWeightedTokens int64  `json:"billingWeightedTokens"`
	CreatedAt             string `json:"createdAt"`
}

// CreatePointCheckIn inserts a point check-in and reports whether it was new.
func (s *Store) CreatePointCheckIn(ctx context.Context, c PointCheckIn) (bool, error) {
	if c.CreatedAt == "" {
		c.CreatedAt = isoMillis(time.Now())
	}
	var q string
	if s.dialectName() == "mysql" {
		q = "INSERT IGNORE INTO point_check_ins (user_key, date, points, billing_weighted_tokens, created_at) VALUES (?, ?, ?, ?, ?)"
	} else {
		q = "INSERT INTO point_check_ins (user_key, date, points, billing_weighted_tokens, created_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT (user_key, date) DO NOTHING"
	}
	q = s.rebind(q)
	var created bool
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, q, c.UserKey, c.Date, c.Points, c.BillingWeightedTokens, c.CreatedAt)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		created = n > 0
		return err
	})
	return created, err
}

// GetPointCheckIn reads one point check-in row.
func (s *Store) GetPointCheckIn(ctx context.Context, userKey, date string) (PointCheckIn, bool, error) {
	q := s.rebind(`SELECT user_key, date, points, billing_weighted_tokens, COALESCE(created_at,'')
		FROM point_check_ins WHERE user_key = ? AND date = ?`)
	var c PointCheckIn
	err := s.DB.QueryRowContext(ctx, q, userKey, date).Scan(&c.UserKey, &c.Date, &c.Points, &c.BillingWeightedTokens, &c.CreatedAt)
	if err == sql.ErrNoRows {
		return PointCheckIn{}, false, nil
	}
	return c, err == nil, err
}

// --- point grants ----------------------------------------------------------

// PointGrant is an admin-granted points batch with a validity window.
type PointGrant struct {
	ID        int64  `json:"id"`
	UserKey   string `json:"userKey"`
	Points    int64  `json:"points"`
	StartsAt  string `json:"startsAt"`
	ExpiresAt string `json:"expiresAt"`
	Note      string `json:"note"`
	CreatedAt string `json:"createdAt"`
	CreatedBy string `json:"createdBy"`
	RevokedAt string `json:"revokedAt"`
}

// CreatePointGrant inserts a grant and returns its generated id.
func (s *Store) CreatePointGrant(ctx context.Context, g PointGrant) (int64, error) {
	if g.CreatedAt == "" {
		g.CreatedAt = isoMillis(time.Now())
	}
	cols := "(user_key, points, starts_at, expires_at, note, created_at, created_by)"
	args := []any{g.UserKey, g.Points, g.StartsAt, g.ExpiresAt, nullStr(g.Note), g.CreatedAt, nullStr(g.CreatedBy)}
	var id int64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if s.dialectName() == "postgres" {
			q := "INSERT INTO point_grants " + cols + " VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id"
			return tx.QueryRowContext(ctx, s.rebind(q), args...).Scan(&id)
		}
		q := s.rebind("INSERT INTO point_grants " + cols + " VALUES (?, ?, ?, ?, ?, ?, ?)")
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// PointGrantFilter selects grants for the admin list and the member balance.
type PointGrantFilter struct {
	UserKey string
	// ActiveAt (RFC3339) keeps only grants valid at that instant.
	ActiveAt string
	Limit    int
}

// ListPointGrants returns grants ordered newest first.
func (s *Store) ListPointGrants(ctx context.Context, f PointGrantFilter) ([]PointGrant, error) {
	w := &whereBuilder{}
	if f.UserKey != "" {
		w.add("user_key = ?", f.UserKey)
	}
	if f.ActiveAt != "" {
		w.add("revoked_at IS NULL")
		w.add("starts_at <= ?", f.ActiveAt)
		w.add("expires_at >= ?", f.ActiveAt)
	}
	limit := limitOrDefault(f.Limit)
	q := w.query(`SELECT id, user_key, points, COALESCE(starts_at,''), COALESCE(expires_at,''), COALESCE(note,''),
		COALESCE(created_at,''), COALESCE(created_by,''), COALESCE(revoked_at,'')
		FROM point_grants`) + ` ORDER BY id DESC LIMIT ` + itoa(limit)
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PointGrant
	for rows.Next() {
		var g PointGrant
		if err := rows.Scan(&g.ID, &g.UserKey, &g.Points, &g.StartsAt, &g.ExpiresAt, &g.Note, &g.CreatedAt, &g.CreatedBy, &g.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// SumActivePointGrants sums the grants valid at the given RFC3339 instant.
func (s *Store) SumActivePointGrants(ctx context.Context, userKey, at string) (int64, error) {
	q := s.rebind(`SELECT COALESCE(SUM(points),0) FROM point_grants
		WHERE user_key = ? AND revoked_at IS NULL AND starts_at <= ? AND expires_at >= ?`)
	var total int64
	err := s.DB.QueryRowContext(ctx, q, userKey, at, at).Scan(&total)
	return total, err
}

// RevokePointGrant marks a grant as revoked (idempotent).
func (s *Store) RevokePointGrant(ctx context.Context, id int64, revokedAt string) error {
	if revokedAt == "" {
		revokedAt = isoMillis(time.Now())
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.rebind(`UPDATE point_grants SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`), revokedAt, id)
		return err
	})
}

// --- point period operations (monthly/weekly baseline resets) --------------

// PointPeriodOps is one baseline reset for a points period.
type PointPeriodOps struct {
	UserKey               string `json:"userKey"`
	PeriodStart           string `json:"periodStart"`
	ResetBaselineWeighted int64  `json:"resetBaselineWeighted"`
	ResetAt               int64  `json:"resetAt"`
	UpdatedAt             int64  `json:"updatedAt"`
}

// UpsertPointPeriodOps overwrites the period baseline reset row.
func (s *Store) UpsertPointPeriodOps(ctx context.Context, ops []PointPeriodOps) error {
	if len(ops) == 0 {
		return nil
	}
	t := upsertTable{
		name: "point_period_ops",
		cols: []string{"user_key", "period_start", "reset_baseline_weighted", "reset_at", "updated_at"},
		pk:   []string{"user_key", "period_start"},
		updates: []string{
			"reset_baseline_weighted = {x}reset_baseline_weighted",
			"reset_at = {x}reset_at",
			"updated_at = {x}updated_at",
		},
	}
	rows := make([][]any, 0, len(ops))
	for _, o := range ops {
		rows = append(rows, []any{o.UserKey, o.PeriodStart, o.ResetBaselineWeighted, o.ResetAt, o.UpdatedAt})
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return s.execUpsert(ctx, tx, t, rows)
	})
}

// GetPointPeriodOps reads one period reset row.
func (s *Store) GetPointPeriodOps(ctx context.Context, userKey, periodStart string) (PointPeriodOps, bool, error) {
	q := s.rebind(`SELECT user_key, period_start, reset_baseline_weighted, reset_at, updated_at
		FROM point_period_ops WHERE user_key = ? AND period_start = ?`)
	var o PointPeriodOps
	err := s.DB.QueryRowContext(ctx, q, userKey, periodStart).Scan(&o.UserKey, &o.PeriodStart, &o.ResetBaselineWeighted, &o.ResetAt, &o.UpdatedAt)
	if err == sql.ErrNoRows {
		return PointPeriodOps{}, false, nil
	}
	return o, err == nil, err
}

// PointUsageTotals is an aggregated point_usage bucket range.
type PointUsageTotals struct {
	BillingWeightedTokens int64 `json:"billingWeightedTokens"`
	Requests              int64 `json:"requests"`
}

// SumPointUsage sums one granularity between two bucket_start values
// (inclusive; empty bounds mean unbounded).
func (s *Store) SumPointUsage(ctx context.Context, userKey, granularity, from, to string) (PointUsageTotals, error) {
	w := &whereBuilder{}
	w.add("user_key = ?", userKey)
	w.add("granularity = ?", granularity)
	if from != "" {
		w.add("bucket_start >= ?", from)
	}
	if to != "" {
		w.add("bucket_start <= ?", to)
	}
	q := w.query(`SELECT COALESCE(SUM(billing_weighted_tokens),0), COALESCE(SUM(requests),0) FROM point_usage`)
	var t PointUsageTotals
	err := s.DB.QueryRowContext(ctx, s.rebind(q), w.args...).Scan(&t.BillingWeightedTokens, &t.Requests)
	return t, err
}

// BillingFilter selects usage_daily rows for billing-weighted point caps.
type BillingFilter struct {
	Profile string
	UserKey string
	From    string
	To      string
}

// BillingUsage is a billing-weighted usage sum (usage_daily columns).
type BillingUsage struct {
	Used     int64 `json:"used"`
	Requests int64 `json:"requests"`
}

// BillingRange sums usage_daily.billing_weighted_tokens over a profile/user
// window. Profile caps in the legacy server read this column, not point_usage.
func (s *Store) BillingRange(ctx context.Context, f BillingFilter) (BillingUsage, error) {
	w := &whereBuilder{}
	if f.Profile != "" {
		w.add("profile = ?", f.Profile)
	}
	if f.UserKey != "" {
		w.add("user_key = ?", f.UserKey)
	}
	if f.From != "" {
		w.add("date >= ?", f.From)
	}
	if f.To != "" {
		w.add("date <= ?", f.To)
	}
	q := w.query(`SELECT COALESCE(SUM(billing_weighted_tokens),0), COALESCE(SUM(requests),0) FROM usage_daily`)
	var u BillingUsage
	err := s.DB.QueryRowContext(ctx, s.rebind(q), w.args...).Scan(&u.Used, &u.Requests)
	return u, err
}

// SumPointCheckInPoints sums point check-ins inside a date window.
func (s *Store) SumPointCheckInPoints(ctx context.Context, userKey, from, to string) (points, weighted int64, err error) {
	w := &whereBuilder{}
	w.add("user_key = ?", userKey)
	if from != "" {
		w.add("date >= ?", from)
	}
	if to != "" {
		w.add("date <= ?", to)
	}
	q := w.query(`SELECT COALESCE(SUM(points),0), COALESCE(SUM(billing_weighted_tokens),0) FROM point_check_ins`)
	err = s.DB.QueryRowContext(ctx, s.rebind(q), w.args...).Scan(&points, &weighted)
	return points, weighted, err
}

// --- quota requests --------------------------------------------------------

// QuotaRequest is a member request for extra quota.
type QuotaRequest struct {
	ID        int64  `json:"id"`
	UserKey   string `json:"userKey"`
	Username  string `json:"username"`
	Reason    string `json:"reason"`
	Amount    int64  `json:"amount"`
	Status    string `json:"status"`
	AdminNote string `json:"adminNote"`
	CreatedAt string `json:"createdAt"`
	HandledAt string `json:"handledAt"`
	Pool      string `json:"pool"`
}

// CreateQuotaRequest inserts a request and returns its id.
func (s *Store) CreateQuotaRequest(ctx context.Context, r QuotaRequest) (int64, error) {
	if r.CreatedAt == "" {
		r.CreatedAt = isoMillis(time.Now())
	}
	if r.Status == "" {
		r.Status = "pending"
	}
	cols := "(user_key, username, reason, amount, status, admin_note, created_at, handled_at, pool)"
	args := []any{r.UserKey, nullStr(r.Username), nullStr(r.Reason), nullInt64(r.Amount), r.Status, nullStr(r.AdminNote), r.CreatedAt, nullStr(r.HandledAt), nullStr(r.Pool)}
	var id int64
	err := s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if s.dialectName() == "postgres" {
			q := "INSERT INTO quota_requests " + cols + " VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id"
			return tx.QueryRowContext(ctx, s.rebind(q), args...).Scan(&id)
		}
		res, err := tx.ExecContext(ctx, s.rebind("INSERT INTO quota_requests "+cols+" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"), args...)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// ListQuotaRequests lists requests newest first, optionally by status.
func (s *Store) ListQuotaRequests(ctx context.Context, status string, limit int) ([]QuotaRequest, error) {
	w := &whereBuilder{}
	if status != "" {
		w.add("status = ?", status)
	}
	limit = limitOrDefault(limit)
	q := w.query(`SELECT id, user_key, COALESCE(username,''), COALESCE(reason,''), COALESCE(amount,0), status,
		COALESCE(admin_note,''), created_at, COALESCE(handled_at,''), COALESCE(pool,'')
		FROM quota_requests`) + ` ORDER BY id DESC LIMIT ` + itoa(limit)
	rows, err := s.DB.QueryContext(ctx, s.rebind(q), w.args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaRequest
	for rows.Next() {
		var r QuotaRequest
		if err := rows.Scan(&r.ID, &r.UserKey, &r.Username, &r.Reason, &r.Amount, &r.Status, &r.AdminNote, &r.CreatedAt, &r.HandledAt, &r.Pool); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateQuotaRequestStatus updates the handling state of a request.
func (s *Store) UpdateQuotaRequestStatus(ctx context.Context, id int64, status, adminNote, handledAt string) error {
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.rebind(`UPDATE quota_requests SET status = ?, admin_note = ?, handled_at = ? WHERE id = ?`),
			status, nullStr(adminNote), nullStr(handledAt), id)
		return err
	})
}

// --- audit log -------------------------------------------------------------

// AuditEntry is one admin/member action audit row.
type AuditEntry struct {
	Time     string `json:"time"`
	Actor    string `json:"actor"`
	Action   string `json:"action"`
	Target   string `json:"target"`
	Detail   string `json:"detail"`
	IP       string `json:"ip"`
	Category string `json:"category"`
}

// InsertAudit appends an audit row and trims the table to AuditKeep rows in the
// same transaction (legacy behaviour: every insert trims).
func (s *Store) InsertAudit(ctx context.Context, e AuditEntry) error {
	if e.Time == "" {
		e.Time = isoMillis(time.Now())
	}
	if e.Category == "" {
		e.Category = "admin"
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		q := s.rebind(`INSERT INTO audit_log (time, actor, action, target, detail, ip, category) VALUES (?, ?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(ctx, q, e.Time, e.Actor, e.Action, nullStr(e.Target), nullStr(e.Detail), nullStr(e.IP), e.Category); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.trimSQL("audit_log", AuditKeep))
		return err
	})
}

// ListAudit reads the newest audit rows.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	limit = limitOrDefault(limit)
	q := s.rebind(`SELECT time, actor, action, COALESCE(target,''), COALESCE(detail,''), COALESCE(ip,''), category
		FROM audit_log ORDER BY id DESC LIMIT ` + itoa(limit))
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		if err := rows.Scan(&e.Time, &e.Actor, &e.Action, &e.Target, &e.Detail, &e.IP, &e.Category); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- error log -------------------------------------------------------------

// ErrorEvent is one failed/upstream-error request row.
type ErrorEvent struct {
	Profile    string `json:"profile"`
	Time       string `json:"time"`
	UserName   string `json:"userName"`
	UserKey    string `json:"userKey"`
	StatusCode int64  `json:"statusCode"`
	Error      string `json:"error"`
	Path       string `json:"path"`
	Model      string `json:"model"`
}

// InsertError appends an error row and trims the table to ErrorKeep rows in the
// same transaction (legacy behaviour).
func (s *Store) InsertError(ctx context.Context, e ErrorEvent) error {
	if e.Time == "" {
		e.Time = isoMillis(time.Now())
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		q := s.rebind(`INSERT INTO errors (profile, time, user_name, user_key, status_code, error, path, model)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(ctx, q, e.Profile, e.Time, nullStr(e.UserName), nullStr(e.UserKey), nullInt64(e.StatusCode), nullStr(e.Error), nullStr(e.Path), nullStr(e.Model)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.trimSQL("errors", ErrorKeep))
		return err
	})
}

// --- quota adjust history --------------------------------------------------

// QuotaAdjust is one automatic quota adjustment history row.
type QuotaAdjust struct {
	UserKey       string  `json:"userKey"`
	UserName      string  `json:"userName"`
	Date          string  `json:"date"`
	OldQuota      int64   `json:"oldQuota"`
	NewQuota      int64   `json:"newQuota"`
	HitRate       float64 `json:"hitRate"`
	AvgDailyUsage int64   `json:"avgDailyUsage"`
	Auto          bool    `json:"auto"`
	Time          string  `json:"time"`
}

// InsertQuotaAdjust appends an adjustment row and trims to QuotaAdjustKeep.
func (s *Store) InsertQuotaAdjust(ctx context.Context, a QuotaAdjust) error {
	if a.Time == "" {
		a.Time = isoMillis(time.Now())
	}
	auto := 0
	if a.Auto {
		auto = 1
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		q := s.rebind(`INSERT INTO quota_adjust_history (user_key, user_name, date, old_quota, new_quota, hit_rate, avg_daily_usage, auto, time)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if _, err := tx.ExecContext(ctx, q, a.UserKey, nullStr(a.UserName), a.Date, nullInt64(a.OldQuota), nullInt64(a.NewQuota), a.HitRate, nullInt64(a.AvgDailyUsage), auto, a.Time); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.trimSQL("quota_adjust_history", QuotaAdjustKeep))
		return err
	})
}

// ListQuotaAdjust reads the newest adjustment rows.
func (s *Store) ListQuotaAdjust(ctx context.Context, limit int) ([]QuotaAdjust, error) {
	limit = limitOrDefault(limit)
	q := s.rebind(`SELECT user_key, COALESCE(user_name,''), date, COALESCE(old_quota,0), COALESCE(new_quota,0),
		COALESCE(hit_rate,0), COALESCE(avg_daily_usage,0), COALESCE(auto,0), time
		FROM quota_adjust_history ORDER BY id DESC LIMIT ` + itoa(limit))
	rows, err := s.DB.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QuotaAdjust
	for rows.Next() {
		var a QuotaAdjust
		var auto int
		if err := rows.Scan(&a.UserKey, &a.UserName, &a.Date, &a.OldQuota, &a.NewQuota, &a.HitRate, &a.AvgDailyUsage, &auto, &a.Time); err != nil {
			return nil, err
		}
		a.Auto = auto != 0
		out = append(out, a)
	}
	return out, rows.Err()
}

// --- member profile preference --------------------------------------------

// MemberPreference is a member's preferred profile per protocol family.
type MemberPreference struct {
	UserKey            string `json:"userKey"`
	PreferredAnthropic string `json:"preferredAnthropic"`
	PreferredResponses string `json:"preferredResponses"`
	UpdatedAt          int64  `json:"updatedAt"`
}

// SetMemberPreference upserts the member's preferred profiles.
func (s *Store) SetMemberPreference(ctx context.Context, p MemberPreference) error {
	t := upsertTable{
		name: "member_profile_preference",
		cols: []string{"user_key", "preferred_anthropic", "preferred_responses", "updated_at"},
		pk:   []string{"user_key"},
		updates: []string{
			"preferred_anthropic = {x}preferred_anthropic",
			"preferred_responses = {x}preferred_responses",
			"updated_at = {x}updated_at",
		},
	}
	if p.UpdatedAt == 0 {
		p.UpdatedAt = time.Now().UnixMilli()
	}
	_, err := s.DB.ExecContext(ctx, s.insertSQL(t, 1), p.UserKey, nullStr(p.PreferredAnthropic), nullStr(p.PreferredResponses), p.UpdatedAt)
	return err
}

// GetMemberPreference reads a member's preferred profiles.
func (s *Store) GetMemberPreference(ctx context.Context, userKey string) (MemberPreference, bool, error) {
	q := s.rebind(`SELECT user_key, COALESCE(preferred_anthropic,''), COALESCE(preferred_responses,''), updated_at
		FROM member_profile_preference WHERE user_key = ?`)
	var p MemberPreference
	err := s.DB.QueryRowContext(ctx, q, userKey).Scan(&p.UserKey, &p.PreferredAnthropic, &p.PreferredResponses, &p.UpdatedAt)
	if err == sql.ErrNoRows {
		return MemberPreference{}, false, nil
	}
	return p, err == nil, err
}

// nullInt64 maps zero to SQL NULL for nullable counters.
func nullInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
