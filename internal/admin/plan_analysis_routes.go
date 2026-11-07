package admin

import (
	"net/http"
	"regexp"
	"strings"

	"cc-team-go/internal/export"
)

var planAnalysisMonthRe = regexp.MustCompile(`^\d{4}-\d{2}$`)

// RegisterPlanAnalysis mounts GET /api/plan-model-analysis (single-plan model
// consumption attribution, synchronously aggregated like the legacy handler).
func (s *Server) RegisterPlanAnalysis(mux *http.ServeMux) {
	mux.Handle("GET /api/plan-model-analysis", s.adminRead(s.handlePlanModelAnalysis))
}

func (s *Server) handlePlanModelAnalysis(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	profile, ok := statsResolveProfile(cfg, r.URL.Query().Get("profile"))
	if !ok {
		writeError(w, http.StatusNotFound, "profile_not_found", `Unknown profile "`+r.URL.Query().Get("profile")+`"`)
		return
	}
	suffix := profileSuffix(profile)
	today := s.today()
	window := strings.TrimSpace(r.URL.Query().Get("window"))
	from, to := today, today
	windowLabel := "近 30 天"
	switch window {
	case "7d":
		from = miscAddDate(today, -6)
		windowLabel = "近 7 天"
	case "month":
		value := strings.TrimSpace(r.URL.Query().Get("value"))
		if !planAnalysisMonthRe.MatchString(value) {
			value = today[:7]
		}
		from = value + "-01"
		if value == today[:7] {
			to = today
			windowLabel = "本月(" + value + ")"
		} else {
			to = export.MonthEnd(value)
			windowLabel = value
		}
	default:
		window = "30d"
		from = miscAddDate(today, -29)
	}
	report, err := export.CollectPlanReport(r.Context(), s.db, s.d, export.Params{
		Suffix:      suffix,
		ProfileName: profile.Name,
		Protocol:    string(profile.Protocol),
		Upstream:    profile.Upstream,
		From:        from,
		To:          to,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "analysis_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"profile":       suffix,
		"profileName":   profile.Name,
		"window":        window,
		"windowLabel":   windowLabel,
		"from":          from,
		"to":            to,
		"generatedAt":   report.GeneratedAt,
		"summary":       report.Summary,
		"modelAnalysis": report.ModelAnalysis,
	})
}
