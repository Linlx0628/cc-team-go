package admin

import (
	"context"
	"encoding/csv"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
)

// costAttributionRow is one aggregated row of the P0-3 cost attribution report.
type costAttributionRow struct {
	Key          string  `json:"key"`
	Name         string  `json:"name"`
	Runs         int64   `json:"runs,omitempty"`
	Requests     int64   `json:"requests"`
	InputTokens  int64   `json:"inputTokens"`
	OutputTokens int64   `json:"outputTokens"`
	CacheCreate  int64   `json:"cacheCreation"`
	CacheRead    int64   `json:"cacheRead"`
	Weighted     int64   `json:"weightedTokens"`
	Cost         float64 `json:"cost"`
	Priced       bool    `json:"priced"`
	Unresolved   int64   `json:"unresolved,omitempty"`
}

type costAttributionReport struct {
	From        string               `json:"from"`
	To          string               `json:"to"`
	Dimension   string               `json:"dimension"`
	Rows        []costAttributionRow `json:"rows"`
	TotalCost   float64              `json:"totalCost"`
	TotalTokens int64                `json:"totalWeightedTokens"`
	Unpriced    []string             `json:"unpriced"`
	GeneratedAt string               `json:"generatedAt"`
	Note        string               `json:"note"`
}

// handleCostAttribution serves the project/repo/member attribution report and
// its CSV export. Everything is read from aggregate tables, so the gateway
// hot path is untouched.
func (s *Server) handleCostAttribution(w http.ResponseWriter, r *http.Request) {
	from, to := s.costAttributionRange(r)
	dimension := strings.TrimSpace(r.URL.Query().Get("dimension"))
	if dimension == "" {
		dimension = "project"
	}
	report, err := s.buildCostAttribution(r.Context(), dimension, from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query_failed", err.Error())
		return
	}
	if strings.EqualFold(r.URL.Query().Get("format"), "csv") {
		writeCostAttributionCSV(w, report)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// costAttributionRange prefers explicit from/to (YYYY-MM-DD, Beijing dates) and
// falls back to the shared production range presets.
func (s *Server) costAttributionRange(r *http.Request) (string, string) {
	rawFrom := strings.TrimSpace(r.URL.Query().Get("from"))
	rawTo := strings.TrimSpace(r.URL.Query().Get("to"))
	if len(rawFrom) == 10 && len(rawTo) == 10 {
		if _, err := time.ParseInLocation("2006-01-02", rawFrom, biztime.Location); err == nil {
			if _, err := time.ParseInLocation("2006-01-02", rawTo, biztime.Location); err == nil && rawFrom <= rawTo {
				return rawFrom, rawTo
			}
		}
	}
	return s.productionRange(r)
}

func (s *Server) buildCostAttribution(ctx context.Context, dimension, from, to string) (costAttributionReport, error) {
	report := costAttributionReport{
		From: from, To: to, Dimension: dimension,
		Rows: []costAttributionRow{}, Unpriced: []string{},
		GeneratedAt: biztime.Now().Format("2006-01-02 15:04:05"),
		Note:        "等值成本按当前牌价折算，非实际账单；项目归因来自 X-CC-Project，未带该请求头的流量记为未标注",
	}
	est := s.costEstimator(ctx)
	unpriced := map[string]bool{}

	switch dimension {
	case "project":
		rows, err := s.costAttributionProjects(ctx, from, to, est, unpriced)
		if err != nil {
			return report, err
		}
		report.Rows = rows
	case "repo":
		rows, err := s.costAttributionRepos(ctx, from, to, est, unpriced)
		if err != nil {
			return report, err
		}
		report.Rows = rows
	case "member":
		rows, err := s.costAttributionMembers(ctx, from, to, est, unpriced)
		if err != nil {
			return report, err
		}
		report.Rows = rows
	default:
		return report, fmt.Errorf("unknown dimension %q (want project|repo|member)", dimension)
	}

	sort.Slice(report.Rows, func(i, j int) bool {
		if report.Rows[i].Weighted == report.Rows[j].Weighted {
			return report.Rows[i].Name < report.Rows[j].Name
		}
		return report.Rows[i].Weighted > report.Rows[j].Weighted
	})
	for _, row := range report.Rows {
		report.TotalCost += row.Cost
		report.TotalTokens += row.Weighted
	}
	for model := range unpriced {
		report.Unpriced = append(report.Unpriced, model)
	}
	sort.Strings(report.Unpriced)
	return report, nil
}

func (s *Server) costEstimator(ctx context.Context) func(string, int64, int64, int64, int64) (float64, bool) {
	svc, err := s.productionService()
	if err != nil || svc == nil {
		return func(string, int64, int64, int64, int64) (float64, bool) { return 0, false }
	}
	est, err := svc.CostEstimator(ctx)
	if err != nil || est == nil {
		return func(string, int64, int64, int64, int64) (float64, bool) { return 0, false }
	}
	return est
}

// costAttributionProjects groups project_usage_daily; the model dimension is
// folded here so the equivalent cost uses per-model rates.
func (s *Server) costAttributionProjects(ctx context.Context, from, to string, est func(string, int64, int64, int64, int64) (float64, bool), unpriced map[string]bool) ([]costAttributionRow, error) {
	q := `SELECT project, model, SUM(requests), SUM(input_tokens), SUM(output_tokens), SUM(cache_creation), SUM(cache_read), SUM(weighted_tokens)
		FROM project_usage_daily WHERE date >= ? AND date <= ? GROUP BY project, model`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return nil, fmt.Errorf("cost attribution projects: %w", err)
	}
	defer rs.Close()
	byProject := map[string]*costAttributionRow{}
	for rs.Next() {
		var project, model string
		var req, in, out, cc, cr, weighted int64
		if err := rs.Scan(&project, &model, &req, &in, &out, &cc, &cr, &weighted); err != nil {
			return nil, err
		}
		row := byProject[project]
		if row == nil {
			row = &costAttributionRow{Key: project, Name: project}
			byProject[project] = row
		}
		row.Requests += req
		row.InputTokens += in
		row.OutputTokens += out
		row.CacheCreate += cc
		row.CacheRead += cr
		row.Weighted += weighted
		if cost, ok := est(model, in, out, cc, cr); ok {
			row.Cost += cost
			row.Priced = true
		} else {
			unpriced[model] = true
		}
	}
	rows := make([]costAttributionRow, 0, len(byProject))
	for _, row := range byProject {
		rows = append(rows, *row)
	}
	return rows, nil
}

func (s *Server) costAttributionRepos(ctx context.Context, from, to string, est func(string, int64, int64, int64, int64) (float64, bool), unpriced map[string]bool) ([]costAttributionRow, error) {
	model := ""
	if cfg := s.cfg.Current(); cfg != nil {
		model = cfg.CodeReview.ProviderModel
	}
	q := `SELECT repo_id, COALESCE(MAX(repo_name),''), COUNT(*),
		COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(cache_write_tokens),0), COALESCE(SUM(cache_read_tokens),0),
		COALESCE(SUM(CASE WHEN status IN ('success','completed','completed_with_errors') AND resolved=0 AND comments_count>0 THEN 1 ELSE 0 END),0)
		FROM code_review_runs WHERE substr(created_at,1,10) >= ? AND substr(created_at,1,10) <= ? GROUP BY repo_id`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return nil, fmt.Errorf("cost attribution repos: %w", err)
	}
	defer rs.Close()
	rows := []costAttributionRow{}
	for rs.Next() {
		var row costAttributionRow
		if err := rs.Scan(&row.Key, &row.Name, &row.Runs, &row.InputTokens, &row.OutputTokens, &row.CacheCreate, &row.CacheRead, &row.Unresolved); err != nil {
			return nil, err
		}
		row.Requests = row.Runs
		row.Weighted = row.InputTokens + row.OutputTokens
		if model != "" {
			if cost, ok := est(model, row.InputTokens, row.OutputTokens, row.CacheCreate, row.CacheRead); ok {
				row.Cost = cost
				row.Priced = true
			} else {
				unpriced[model] = true
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (s *Server) costAttributionMembers(ctx context.Context, from, to string, est func(string, int64, int64, int64, int64) (float64, bool), unpriced map[string]bool) ([]costAttributionRow, error) {
	q := `SELECT m.user_key, COALESCE(MAX(u.username),''), m.model, SUM(m.requests), SUM(m.input_tokens), SUM(m.output_tokens),
		SUM(m.cache_creation), SUM(m.cache_read), SUM(m.weighted_tokens)
		FROM usage_daily_model m LEFT JOIN users u ON u.user_key = m.user_key
		WHERE m.date >= ? AND m.date <= ? GROUP BY m.user_key, u.username, m.model`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return nil, fmt.Errorf("cost attribution members: %w", err)
	}
	defer rs.Close()
	byUser := map[string]*costAttributionRow{}
	for rs.Next() {
		var key, username, model string
		var req, in, out, cc, cr, weighted int64
		if err := rs.Scan(&key, &username, &model, &req, &in, &out, &cc, &cr, &weighted); err != nil {
			return nil, err
		}
		row := byUser[key]
		if row == nil {
			row = &costAttributionRow{Key: key, Name: username}
			if row.Name == "" {
				row.Name = key
			}
			byUser[key] = row
		}
		row.Requests += req
		row.InputTokens += in
		row.OutputTokens += out
		row.CacheCreate += cc
		row.CacheRead += cr
		row.Weighted += weighted
		if cost, ok := est(model, in, out, cc, cr); ok {
			row.Cost += cost
			row.Priced = true
		} else {
			unpriced[model] = true
		}
	}
	rows := make([]costAttributionRow, 0, len(byUser))
	for _, row := range byUser {
		rows = append(rows, *row)
	}
	return rows, nil
}

func writeCostAttributionCSV(w http.ResponseWriter, report costAttributionReport) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"cost-attribution-%s-%s.csv\"", report.Dimension, report.From))
	w.WriteHeader(http.StatusOK)
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"维度", "名称", "请求/运行", "输入Token", "输出Token", "缓存写", "缓存读", "加权Token", "等值成本(USD)", "已定价", "未解决运行"})
	for _, row := range report.Rows {
		_ = cw.Write([]string{
			report.Dimension, row.Name, strconv.FormatInt(row.Requests, 10),
			strconv.FormatInt(row.InputTokens, 10), strconv.FormatInt(row.OutputTokens, 10),
			strconv.FormatInt(row.CacheCreate, 10), strconv.FormatInt(row.CacheRead, 10),
			strconv.FormatInt(row.Weighted, 10), fmt.Sprintf("%.6f", row.Cost),
			strconv.FormatBool(row.Priced), strconv.FormatInt(row.Unresolved, 10),
		})
	}
	cw.Flush()
}
