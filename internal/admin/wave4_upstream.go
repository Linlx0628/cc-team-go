package admin

// wave4_upstream.go implements the upstream-quota control-plane endpoints:
//
//	GET  /api/upstream-quota                  全量余额/额度快照（带缓存）
//	GET  /api/upstream-quota/config           配置 DTO（密钥掩码）+ 平台目录
//	POST /api/upstream-quota/save             白名单字段保存（掩码回填真实密钥）
//	POST /api/upstream-quota/refresh          强制刷新单个平台或全量
//	POST /api/upstream-quota/console-login/start|poll|clear
//	                                          ——Go 版未迁移，明确返回 501
//
// 语义对齐旧 server.mjs:5153-5320 与 internal/upstreamquota 的 Service。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// upstreamAllowedFields is the save whitelist. Unknown top-level keys are a
// hard error so a stale SPA cannot silently write fields the server ignores.
var upstreamAllowedFields = map[string]bool{
	"enabled":            true,
	"autoRefreshMinutes": true,
	"cacheSeconds":       true,
	"timeoutMs":          true,
	"alertPercent":       true,
	"providers":          true,
	"sites":              true,
}

// handleUpstreamQuotaSnapshot serves GET /api/upstream-quota.
func (s *Server) handleUpstreamQuotaSnapshot(w http.ResponseWriter, r *http.Request) {
	svc := s.upstreamService()
	// 首屏最多等 4 秒：冷启动巡检通常要更久，超时后返回「巡检进行中」占位，
	// 由前端下一次轮询（60s）或手动刷新取完整结果。
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	snap, err := svc.Snapshot(ctx)
	if err != nil {
		s.writeUpstreamError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"snapshot": snap,
		"catalog":  svc.Catalog(),
	})
}

// handleUpstreamQuotaConfig serves GET /api/upstream-quota/config. Secrets are
// always masked; the SPA sends the masked value back on save and the server
// restores the real secret from the current configuration.
func (s *Server) handleUpstreamQuotaConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"config":  upstreamConfigDTO(cfg),
		"catalog": s.upstreamService().Catalog(),
	})
}

// handleUpstreamQuotaSave serves POST /api/upstream-quota/save.
func (s *Server) handleUpstreamQuotaSave(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	for key := range body {
		if !upstreamAllowedFields[key] {
			writeError(w, http.StatusBadRequest, "invalid_request", "不支持的配置字段："+key)
			return
		}
	}
	changed := sortedKeys(body)
	err := s.updateUpstreamQuota(r.Context(), func(uq *config.UpstreamQuotaConfig) error {
		if v, ok := body["enabled"]; ok {
			b, isBool := v.(bool)
			if !isBool {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "enabled 必须是布尔值")
			}
			uq.Enabled = b
		}
		for field, dst := range map[string]*int{
			"autoRefreshMinutes": &uq.AutoRefreshMinutes,
			"cacheSeconds":       &uq.CacheSeconds,
			"timeoutMs":          &uq.TimeoutMS,
			"alertPercent":       &uq.AlertPercent,
		} {
			v, present := body[field]
			if !present {
				continue
			}
			n, isNum := numberInt64(v)
			if !isNum {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "%s 必须是整数", field)
			}
			*dst = int(n)
		}
		if v, present := body["providers"]; present {
			if _, err := providersFromAny(v); err != nil {
				return err
			}
			restored := restoreMaskedSecrets(providersToAny(uq.Providers), v)
			merged, err := providersFromAny(restored)
			if err != nil {
				return err
			}
			uq.Providers = merged
		}
		if v, present := body["sites"]; present {
			restored := restoreMaskedSecrets(sitesToAny(uq.Sites), v)
			sites, err := sitesFromAny(restored)
			if err != nil {
				return err
			}
			uq.Sites = sites
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "upstream_quota.save", "config",
		jsonDetail(map[string]any{"fields": changed, "hasSecrets": body["providers"] != nil || body["sites"] != nil}))
	s.upstreamService().ClearCache("")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"config":  upstreamConfigDTO(s.cfg.Current()),
		"catalog": s.upstreamService().Catalog(),
	})
}

// handleUpstreamQuotaRefresh serves POST /api/upstream-quota/refresh.
func (s *Server) handleUpstreamQuotaRefresh(w http.ResponseWriter, r *http.Request) {
	raw, err := readBody(w, r, 1<<20)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "读取请求体失败")
		return
	}
	body := map[string]any{}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
			return
		}
	}
	svc := s.upstreamService()
	id, _ := body["id"].(string)
	if strings.TrimSpace(id) != "" {
		status, err := svc.Status(r.Context(), strings.TrimSpace(id))
		if err != nil {
			s.writeUpstreamError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "provider": status})
		return
	}
	snap, err := svc.Snapshot(r.Context())
	if err != nil {
		s.writeUpstreamError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "snapshot": snap})
}

