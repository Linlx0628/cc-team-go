package admin

import (
	"database/sql"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
)

// reviewQuality is the aggregated review health view behind the admin
// dashboard. It is read-only and bounded: at most maxReviewQualityRuns rows
// are scanned, so a large history cannot slow the control plane.
type reviewQuality struct {
	From          string                     `json:"from"`
	To            string                     `json:"to"`
	Totals        reviewQualityTotals        `json:"totals"`
	Points        []reviewQualityPoint       `json:"points"`
	TopTypes      []reviewTypeCount          `json:"topTypes"`
	TopUnresolved []reviewUnresolvedBrief    `json:"topUnresolved"`
	Repos         []reviewQualityRepoSummary `json:"repos"`
}

type reviewQualityTotals struct {
	Runs               int     `json:"runs"`
	Completed          int     `json:"completed"`
	Comments           int     `json:"comments"`
	ResolvedRuns       int     `json:"resolvedRuns"`
	UnresolvedRuns     int     `json:"unresolvedRuns"`
	UnresolvedComments int     `json:"unresolvedComments"`
	AvgCommentsPerRun  float64 `json:"avgCommentsPerRun"`
	AvgResolveHours    float64 `json:"avgResolveHours"`
}

type reviewQualityPoint struct {
	Date     string `json:"date"`
	Runs     int    `json:"runs"`
	Comments int    `json:"comments"`
	Resolved int    `json:"resolved"`
}

type reviewTypeCount struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

type reviewUnresolvedBrief struct {
	ID        int64  `json:"id"`
	RepoID    string `json:"repoId"`
	RepoName  string `json:"repoName"`
	Branch    string `json:"branch"`
	Comments  int    `json:"comments"`
	CreatedAt string `json:"createdAt"`
	Note      string `json:"note,omitempty"`
}

type reviewQualityRepoSummary struct {
	RepoID     string `json:"repoId"`
	RepoName   string `json:"repoName"`
	Runs       int    `json:"runs"`
	Comments   int    `json:"comments"`
	Unresolved int    `json:"unresolved"`
}

const maxReviewQualityRuns = 5000

// isReviewCompleted lists the terminal statuses that produced a usable review.
// Historical Node data uses success/completed_with_errors, newer Go runs may
// still write completed.
func isReviewCompleted(status string) bool {
	switch status {
	case "success", "completed", "completed_with_errors":
		return true
	default:
		return false
	}
}

