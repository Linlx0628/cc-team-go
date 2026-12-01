package admin

import (
	"net/http"
	"strings"

	"cc-team-go/internal/config"
)

func (s *Server) registerReportRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/report-settings", s.adminRead(s.handleGetReportSettings))
	mux.Handle("POST /api/report-settings", s.adminWrite(s.handleSaveReportSettings))
	mux.Handle("POST /api/reports/run", s.adminWrite(s.handleRunReport))
}

func (s *Server) handleGetReportSettings(w http.ResponseWriter, r *http.Request) {
	c := s.cfg.Current()
	writeJSON(w, http.StatusOK, map[string]any{"reports": c.Reports})
}

func (s *Server) handleSaveReportSettings(w http.ResponseWriter, r *http.Request) {
	var in config.ReportConfig
	if !readJSON(w, r, &in, 1<<16) {
		return
	}
	if in.WeeklyDay < 1 || in.WeeklyDay > 7 {
		writeError(w, http.StatusBadRequest, "invalid_weekly_day", "星期必须是 1（周一）到 7（周日）")
		return
	}
	if in.WeeklyHour < 0 || in.WeeklyHour > 23 {
		writeError(w, http.StatusBadRequest, "invalid_weekly_hour", "发送小时必须是 0-23")
		return
	}
	if in.MonthlyDay < 1 || in.MonthlyDay > 28 {
		writeError(w, http.StatusBadRequest, "invalid_monthly_day", "每月发送日必须是 1-28")
		return
	}
	if err := s.cfg.Update(r.Context(), func(c *config.Config) error {
		c.Reports = in
		return nil
	}); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "report.config.save", "reports", "保存周报/月报设置")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reports": in})
}

func (s *Server) handleRunReport(w http.ResponseWriter, r *http.Request) {
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	if kind != "weekly" && kind != "monthly" {
		writeError(w, http.StatusBadRequest, "invalid_kind", "kind 必须是 weekly 或 monthly")
		return
	}
	if s.reports == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "报告服务未启用")
		return
	}
	ok, err := s.reports.Run(r.Context(), kind, true)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "report.run", kind, "手动发送"+kind+"报告")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "sent": ok, "kind": kind})
}
