package admin

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"cc-team-go/internal/export"
)

// exportManagers lazily attaches one export.Manager per admin Server. Keeping
// the wiring in this file means the export wave does not touch admin.go; the
// lead only adds RegisterExport to Server.Register.
var exportManagers sync.Map

// exportManager returns the lazily created plan-report exporter.
func (s *Server) exportManager() (*export.Manager, error) {
	if cached, ok := exportManagers.Load(s); ok {
		return cached.(*export.Manager), nil
	}
	dir := strings.TrimSpace(os.Getenv("CC_EXPORT_DIR"))
	manager, err := export.NewManager(export.ManagerOptions{
		DB:       s.db,
		Dialect:  s.d,
		Dir:      dir,
		Blob:     s.blob,
		Now:      s.now,
		Profiles: s.exportProfiles,
		Logf: func(format string, args ...any) {
			s.log.Warn(fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		return nil, err
	}
	actual, _ := exportManagers.LoadOrStore(s, manager)
	return actual.(*export.Manager), nil
}

// exportProfiles snapshots the exportable profiles from the live config.
func (s *Server) exportProfiles() []export.ProfileInfo {
	if s.cfg == nil {
		return nil
	}
	cfg := s.cfg.Current()
	names := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]export.ProfileInfo, 0, len(names))
	for _, name := range names {
		profile := cfg.Profiles[name]
		if profile == nil {
			continue
		}
		out = append(out, export.ProfileInfo{
			Name:     name,
			Suffix:   profile.Suffix,
			Protocol: string(profile.Protocol),
			Upstream: profile.Upstream,
		})
	}
	return out
}

// RegisterExport mounts the /api/plan-export/* report endpoints.
func (s *Server) RegisterExport(mux *http.ServeMux) {
	mux.Handle("GET /api/plan-export/periods", s.adminRead(s.handlePlanExportPeriods))
	mux.Handle("GET /api/plan-export/jobs", s.adminRead(s.handlePlanExportJobs))
	mux.Handle("GET /api/plan-export/job", s.adminRead(s.handlePlanExportJob))
	mux.Handle("GET /api/plan-export/file", s.adminRead(s.handlePlanExportFile))
	mux.Handle("POST /api/plan-export", s.adminWrite(s.handlePlanExportStart))
}

// planExportSuffixes returns the set of known profile suffixes.
func (s *Server) planExportSuffixes() map[string]bool {
	known := map[string]bool{}
	for _, info := range s.exportProfiles() {
		known[info.Suffix] = true
	}
	return known
}

func (s *Server) handlePlanExportPeriods(w http.ResponseWriter, r *http.Request) {
	manager, err := s.exportManager()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	suffix := strings.TrimSpace(r.URL.Query().Get("profile"))
	if suffix == "" {
		suffix = strings.TrimSpace(r.URL.Query().Get("suffix"))
	}
	if suffix == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "profile is required")
		return
	}
	if !s.planExportSuffixes()[suffix] {
		writeError(w, http.StatusNotFound, "unknown_profile", fmt.Sprintf("Unknown profile %q", suffix))
		return
	}
	periods, err := manager.ListPeriods(r.Context(), suffix)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"suffix":  suffix,
		"months":  periods.Months,
		"weeks":   periods.Weeks,
		"current": periods.Current,
	})
}

func (s *Server) handlePlanExportJobs(w http.ResponseWriter, r *http.Request) {
	manager, err := s.exportManager()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	query := r.URL.Query()
	result, err := manager.ListJobs(r.Context(), export.ListOptions{
		Page:     intQuery(query, "page", 0),
		PageSize: intQuery(query, "pageSize", 10),
		Suffix:   strings.TrimSpace(query.Get("suffix")),
		Status:   strings.TrimSpace(query.Get("status")),
		Period:   strings.TrimSpace(query.Get("period")),
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"jobs":     result.Jobs,
		"total":    result.Total,
		"page":     result.Page,
		"pageSize": result.PageSize,
		"pages":    result.Pages,
		"statuses": result.Statuses,
		"plans":    result.Plans,
	})
}