func (s *Server) handleReviewQuality(w http.ResponseWriter, r *http.Request) {
	days := queryIntDefault(r, "days", 30)
	if days < 1 || days > 365 {
		days = 30
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	to := s.now().In(biztime.Location)
	from := to.AddDate(0, 0, -days+1)
	q, err := s.buildReviewQuality(r, from, to, repo)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *Server) buildReviewQuality(r *http.Request, from, to time.Time, repo string) (*reviewQuality, error) {
	fromS := from.Format("2006-01-02")
	fromISO := fromS + "T00:00:00"
	toISO := to.AddDate(0, 0, 1).Format("2006-01-02") + "T00:00:00"
	args := []any{fromISO, toISO}
	where := "created_at >= ? AND created_at < ?"
	if repo != "" {
		where += " AND repo_id = ?"
		args = append(args, repo)
	}
	rows, err := s.db.QueryContext(r.Context(), s.d.Rebind(`SELECT id, repo_id, repo_name, status, comments_count, resolved, created_at, resolved_at, note FROM code_review_runs WHERE `+where+` ORDER BY id DESC LIMIT ?`), append(args, maxReviewQualityRuns)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	q := &reviewQuality{From: fromS, To: to.Format("2006-01-02"), Points: []reviewQualityPoint{}, Repos: []reviewQualityRepoSummary{}, TopTypes: []reviewTypeCount{}, TopUnresolved: []reviewUnresolvedBrief{}}
	var pointsByDate = map[string]*reviewQualityPoint{}
	var repoByID = map[string]*reviewQualityRepoSummary{}
	var resolveHours float64
	var resolveCount int
	var unresolvedIDs []int64
	for rows.Next() {
		var id int64
		var repoID, repoName, status, createdAt string
		var comments, resolved int
		var resolvedAt, note sql.NullString
		if err := rows.Scan(&id, &repoID, &repoName, &status, &comments, &resolved, &createdAt, &resolvedAt, &note); err != nil {
			return nil, err
		}
		date := createdAt
		if len(date) >= 10 {
			date = date[:10]
		}
		q.Totals.Runs++
		if isReviewCompleted(status) {
			q.Totals.Completed++
		}
		q.Totals.Comments += comments
		point := pointsByDate[date]
		if point == nil {
			point = &reviewQualityPoint{Date: date}
			pointsByDate[date] = point
		}
		point.Runs++
		point.Comments += comments
		if repoByID[repoID] == nil {
			repoByID[repoID] = &reviewQualityRepoSummary{RepoID: repoID, RepoName: repoName}
		}
		repoByID[repoID].Runs++
		repoByID[repoID].Comments += comments
		if resolved == 1 {
			q.Totals.ResolvedRuns++
			point.Resolved++
			if resolvedAt.Valid && resolvedAt.String != "" {
				if t0, err0 := time.Parse(time.RFC3339, createdAt); err0 == nil {
					if t1, err1 := time.Parse(time.RFC3339, resolvedAt.String); err1 == nil && t1.After(t0) {
						resolveHours += t1.Sub(t0).Hours()
						resolveCount++
					}
				}
			}
		} else if isReviewCompleted(status) && comments > 0 {
			q.Totals.UnresolvedRuns++
			q.Totals.UnresolvedComments += comments
			repoByID[repoID].Unresolved++
			if len(unresolvedIDs) < 200 {
				unresolvedIDs = append(unresolvedIDs, id)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range pointsByDate {
		q.Points = append(q.Points, *p)
	}
	sort.Slice(q.Points, func(i, j int) bool { return q.Points[i].Date < q.Points[j].Date })
	for _, rp := range repoByID {
		q.Repos = append(q.Repos, *rp)
	}
	for _, cfgRepo := range s.cfg.Current().CodeReview.Repos {
		if cfgRepo == nil {
			continue
		}
		if _, ok := repoByID[cfgRepo.ID]; ok {
			continue
		}
		name := cfgRepo.Name
		if name == "" {
			name = cfgRepo.ID
		}
		q.Repos = append(q.Repos, reviewQualityRepoSummary{RepoID: cfgRepo.ID, RepoName: name})
	}
	sort.Slice(q.Repos, func(i, j int) bool { return q.Repos[i].Runs > q.Repos[j].Runs })
	if q.Totals.Runs > 0 {
		q.Totals.AvgCommentsPerRun = float64(q.Totals.Comments) / float64(q.Totals.Runs)
	}
	if resolveCount > 0 {
		q.Totals.AvgResolveHours = resolveHours / float64(resolveCount)
	}
	q.TopTypes = s.reviewTopTypes(r, fromISO, toISO, repo)
	q.TopUnresolved = s.reviewUnresolvedBrief(r, where, args)
	return q, nil
}

var reviewTypeRules = []struct {
	Type     string
	Patterns []string
}{
	{"安全", []string{"安全", "注入", "xss", "csrf", "越权", "泄露", "密钥", "sql注入", "ssrf", "rce"}},
	{"并发", []string{"并发", "竞态", "死锁", "race", "锁", "goroutine", "线程", "atomic"}},
	{"空指针/边界", []string{"nil", "空指针", "越界", "边界", "null", "panic", "未初始化"}},
	{"错误处理", []string{"错误处理", "忽略错误", "err", "panic", "异常", "error"}},
	{"性能", []string{"性能", "慢查询", "n+1", "内存", "泄漏", "cpu", "内存泄漏", "复杂度"}},
	{"可读性/规范", []string{"命名", "注释", "可读", "重复", "规范", "风格"}},
}

func classifyReviewText(text string) string {
	lower := strings.ToLower(text)
	for _, rule := range reviewTypeRules {
		for _, p := range rule.Patterns {
			if strings.Contains(lower, strings.ToLower(p)) {
				return rule.Type
			}
		}
	}
	return "其他"
}

func (s *Server) reviewTopTypes(r *http.Request, fromISO, toISO, repo string) []reviewTypeCount {
	where := "r.created_at >= ? AND r.created_at < ?"
	args := []any{fromISO, toISO}
	if repo != "" {
		where += " AND r.repo_id = ?"
		args = append(args, repo)
	}
	rows, err := s.db.QueryContext(r.Context(), s.d.Rebind(`SELECT c.content, c.path FROM code_review_comments c JOIN code_review_runs r ON r.id = c.run_id WHERE `+where+` ORDER BY c.id DESC LIMIT 5000`), args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var content, path sql.NullString
		if rows.Scan(&content, &path) != nil {
			continue
		}
		counts[classifyReviewText(content.String+" "+path.String)]++
	}
	out := make([]reviewTypeCount, 0, len(counts))
	for k, v := range counts {
		out = append(out, reviewTypeCount{Type: k, Count: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
	return out
}

func (s *Server) reviewUnresolvedBrief(r *http.Request, where string, args []any) []reviewUnresolvedBrief {
	rows, err := s.db.QueryContext(r.Context(), s.d.Rebind(`SELECT id, repo_id, repo_name, COALESCE(branch,''), comments_count, created_at, COALESCE(note,'') FROM code_review_runs WHERE `+where+` AND status IN ('success','completed','completed_with_errors') AND resolved=0 AND comments_count>0 ORDER BY id DESC LIMIT 20`), args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []reviewUnresolvedBrief
	for rows.Next() {
		var b reviewUnresolvedBrief
		if rows.Scan(&b.ID, &b.RepoID, &b.RepoName, &b.Branch, &b.Comments, &b.CreatedAt, &b.Note) == nil {
			out = append(out, b)
		}
	}
	return out
}

// handleReviewGate is the CI-facing quality gate. It accepts either a valid
// admin session or `Authorization: Bearer <codeReview.gateToken>` so a CI job
// can query it without carrying an admin password.
func (s *Server) handleReviewGate(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current().CodeReview
	token := strings.TrimSpace(cfg.GateToken)
	authorized := false
	if token != "" && strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")) == token {
		authorized = true
	} else if token == "" {
		if sess, err := s.auth.SessionFromRequest(r); err == nil && sess != nil {
			authorized = true
		}
	}
	if !authorized {
		writeError(w, http.StatusUnauthorized, "unauthorized", "需要管理员会话或有效的 gateToken")
		return
	}
	repo := strings.TrimSpace(r.URL.Query().Get("repo"))
	if repo == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 repo 参数")
		return
	}
	unresolvedRuns, unresolvedComments, blocking, repoName, err := s.reviewGateCounts(r, repo)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query_failed", err.Error())
		return
	}
	maxRuns := cfg.GateMaxUnresolvedRuns
	maxComments := cfg.GateMaxUnresolvedComments
	pass := true
	if cfg.GateEnabled {
		pass = unresolvedRuns <= maxRuns && unresolvedComments <= maxComments
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pass":               pass,
		"repo":               repo,
		"repoName":           repoName,
		"checkedAt":          s.now().In(biztime.Location).Format(time.RFC3339),
		"gateEnabled":        cfg.GateEnabled,
		"thresholds":         map[string]int{"maxUnresolvedRuns": maxRuns, "maxUnresolvedComments": maxComments},
		"unresolvedRuns":     unresolvedRuns,
		"unresolvedComments": unresolvedComments,
		"blocking":           blocking,
		"statusMessage":      gateStatusMessage(cfg.GateEnabled, pass, unresolvedRuns, unresolvedComments),
	})
}

func gateStatusMessage(enabled, pass bool, runs, comments int) string {
	if !enabled {
		return "质量门禁未启用：当前未解决 " + strconv.Itoa(runs) + " 次运行 / " + strconv.Itoa(comments) + " 条意见"
	}
	return gateMessage(pass, runs, comments)
}

func gateMessage(pass bool, runs, comments int) string {
	if pass {
		return "质量门禁通过"
	}
	return "存在未解决评审意见，门禁未通过（" + strconv.Itoa(runs) + " 个运行 / " + strconv.Itoa(comments) + " 条意见）"
}

func firstRepoName(repos []reviewQualityRepoSummary) string {
	if len(repos) == 0 {
		return ""
	}
	return repos[0].RepoName
}

// boolValue and intValue decode loosely-typed JSON settings payloads.
func boolValue(v any) (bool, bool) {
	b, ok := v.(bool)
	return b, ok
}

func intValue(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

// reviewGateCounts returns every unresolved run for one repo (no time window):
// a merge gate must keep blocking until the backlog is actually cleared.
func (s *Server) reviewGateCounts(r *http.Request, repo string) (runs, comments int, blocking []reviewUnresolvedBrief, repoName string, err error) {
	ctx := r.Context()
	where := "repo_id=?"
	args := []any{repo}
	var sum sql.NullInt64
	if err := s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT COUNT(*), COALESCE(SUM(comments_count),0) FROM code_review_runs WHERE `+where+` AND status IN ('success','completed','completed_with_errors') AND resolved=0 AND comments_count>0`), args...).Scan(&runs, &sum); err != nil {
		return 0, 0, nil, "", err
	}
	comments = int(sum.Int64)
	blocking = s.reviewUnresolvedBrief(r, where, args)
	for _, run := range blocking {
		if run.RepoName != "" {
			repoName = run.RepoName
			break
		}
	}
	if repoName == "" {
		for _, cfgRepo := range s.cfg.Current().CodeReview.Repos {
			if cfgRepo != nil && cfgRepo.ID == repo {
				repoName = cfgRepo.Name
				break
			}
		}
	}
	return runs, comments, blocking, repoName, nil
}
