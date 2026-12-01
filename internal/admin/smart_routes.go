package admin

import (
	"net/http"

	"cc-team-go/internal/config"
)

func (s *Server) registerSmartRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/smart-routing", s.adminRead(s.handleSmartRoutingGet))
	mux.Handle("POST /api/smart-routing", s.adminWrite(s.handleSmartRoutingSave))
}

func (s *Server) handleSmartRoutingGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	out := map[string]any{"config": cfg.SmartRouting}
	if s.gw != nil {
		rows, scores, updated := s.gw.SmartRoutingData()
		out["signals"] = rows
		out["scores"] = scores
		out["updatedAt"] = updated
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSmartRoutingSave(w http.ResponseWriter, r *http.Request) {
	var in config.SmartRoutingConfig
	if !readJSON(w, r, &in, 1<<16) {
		return
	}
	switch in.Mode {
	case "off", "observe", "active":
	default:
		writeError(w, http.StatusBadRequest, "invalid_mode", "mode 必须是 off/observe/active")
		return
	}
	if in.WindowSeconds < 10 || in.WindowSeconds > 3600 {
		writeError(w, http.StatusBadRequest, "invalid_window", "窗口必须是 10–3600 秒")
		return
	}
	if in.WeightLatency <= 0 || in.WeightErrors <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_weight", "权重必须大于 0")
		return
	}
	if err := s.cfg.Update(r.Context(), func(c *config.Config) error {
		c.SmartRouting = in
		return nil
	}); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditCategory(r, "admin", "smart-routing.config.save", "smartRouting", "保存智能路由设置")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": in})
}