func (s *Server) handlePlanExportJob(w http.ResponseWriter, r *http.Request) {
	manager, err := s.exportManager()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	job, err := manager.GetJob(r.Context(), id)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if job == nil {
		writeError(w, http.StatusNotFound, "not_found", "任务不存在或已被删除")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

func (s *Server) handlePlanExportFile(w http.ResponseWriter, r *http.Request) {
	manager, err := s.exportManager()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	query := r.URL.Query()
	path := ""
	if manager.HasBlob() {
		kind := strings.TrimSpace(query.Get("kind"))
		if kind == "" {
			kind = "html"
		}
		id := strings.TrimSpace(query.Get("job"))
		if id == "" {
			writeError(w, http.StatusBadRequest, "invalid_request", "job is required when object storage is enabled")
			return
		}
		rc, size, name, ctype, openErr := manager.OpenJobFile(r.Context(), id, kind)
		if openErr != nil {
			writeError(w, http.StatusNotFound, "not_found", "文件不存在或已被删除")
			return
		}
		defer rc.Close()
		disposition := "attachment"
		if kind == "html" && strings.EqualFold(query.Get("disposition"), "inline") {
			disposition = "inline"
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disposition, name))
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.Copy(w, rc)
		return
	}
	if id := strings.TrimSpace(query.Get("job")); id != "" {
		kind := strings.TrimSpace(query.Get("kind"))
		if kind == "" {
			kind = "html"
		}
		path, err = manager.FilePathForJob(r.Context(), id, kind)
	} else if name := strings.TrimSpace(query.Get("name")); name != "" {
		path, err = manager.FilePath(name)
	} else {
		writeError(w, http.StatusBadRequest, "invalid_request", "job or name is required")
		return
	}
	if err != nil {
		writeError(w, http.StatusNotFound, "not_found", "文件不存在或已被删除")
		return
	}
	ext := strings.ToLower(filepath.Ext(path))
	contentType := "application/octet-stream"
	switch ext {
	case ".html":
		contentType = "text/html; charset=utf-8"
	case ".xlsx":
		contentType = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ".csv":
		contentType = "text/csv; charset=utf-8"
	}
	disposition := "attachment"
	if ext == ".html" && strings.EqualFold(query.Get("disposition"), "inline") {
		disposition = "inline"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("%s; filename=%q", disposition, filepath.Base(path)))
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, path)
}

func (s *Server) handlePlanExportStart(w http.ResponseWriter, r *http.Request) {
	manager, err := s.exportManager()
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	var payload struct {
		Profile string `json:"profile"`
		Suffix  string `json:"suffix"`
		Period  string `json:"period"`
		Value   string `json:"value"`
	}
	if !readJSON(w, r, &payload, 1<<20) {
		return
	}
	profile := strings.TrimSpace(payload.Profile)
	if profile == "" {
		profile = strings.TrimSpace(payload.Suffix)
	}
	period := strings.TrimSpace(payload.Period)
	value := strings.TrimSpace(payload.Value)
	switch {
	case profile == "":
		writeError(w, http.StatusBadRequest, "invalid_request", "profile is required")
		return
	case period == "":
		writeError(w, http.StatusBadRequest, "invalid_request", "period is required")
		return
	}
	job, err := manager.StartJob(r.Context(), export.StartParams{
		Profile: profile, Period: period, Value: value, CreatedBy: s.actor(r),
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "plan-export.create", profile,
		fmt.Sprintf("导出%s用量报告 %s~%s（任务 %s）", periodLabel(period), job.From, job.To, job.ID))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": job})
}

func periodLabel(period string) string {
	if period == "week" {
		return "周度"
	}
	return "月度"
}

func intQuery(query map[string][]string, key string, fallback int) int {
	raw := ""
	if values := query[key]; len(values) > 0 {
		raw = strings.TrimSpace(values[0])
	}
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return parsed
}
