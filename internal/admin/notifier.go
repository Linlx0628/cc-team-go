package admin

import (
	"fmt"
	"net/http"
	"strings"

	"cc-team-go/internal/config"
	"cc-team-go/internal/notifier"
)

// notifierMask is the placeholder returned for configured credentials.
const notifierMask = "***"

// notifierView renders the notifier configuration with secrets masked.
func (s *Server) notifierView(cfg *config.Config) map[string]any {
	view := toMap(cfg.Notifier)
	for key, raw := range view {
		if !notifierSecretKeys[strings.ToLower(key)] {
			continue
		}
		if strings.TrimSpace(fmt.Sprint(raw)) != "" {
			view[key] = notifierMask
		}
	}
	return view
}

// handleNotifierGet serves GET /api/notifier.
func (s *Server) handleNotifierGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"notifier": s.notifierView(cfg),
		"enabled":  cfg.Notifier.Enabled,
		"channels": strings.Join(configuredNotifierChannels(cfg.Notifier), ","),
	})
}

// configuredNotifierChannels lists channels with at least one credential.
func configuredNotifierChannels(cfg config.NotifierConfig) []string {
	var out []string
	if strings.TrimSpace(cfg.FeishuWebhook) != "" {
		out = append(out, "feishu")
	}
	if strings.TrimSpace(cfg.DingtalkWebhook) != "" {
		out = append(out, "dingtalk")
	}
	if strings.TrimSpace(cfg.WecomWebhook) != "" {
		out = append(out, "wecom")
	}
	if strings.TrimSpace(cfg.ServerchanSendKey) != "" {
		out = append(out, "serverchan")
	}
	if strings.TrimSpace(cfg.BarkDeviceKey) != "" {
		out = append(out, "bark")
	}
	if strings.TrimSpace(cfg.SMTPHost) != "" && strings.TrimSpace(cfg.SMTPTo) != "" {
		out = append(out, "smtp")
	}
	return out
}

// notifierPatch extracts the notifier object from a save/test body.
func notifierPatch(body map[string]any) map[string]any {
	if raw, ok := body["notifier"]; ok {
		return toMap(raw)
	}
	return body
}

// applyNotifierPatch merges a patch into dst, keeping the stored secrets when
// the client echoes the mask or leaves a secret empty.
func (s *Server) applyNotifierPatch(dst *config.NotifierConfig, patch map[string]any) error {
	clean := cloneMap(patch)
	for key := range clean {
		if !notifierSecretKeys[strings.ToLower(key)] {
			continue
		}
		text := strings.TrimSpace(fmt.Sprint(clean[key]))
		if text == "" || text == notifierMask || strings.Contains(text, "****") {
			delete(clean, key)
		}
	}
	if err := applySectionSecrets(dst, clean, notifierSecretKeys); err != nil {
		return err
	}
	return clampNotifier(dst)
}

// handleNotifierSave serves POST /api/notifier/save.
func (s *Server) handleNotifierSave(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	patch := notifierPatch(body)
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		return s.applyNotifierPatch(&next.Notifier, patch)
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	cfg := s.cfg.Current()
	s.auditCategory(r, "admin", "notifier.save", "notifier", fmt.Sprintf("enabled=%v channels=%s", cfg.Notifier.Enabled, strings.Join(configuredNotifierChannels(cfg.Notifier), ",")))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "notifier": s.notifierView(cfg), "enabled": cfg.Notifier.Enabled, "configVersion": s.cfg.Version()})
}

// handleNotifierTest serves POST /api/notifier/test. It sends one test
// message per configured channel using the submitted (possibly unsaved)
// settings and reports per-channel errors.
func (s *Server) handleNotifierTest(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	testCfg := s.cfg.Current().Notifier
	if err := s.applyNotifierPatch(&testCfg, notifierPatch(body)); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	tester := notifier.New(func() config.NotifierConfig { return testCfg }, nil, s.log)
	result := tester.SendTest(r.Context())
	errorsOut := result.Errors
	if errorsOut == nil {
		errorsOut = map[string]string{}
	}
	sent := result.Sent
	if sent == nil {
		sent = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      len(errorsOut) == 0,
		"skipped": result.Skipped,
		"sent":    sent,
		"errors":  errorsOut,
	})
}