// Console login relies on an in-process browser-login bridge (state map, local
// callback socket). The multi-instance Go server has no equivalent yet, so the
// three endpoints stay explicit 501s instead of disappearing from the API.
func (s *Server) handleConsoleLoginStart(w http.ResponseWriter, r *http.Request) {
	s.writeNotImplemented(w, r, "上游控制台登录（console-login/start）依赖进程内浏览器登录桥，尚未迁移")
}

func (s *Server) handleConsoleLoginPoll(w http.ResponseWriter, r *http.Request) {
	s.writeNotImplemented(w, r, "上游控制台登录（console-login/poll）依赖进程内浏览器登录桥，尚未迁移")
}

func (s *Server) handleConsoleLoginClear(w http.ResponseWriter, r *http.Request) {
	s.writeNotImplemented(w, r, "上游控制台登录（console-login/clear）依赖进程内浏览器登录桥，尚未迁移")
}

// ---------------------------------------------------------------------------
// DTO helpers
// ---------------------------------------------------------------------------

// upstreamConfigDTO renders the upstreamQuota section for the admin SPA. All
// credentials are masked with the same helper used by the settings page.
func upstreamConfigDTO(cfg *config.Config) map[string]any {
	uq := cfg.UpstreamQuota
	providers := map[string]any{}
	for id, p := range uq.Providers {
		if p == nil {
			continue
		}
		providers[id] = upstreamProviderDTO(p)
	}
	sites := make([]map[string]any, 0, len(uq.Sites))
	for _, site := range uq.Sites {
		if site == nil {
			continue
		}
		sites = append(sites, upstreamSiteDTO(site))
	}
	return map[string]any{
		"enabled":            uq.Enabled,
		"autoRefreshMinutes": uq.AutoRefreshMinutes,
		"cacheSeconds":       uq.CacheSeconds,
		"timeoutMs":          uq.TimeoutMS,
		"alertPercent":       uq.AlertPercent,
		"providers":          providers,
		"sites":              sites,
	}
}

func upstreamProviderDTO(p *config.UpstreamProvider) map[string]any {
	out := map[string]any{
		"enabled":       p.Enabled,
		"keySource":     p.KeySource,
		"apiKey":        maskSecret(p.APIKey),
		"profileSuffix": p.ProfileSuffix,
		"memberKey":     maskSecret(p.MemberKey),
		"baseUrl":       p.BaseURL,
		"label":         p.Label,
		"extra":         maskedExtra(p.Extra),
	}
	return out
}

func upstreamSiteDTO(site *config.UpstreamSite) map[string]any {
	return map[string]any{
		"key":           site.Key,
		"type":          site.Type,
		"label":         site.Label,
		"enabled":       site.Enabled,
		"keySource":     site.KeySource,
		"apiKey":        maskSecret(site.APIKey),
		"profileSuffix": site.ProfileSuffix,
		"memberKey":     maskSecret(site.MemberKey),
		"baseUrl":       site.BaseURL,
		"extra":         maskedExtra(site.Extra),
	}
}

// maskedExtra masks only keys that look like credentials; plain options such as
// a region or page path stay readable for the SPA.
func maskedExtra(extra map[string]string) map[string]any {
	if len(extra) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(extra))
	for k, v := range extra {
		if looksSecretKey(k) {
			out[k] = maskSecret(v)
			continue
		}
		out[k] = v
	}
	return out
}

func looksSecretKey(k string) bool {
	lower := strings.ToLower(k)
	for _, part := range []string{"key", "token", "secret", "password", "cookie", "auth"} {
		if strings.Contains(lower, part) {
			return true
		}
	}
	return false
}

// providersFromAny decodes an arbitrary JSON value into provider configs.
func providersFromAny(v any) (map[string]*config.UpstreamProvider, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "providers 格式无效")
	}
	out := map[string]*config.UpstreamProvider{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "providers 格式无效：%v", err)
	}
	return out, nil
}

func sitesFromAny(v any) ([]*config.UpstreamSite, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "sites 格式无效")
	}
	out := []*config.UpstreamSite{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "sites 格式无效：%v", err)
	}
	return out, nil
}

// providersToAny / sitesToAny convert typed config to the generic JSON shape
// expected by restoreMaskedSecrets.
func providersToAny(m map[string]*config.UpstreamProvider) any {
	raw, err := json.Marshal(m)
	if err != nil {
		return map[string]any{}
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{}
	}
	return out
}

func sitesToAny(sites []*config.UpstreamSite) any {
	raw, err := json.Marshal(sites)
	if err != nil {
		return []any{}
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return []any{}
	}
	return out
}
