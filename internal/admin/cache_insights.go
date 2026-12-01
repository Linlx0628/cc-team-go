package admin

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/production"
)

type cacheInsightModel struct {
	Profile     string  `json:"profile"`
	Model       string  `json:"model"`
	Requests    int64   `json:"requests"`
	Input       int64   `json:"inputTokens"`
	Output      int64   `json:"outputTokens"`
	CacheWrite  int64   `json:"cacheCreation"`
	CacheRead   int64   `json:"cacheRead"`
	HitRate     float64 `json:"hitRate"`
	WriteCost   float64 `json:"cacheWriteCost"`
	SavedCost   float64 `json:"cacheSavedCost"`
	ROI         float64 `json:"cacheROI"`          // saved / spent (>1 means cache paid for itself)
	PaybackRead int64   `json:"paybackReadTokens"` // read tokens needed to recoup writes at current rates
	Priced      bool    `json:"priced"`
}

type cacheInsightMember struct {
	UserKey    string  `json:"userKey"`
	Name       string  `json:"name"`
	Input      int64   `json:"inputTokens"`
	CacheRead  int64   `json:"cacheRead"`
	CacheWrite int64   `json:"cacheCreation"`
	Requests   int64   `json:"requests"`
	HitRate    float64 `json:"hitRate"`
}

type cacheInsightSession struct {
	Session    string  `json:"session"`
	Title      string  `json:"title,omitempty"`
	UserKey    string  `json:"userKey"`
	Name       string  `json:"name"`
	Profile    string  `json:"profile"`
	Input      int64   `json:"inputTokens"`
	CacheRead  int64   `json:"cacheRead"`
	CacheWrite int64   `json:"cacheCreation"`
	HitRate    float64 `json:"hitRate"`
}

type cacheInsightsReport struct {
	From        string                `json:"from"`
	To          string                `json:"to"`
	Totals      map[string]any        `json:"totals"`
	Models      []cacheInsightModel   `json:"models"`
	Members     []cacheInsightMember  `json:"members"`
	Sessions    []cacheInsightSession `json:"sessions"`
	Suggestions []string              `json:"suggestions"`
	Unpriced    []string              `json:"unpriced"`
	Note        string                `json:"note"`
}

