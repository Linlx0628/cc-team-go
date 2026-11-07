package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"cc-team-go/internal/production"
)

// productionServices lazily attaches one production.Service per admin Server.
// The service is created in this file (rather than in admin.go) so the wave
// that adds production/export routes does not have to modify existing admin
// files; the lead only adds RegisterProduction to Server.Register.
var productionServices sync.Map

// productionService returns the lazily created production analysis service.
func (s *Server) productionService() (*production.Service, error) {
	if cached, ok := productionServices.Load(s); ok {
		return cached.(*production.Service), nil
	}
	svc, err := production.New(production.Deps{
		DB:      s.db,
		Dialect: s.d,
		Config:  s.cfg,
		Logger:  s.log,
		Now:     s.now,
	})
	if err != nil {
		return nil, err
	}
	actual, _ := productionServices.LoadOrStore(s, svc)
	return actual.(*production.Service), nil
}

// RegisterProduction mounts the /api/production/* management endpoints.
func (s *Server) RegisterProduction(mux *http.ServeMux) {
	mux.Handle("GET /api/production/summary", s.adminRead(s.handleProductionSummary))
	mux.Handle("GET /api/production/user/{key}", s.adminRead(s.handleProductionUser))
	mux.Handle("GET /api/production/projects", s.adminRead(s.handleProductionProjects))
	mux.Handle("GET /api/production/alerts/unread", s.adminRead(s.handleProductionAlertsUnread))
	mux.Handle("GET /api/production/alerts", s.adminRead(s.handleProductionAlerts))
	mux.Handle("GET /api/production/costs", s.adminRead(s.handleProductionCosts))
	mux.Handle("GET /api/production/report", s.adminRead(s.handleProductionReport))
	mux.Handle("GET /api/production/settings", s.adminRead(s.handleProductionSettingsGet))
	mux.Handle("POST /api/production/alerts/seen", s.adminWrite(s.handleProductionAlertsSeen))
	mux.Handle("POST /api/production/prune", s.adminWrite(s.handleProductionPrune))
	mux.Handle("POST /api/production/settings", s.adminWrite(s.handleProductionSettingsSave))
}

// productionRange resolves the ?range= selector into inclusive Beijing dates.
func (s *Server) productionRange(r *http.Request) (from, to string) {
	return production.RangeFromTo(r.URL.Query().Get("range"), s.now())
}

func (s *Server) handleProductionSummary(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	from, to := s.productionRange(r)
	result, err := svc.Summary(r.Context(), from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	health, err := svc.Health(r.Context(), from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	counts, err := svc.AlertCounts(r.Context(), from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"from":        from,
		"to":          to,
		"range":       map[string]string{"from": from, "to": to},
		"rows":        result.Rows,
		"zeroOutput":  result.ZeroOutput,
		"health":      health,
		"alertCounts": counts,
	})
}

func (s *Server) handleProductionUser(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	key := strings.TrimSpace(r.PathValue("key"))
	if key == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "user key is required")
		return
	}
	from, to := s.productionRange(r)
	report, err := svc.UserReport(r.Context(), key, from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "from": from, "to": to, "user_key": report.UserKey, "user_name": report.UserName,
		"totals": report.Totals, "days": report.Days, "files": report.Files,
		"languages": report.Languages, "tools": report.Tools,
	})
}

func (s *Server) handleProductionProjects(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	from, to := s.productionRange(r)
	rows, err := svc.Projects(r.Context(), from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "from": from, "to": to, "rows": rows})
}

func (s *Server) handleProductionAlertsUnread(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	idle, err := svc.UnreadIdle(r.Context())
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "idle": idle})
}

func (s *Server) handleProductionAlerts(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	from, to := s.productionRange(r)
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, convErr := strconv.Atoi(raw); convErr == nil {
			limit = n
		}
	}
	rows, err := svc.Alerts(r.Context(), from, to, limit)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "from": from, "to": to, "rows": rows})
}

func (s *Server) handleProductionAlertsSeen(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	var payload struct {
		ID int64 `json:"id"`
	}
	if !readJSON(w, r, &payload, 1<<20) {
		return
	}
	changed, err := svc.MarkSeen(r.Context(), payload.ID)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "production.alerts_seen", fmt.Sprintf("alert:%d", payload.ID), fmt.Sprintf("标记已读: %v", changed))
	writeJSON(w, http.StatusOK, map[string]any{"ok": changed})
}

