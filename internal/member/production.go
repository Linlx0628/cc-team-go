package member

import (
	"net/http"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/production"
)

// productionServices lazily attaches one production.Service per member Server.
// A package-level cache keeps the settings snapshot (and the ingest cursors)
// warm without adding fields to Server.
var productionServices sync.Map

func (s *Server) productionService() (*production.Service, error) {
	if cached, ok := productionServices.Load(s); ok {
		return cached.(*production.Service), nil
	}
	svc, err := production.New(production.Deps{
		DB:      s.st.DB,
		Dialect: s.st.D,
		Config:  s.cfg,
		Logger:  s.log,
	})
	if err != nil {
		return nil, err
	}
	actual, _ := productionServices.LoadOrStore(s, svc)
	return actual.(*production.Service), nil
}

// handleProductionMe serves the member production profile (产出画像).
//
// It is a thin member-scoped view over the production analysis service that
// already backs the admin dashboard. Any degraded state (tracking switched
// off, event table missing, query failure) is reported as available:false so
// the UI can hide the card instead of surfacing an error.
func (s *Server) handleProductionMe(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	rangeParam := strings.TrimSpace(r.URL.Query().Get("range"))
	if rangeParam == "" {
		rangeParam = "7d"
	}
	unavailable := func(reason string) {
		writeJSON(w, http.StatusOK, map[string]any{
			"available": false,
			"reason":    reason,
			"range":     rangeParam,
		})
	}
	svc, err := s.productionService()
	if err != nil {
		s.log.Error("production service init failed", "err", err)
		unavailable("产出画像暂不可用")
		return
	}
	ctx := r.Context()
	if !svc.Enabled(ctx) {
		unavailable("产出追踪未启用")
		return
	}
	from, to := production.RangeFromTo(rangeParam, time.Now())
	report, err := svc.UserReport(ctx, m.Key, from, to)
	if err != nil {
		s.log.Error("production user report failed", "err", err, "user", m.Key)
		unavailable("读取产出数据失败")
		return
	}

	// Files is currently only known as the (capped) top list; report the exact
	// count while it is complete and flag truncation otherwise.
	filesTruncated := len(report.Files) >= 10
	if !filesTruncated {
		report.Totals.Files = int64(len(report.Files))
	}

	payload := map[string]any{
		"available":      true,
		"range":          rangeParam,
		"from":           report.From,
		"to":             report.To,
		"userKey":        report.UserKey,
		"userName":       report.UserName,
		"totals":         report.Totals,
		"days":           report.Days,
		"files":          report.Files,
		"languages":      report.Languages,
		"tools":          report.Tools,
		"filesTruncated": filesTruncated,
	}

	// Context health (cache hit ratio) is a separate aggregate; it also feeds
	// the idle hint below because it carries the token volume.
	var health *production.HealthRow
	if rows, err := svc.Health(ctx, from, to); err == nil {
		for i := range rows {
			if rows[i].UserKey == m.Key {
				health = &rows[i]
				break
			}
		}
	}
	if health != nil {
		payload["health"] = map[string]any{
			"userKey":     health.UserKey,
			"userName":    health.UserName,
			"cacheRead":   health.CacheRead,
			"inputTokens": health.InputTokens,
			"ratio":       health.Ratio,
			"advice":      health.Advice,
		}
	}

	// 空转提示：有 Token 消耗却没有任何工具产出事件。
	tokens := int64(0)
	if health != nil {
		tokens = health.CacheRead + health.InputTokens
	}
	idle := report.Totals.ToolCalls == 0 && report.Totals.EditCount == 0
	message := ""
	if idle {
		if tokens > 0 {
			message = "检测到 Token 消耗，但没有文件编辑或命令执行记录。请确认 Claude Code / Codex 已通过本网关发起请求，且产出追踪处于开启状态。"
		} else {
			message = "该时间窗口内没有工具产出记录。产出画像来自网关采集的工具事件，正常使用后会自动出现。"
		}
	}
	payload["idle"] = map[string]any{
		"active":      idle,
		"tokens":      tokens,
		"window":      rangeParam,
		"windowLabel": rangeLabel(rangeParam),
		"message":     message,
	}
	writeJSON(w, http.StatusOK, payload)
}

// rangeLabel renders the dashboard range selector for user-facing copy.
func rangeLabel(rangeParam string) string {
	switch strings.ToLower(strings.TrimSpace(rangeParam)) {
	case "today":
		return "今日"
	case "30d":
		return "近 30 天"
	default:
		return "近 7 天"
	}
}