// handleCacheInsights serves P1-3 prompt-cache insights. All inputs are the
// existing daily/session aggregates, so the request path is unaffected.
func (s *Server) handleCacheInsights(w http.ResponseWriter, r *http.Request) {
	from, to := s.costAttributionRange(r)
	days := queryIntDefault(r, "days", 30)
	if days <= 0 || days > 365 {
		days = 30
	}
	if strings.TrimSpace(r.URL.Query().Get("from")) == "" && strings.TrimSpace(r.URL.Query().Get("to")) == "" {
		to = biztimeDate(s.now())
		from = biztimeDate(s.now().AddDate(0, 0, -days+1))
	}
	report, err := s.buildCacheInsights(r.Context(), from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "query_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) buildCacheInsights(ctx context.Context, from, to string) (cacheInsightsReport, error) {
	rep := cacheInsightsReport{
		From: from, To: to,
		Models: []cacheInsightModel{}, Members: []cacheInsightMember{}, Sessions: []cacheInsightSession{},
		Suggestions: []string{}, Unpriced: []string{},
		Note: "命中率 = 缓存读 / (输入 + 缓存读)；ROI = 缓存节省成本 / 缓存写入成本，>1 表示已回本",
	}
	rates, _ := s.cacheRates(ctx)
	unpriced := map[string]bool{}
	var totalIn, totalOut, totalWrite, totalRead, totalReq int64

	q := `SELECT COALESCE(profile,''), COALESCE(model,''), SUM(requests), SUM(input_tokens), SUM(output_tokens), SUM(cache_creation), SUM(cache_read)
		FROM usage_daily_model WHERE date >= ? AND date <= ? GROUP BY profile, model`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return rep, fmt.Errorf("cache insights models: %w", err)
	}
	for rs.Next() {
		var row cacheInsightModel
		if err := rs.Scan(&row.Profile, &row.Model, &row.Requests, &row.Input, &row.Output, &row.CacheWrite, &row.CacheRead); err != nil {
			rs.Close()
			return rep, err
		}
		row.HitRate = cacheHitRate(row.Input, row.CacheRead)
		if rate, ok := production.LookupRate(rates, row.Model); ok {
			row.Priced = true
			row.WriteCost = float64(row.CacheWrite) * rate.CacheWrite / 1e6
			savedPerToken := (rate.Input - rate.CacheRead) / 1e6
			if savedPerToken > 0 {
				row.SavedCost = float64(row.CacheRead) * savedPerToken
				if row.WriteCost > 0 {
					row.ROI = row.SavedCost / row.WriteCost
				}
				if row.WriteCost > 0 {
					row.PaybackRead = int64(row.WriteCost / savedPerToken)
				}
			}
		} else {
			unpriced[row.Model] = true
		}
		totalIn += row.Input
		totalOut += row.Output
		totalWrite += row.CacheWrite
		totalRead += row.CacheRead
		totalReq += row.Requests
		rep.Models = append(rep.Models, row)
	}
	rs.Close()

	sort.Slice(rep.Models, func(i, j int) bool {
		return rep.Models[i].Input+rep.Models[i].Output > rep.Models[j].Input+rep.Models[j].Output
	})
	if len(rep.Models) > 20 {
		rep.Models = rep.Models[:20]
	}

	q = `SELECT m.user_key, COALESCE(MAX(u.name),''), SUM(m.requests), SUM(m.input_tokens), SUM(m.cache_creation), SUM(m.cache_read)
		FROM usage_daily_model m LEFT JOIN users u ON u.user_key = m.user_key AND u.profile = m.profile
		WHERE m.date >= ? AND m.date <= ? GROUP BY m.user_key`
	rs, err = s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return rep, fmt.Errorf("cache insights members: %w", err)
	}
	for rs.Next() {
		var row cacheInsightMember
		if err := rs.Scan(&row.UserKey, &row.Name, &row.Requests, &row.Input, &row.CacheWrite, &row.CacheRead); err != nil {
			rs.Close()
			return rep, err
		}
		if row.Name == "" {
			row.Name = row.UserKey
		}
		row.HitRate = cacheHitRate(row.Input, row.CacheRead)
		rep.Members = append(rep.Members, row)
	}
	rs.Close()
	sort.Slice(rep.Members, func(i, j int) bool { return rep.Members[i].Input > rep.Members[j].Input })
	if len(rep.Members) > 20 {
		rep.Members = rep.Members[:20]
	}

	q = `SELECT s.session, COALESCE(MAX(s.client),''), s.user_key, COALESCE(MAX(u.name),''), COALESCE(s.profile,''),
		SUM(s.input_tokens), SUM(s.cache_creation), SUM(s.cache_read)
		FROM usage_session s LEFT JOIN users u ON u.user_key = s.user_key AND u.profile = s.profile
		WHERE s.date >= ? AND s.date <= ? GROUP BY s.session, s.user_key, s.profile
		ORDER BY SUM(s.input_tokens) DESC LIMIT 20`
	rs, err = s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return rep, fmt.Errorf("cache insights sessions: %w", err)
	}
	for rs.Next() {
		var row cacheInsightSession
		var client string
		if err := rs.Scan(&row.Session, &client, &row.UserKey, &row.Name, &row.Profile, &row.Input, &row.CacheWrite, &row.CacheRead); err != nil {
			rs.Close()
			return rep, err
		}
		if row.Name == "" {
			row.Name = row.UserKey
		}
		row.Title = client
		row.HitRate = cacheHitRate(row.Input, row.CacheRead)
		rep.Sessions = append(rep.Sessions, row)
	}
	rs.Close()

	// Focus sessions with poor cache efficiency rather than the biggest ones.
	sort.Slice(rep.Sessions, func(i, j int) bool {
		if rep.Sessions[i].CacheWrite == rep.Sessions[j].CacheWrite {
			return rep.Sessions[i].Input > rep.Sessions[j].Input
		}
		return rep.Sessions[i].CacheWrite > rep.Sessions[j].CacheWrite
	})
	poor := make([]cacheInsightSession, 0, 5)
	for _, row := range rep.Sessions {
		if row.CacheWrite > 0 && row.CacheRead == 0 && row.Input > 0 {
			poor = append(poor, row)
		}
		if len(poor) >= 5 {
			break
		}
	}
	rep.Sessions = poor

	hit := cacheHitRate(totalIn, totalRead)
	rep.Totals = map[string]any{
		"requests": totalReq, "inputTokens": totalIn, "outputTokens": totalOut,
		"cacheCreation": totalWrite, "cacheRead": totalRead, "hitRate": hit,
	}
	if hit < 50 && totalReq > 0 {
		rep.Suggestions = append(rep.Suggestions, "整体缓存命中率低于 50%：优先检查 system prompt / 工具定义是否每次变化（例如动态时间戳、随机 ID），保持前缀稳定。")
	}
	if totalWrite > 0 && totalRead == 0 {
		rep.Suggestions = append(rep.Suggestions, "本期有缓存写入但完全没有缓存读：请求前缀很可能每次都被改动，建议固定 system prompt 与工具列表顺序。")
	}
	for _, member := range rep.Members {
		if member.Input+member.CacheRead > 200000 && member.HitRate < 40 {
			rep.Suggestions = append(rep.Suggestions,
				fmt.Sprintf("成员 %s 缓存命中率仅 %.0f%%：建议检查其客户端版本与会话是否频繁重建。", member.Name, member.HitRate))
			break
		}
	}
	for _, model := range rep.Models {
		if model.Priced && model.WriteCost > 0 && model.ROI < 1 && model.CacheWrite > 0 {
			rep.Suggestions = append(rep.Suggestions,
				fmt.Sprintf("%s 的缓存写入成本尚未回本（ROI %.2f）：确认前缀被复用，或减少不必要的缓存写入。", model.Model, model.ROI))
			break
		}
	}
	if totalReq == 0 {
		rep.Suggestions = append(rep.Suggestions, "所选周期没有请求数据；调大时间范围或先确认成员已通过网关发起请求。")
	}
	for model := range unpriced {
		rep.Unpriced = append(rep.Unpriced, model)
	}
	sort.Strings(rep.Unpriced)
	// Cache rates currently absent is common on fresh installs; hint once.
	if len(rates) == 0 {
		rep.Suggestions = append(rep.Suggestions, "未配置成本牌价：ROI 与节省金额为 0 属预期，可在「产出质量 → 产出设置」补充牌价。")
	}
	return rep, nil
}

func biztimeDate(t time.Time) string { return t.In(biztime.Location).Format("2006-01-02") }

func (s *Server) cacheRates(ctx context.Context) (map[string]production.Rate, error) {
	svc, err := s.productionService()
	if err != nil || svc == nil {
		return map[string]production.Rate{}, nil
	}
	return svc.CostRates(ctx)
}

func cacheHitRate(input, cacheRead int64) float64 {
	den := input + cacheRead
	if den <= 0 {
		return 0
	}
	return float64(cacheRead) / float64(den) * 100
}