func (s *Server) handleProductionCosts(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	from, to := s.productionRange(r)
	costs, err := svc.Costs(r.Context(), from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"from":     from,
		"to":       to,
		"rows":     costs.Rows,
		"unpriced": costs.Unpriced,
		"peak":     s.productionPeakView(svc),
		"rateNote": "USD/1M tokens,参考牌价折算,非实际账单",
	})
}

// productionPeakView lists the profiles that have peak-hour windows.
func (s *Server) productionPeakView(svc *production.Service) map[string]any {
	out := map[string]any{"enabled": false, "profiles": []any{}}
	if s.cfg == nil {
		return out
	}
	now := svc.Now()
	hour := fmt.Sprintf("%02d:%02d", now.Hour(), (now.Minute()/30)*30)
	profiles := []map[string]any{}
	for name, profile := range s.cfg.Current().Profiles {
		if profile == nil || len(profile.PeakHours) == 0 {
			continue
		}
		hours := make([]string, 0, len(profile.PeakHours))
		for _, window := range profile.PeakHours {
			hours = append(hours, window.Start+"-"+window.End)
		}
		profiles = append(profiles, map[string]any{
			"name":      name,
			"suffix":    profile.Suffix,
			"hours":     hours,
			"inPeakNow": production.HourIsPeak(hour, profile.PeakHours),
		})
	}
	out["enabled"] = len(profiles) > 0
	out["profiles"] = profiles
	return out
}

func (s *Server) handleProductionReport(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	from, to := s.productionRange(r)
	ctx := r.Context()
	summary, err := svc.Summary(ctx, from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	projects, err := svc.Projects(ctx, from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	costs, err := svc.Costs(ctx, from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	health, err := svc.Health(ctx, from, to)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	alerts, err := svc.Alerts(ctx, from, to, 200)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	body := production.BuildReportHTML(production.ReportData{
		From: from, To: to, Summary: summary, Projects: projects,
		Costs: costs, Health: health, Alerts: alerts, GeneratedAt: svc.Now(),
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", "production-report-"+from+"_"+to+".html"))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (s *Server) handleProductionSettingsGet(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	settings, err := svc.Settings(r.Context())
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"productionTracking": map[string]any{
			"enabled":        settings.Enabled,
			"storeFilePaths": settings.StoreFilePaths,
			"fileTools":      settings.FileTools,
		},
		"costRates": settings.CostRates,
		"alerts":    settings.Alerts,
	})
}

func (s *Server) handleProductionSettingsSave(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	body, err := readBody(w, r, 1<<20)
	if err != nil {
		return
	}
	var payload struct {
		ProductionTracking *struct {
			Enabled        *bool                  `json:"enabled"`
			StoreFilePaths *bool                  `json:"storeFilePaths"`
			FileTools      *[]production.FileTool `json:"fileTools"`
		} `json:"productionTracking"`
		Enabled        *bool                       `json:"enabled"`
		StoreFilePaths *bool                       `json:"storeFilePaths"`
		FileTools      *[]production.FileTool      `json:"fileTools"`
		CostRates      *map[string]production.Rate `json:"costRates"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	patch := production.SettingsPatch{CostRates: payload.CostRates}
	if payload.ProductionTracking != nil {
		patch.Enabled = payload.ProductionTracking.Enabled
		patch.StoreFilePaths = payload.ProductionTracking.StoreFilePaths
		patch.FileTools = payload.ProductionTracking.FileTools
	} else {
		patch.Enabled = payload.Enabled
		patch.StoreFilePaths = payload.StoreFilePaths
		patch.FileTools = payload.FileTools
	}
	settings, err := svc.UpdateSettings(r.Context(), patch)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "production.settings", "production", fmt.Sprintf("enabled=%v storeFilePaths=%v tools=%d",
		settings.Enabled, settings.StoreFilePaths, len(settings.FileTools)))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": settings})
}

func (s *Server) handleProductionPrune(w http.ResponseWriter, r *http.Request) {
	svc, err := s.productionService()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	var payload struct {
		Days int `json:"days"`
	}
	body, err := readBody(w, r, 1<<20)
	if err != nil {
		return
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
			return
		}
	}
	deleted, err := svc.Prune(r.Context(), payload.Days)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "production.prune", "production", fmt.Sprintf("保留 %d 天", payload.Days))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
}
