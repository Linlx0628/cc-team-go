package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// Secret key sets used to mask credentials in the settings view and to restore
// masked values that clients send back unchanged.
var (
	notifierSecretKeys = map[string]bool{
		"serverchansendkey": true,
		"barkdevicekey":     true,
		"smtppass":          true,
	}
	upstreamSecretKeys = map[string]bool{
		"apikey":        true,
		"memberkey":     true,
		"sessiontoken":  true,
		"consolecookie": true,
		"accesstoken":   true,
		"refreshtoken":  true,
		"cookie":        true,
		"password":      true,
		"secret":        true,
	}
	codeReviewSecretKeys = map[string]bool{
		"providerkey":   true,
		"apikeys":       true,
		"webhooksecret": true,
		"credential":    true,
	}
)

// settingsTopLevelKeys is the whitelist of sections this endpoint may modify.
// Credentials, sessions and listen/database wiring are deliberately excluded.
var settingsTopLevelKeys = map[string]bool{
	"proxy":                 true,
	"autoQuotaAdjust":       true,
	"defaultProfileGroup":   true,
	"responsesProfileGroup": true,
	"restrictGroupSuffix":   true,
	"pointSettings":         true,
	"checkIn":               true,
	"quotaRequest":          true,
	"productionTracking":    true,
	"notifier":              true,
	"upstreamQuota":         true,
	"codeReview":            true,
	"imageBridge":           true,
	"schedule":              true,
	"scheduleGroups":        true,
	"scheduleRules":         true,
	"scheduleOverride":      true,
}

// handleSettingsGet serves GET /api/settings with every credential masked.
func (s *Server) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	writeJSON(w, http.StatusOK, s.settingsView(cfg))
}

// settingsView builds the masked settings document returned to the admin SPA.
func (s *Server) settingsView(cfg *config.Config) map[string]any {
	settings := map[string]any{
		"version":  cfg.Version,
		"port":     cfg.Port,
		"server":   toMap(cfg.Server),
		"database": s.databaseView(cfg),
		"redis":    s.redisView(cfg),
		"state":    toMap(cfg.State),
		"blob":     s.blobView(cfg),
		"admin": map[string]any{
			"username":        adminUsername(cfg),
			"authDisabled":    s.auth.AuthDisabled(),
			"hasPassword":     hasPassword(cfg),
			"cookieSecure":    cfg.Admin.CookieSecure,
			"sessionTtlHours": cfg.Admin.SessionTTLHours,
		},
		"log":                 toMap(cfg.Log),
		"proxy":               toMap(cfg.Proxy),
		"autoQuotaAdjust":     toMap(cfg.AutoQuotaAdjust),
		"restrictGroupSuffix": cfg.RestrictGroupSuffix,
		"checkIn":             toMap(cfg.CheckIn),
		"quotaRequest":        toMap(cfg.QuotaRequest),
		"productionTracking":  toMap(cfg.ProductionTracking),
		"pointSettings":       toMap(cfg.PointSettings),
		"imageBridge":         toMap(cfg.ImageBridge),
		"notifier":            sanitizeSecrets(toMap(cfg.Notifier), notifierSecretKeys),
		"upstreamQuota":       sanitizeSecrets(toMap(cfg.UpstreamQuota), upstreamSecretKeys),
		"codeReview":          sanitizeSecrets(toMap(cfg.CodeReview), codeReviewSecretKeys),
		"schedule": map[string]any{
			"groups":   toAny(cfg.ScheduleGroups),
			"rules":    toAny(cfg.ScheduleRules),
			"override": toAny(cfg.ScheduleOverride),
		},
	}

	profiles := make(map[string]any, len(cfg.Profiles))
	for name, p := range cfg.Profiles {
		profiles[name] = profileView(name, p)
	}

	// 额度池在设置页需要「方案引用数」，与 GET /api/quota-pools 使用同一视图。
	quotaPools := make(map[string]any, len(cfg.QuotaPools))
	for _, name := range sortedKeys(cfg.QuotaPools) {
		quotaPools[name] = s.quotaPoolView(cfg, name, cfg.QuotaPools[name])
	}

	return map[string]any{
		"ok":                    true,
		"authDisabled":          s.auth.AuthDisabled(),
		"username":              adminUsername(cfg),
		"configVersion":         s.cfg.Version(),
		"settings":              settings,
		"profiles":              profiles,
		"users":                 toAny(cfg.Users),
		"quotaPools":            quotaPools,
		"defaultProfileGroup":   cfg.DefaultProfileGroup,
		"responsesProfileGroup": cfg.ResponsesProfileGroup,
		"profilePointLimits":    toAny(cfg.ProfilePointLimits),
		"pointBudgets":          toAny(cfg.PointBudgets),
		"imageBridge":           toAny(cfg.ImageBridge),
	}
}

func (s *Server) databaseView(cfg *config.Config) map[string]any {
	m := toMap(cfg.Database)
	m["dsn"] = maskDSN(cfg.Database.DSN)
	return m
}

func (s *Server) redisView(cfg *config.Config) map[string]any {
	m := toMap(cfg.Redis)
	m["url"] = maskDSN(cfg.Redis.URL)
	return m
}

func (s *Server) blobView(cfg *config.Config) map[string]any {
	m := toMap(cfg.Blob)
	if s3, ok := m["s3"].(map[string]any); ok {
		s3["accessKeyId"] = maskSecret(fmt.Sprint(s3["accessKeyId"]))
		s3["secretAccessKey"] = maskSecret(fmt.Sprint(s3["secretAccessKey"]))
	}
	return m
}

// profileView returns one profile with its upstream credentials masked.
func profileView(name string, p *config.Profile) map[string]any {
	if p == nil {
		return map[string]any{"name": name}
	}
	m := toMap(p)
	m["name"] = name
	m["upstream"] = maskUpstreamURL(p.Upstream)
	m["hasRealKey"] = upstreamHasCredentials(p.Upstream)
	return m
}

// handleSettingsSave serves POST /api/settings (JSON) and
// POST /api/settings-save (form). Only whitelisted, non-secret sections apply.
func (s *Server) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	payload, isForm, err := s.decodeSettingsPayload(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	var saved []string
	err = s.cfg.Update(r.Context(), func(next *config.Config) error {
		applied, err := applySettingsPayload(next, payload)
		if err != nil {
			return err
		}
		saved = applied
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}

	s.auditEvent(r, "settings.save", "config", "keys="+strings.Join(saved, ","))
	if isForm {
		http.Redirect(w, r, "/settings?saved=1", http.StatusFound)
		return
	}
	view := s.settingsView(s.cfg.Current())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"saved":         saved,
		"configVersion": view["configVersion"],
		"settings":      view["settings"],
	})
}

// handleRestrictGroupSuffix serves POST /api/restrict-group-suffix.
func (s *Server) handleRestrictGroupSuffix(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On      *bool `json:"on"`
		Enabled *bool `json:"enabled"`
	}
	if !readJSON(w, r, &body, 64<<10) {
		return
	}
	value := body.On
	if value == nil {
		value = body.Enabled
	}
	if value == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "on is required")
		return
	}
	err := s.cfg.Update(r.Context(), func(next *config.Config) error {
		next.RestrictGroupSuffix = *value
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "settings.restrict_suffix", "config", fmt.Sprintf("on=%t", *value))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restrictGroupSuffix": *value})
}

// decodeSettingsPayload accepts a JSON object or a urlencoded form with dotted
// keys ("proxy.maxRetries", "notifier.feishuWebhook", ...).
func (s *Server) decodeSettingsPayload(w http.ResponseWriter, r *http.Request) (map[string]any, bool, error) {
	contentType := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(contentType, "application/x-www-form-urlencoded") ||
		strings.Contains(contentType, "multipart/form-data") {
		// The CSRF middleware may already have parsed the form (r.ParseForm),
		// which consumes the request body; reuse that parsed form in that case.
		values := r.PostForm
		if values == nil {
			raw, err := readBody(w, r, 1<<20)
			if err != nil {
				return nil, true, fmt.Errorf("request body too large")
			}
			parsed, err := url.ParseQuery(string(raw))
			if err != nil {
				return nil, true, fmt.Errorf("invalid form body")
			}
			values = parsed
		}
		payload := map[string]any{}
		for key, vals := range values {
			if len(vals) == 0 || key == "_csrf" || key == "csrfToken" {
				continue
			}
			assignNested(payload, key, coerceFormValue(key, vals[len(vals)-1]))
		}
		return payload, true, nil
	}

	raw, err := readBody(w, r, 1<<20)
	if err != nil {
		return nil, false, fmt.Errorf("request body too large")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, false, nil
	}
	payload := map[string]any{}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false, fmt.Errorf("invalid JSON body")
	}
	return payload, false, nil
}

// applySettingsPayload validates and applies the whitelisted sections to next.
// It returns the list of section names that changed.
func applySettingsPayload(next *config.Config, payload map[string]any) ([]string, error) {
	patch := map[string]any{}
	for key, value := range payload {
		if settingsTopLevelKeys[key] {
			patch[key] = value
		}
	}
	// Flatten the nested schedule object onto the legacy top-level keys.
	if raw, ok := patch["schedule"].(map[string]any); ok {
		if v, exists := raw["groups"]; exists {
			patch["scheduleGroups"] = v
		}
		if v, exists := raw["rules"]; exists {
			patch["scheduleRules"] = v
		}
		if v, exists := raw["override"]; exists {
			patch["scheduleOverride"] = v
		}
	}

	var saved []string
	if v, ok := patch["proxy"]; ok {
		if err := applySection(&next.Proxy, toMap(v), nil); err != nil {
			return nil, err
		}
		clampProxy(&next.Proxy)
		saved = append(saved, "proxy")
	}
	if v, ok := patch["autoQuotaAdjust"]; ok {
		if err := applySection(&next.AutoQuotaAdjust, toMap(v), nil); err != nil {
			return nil, err
		}
		clampAutoQuotaAdjust(&next.AutoQuotaAdjust)
		saved = append(saved, "autoQuotaAdjust")
	}
	if v, ok := patch["pointSettings"]; ok {
		if err := applySection(&next.PointSettings, toMap(v), nil); err != nil {
			return nil, err
		}
		if err := clampPointSettings(&next.PointSettings); err != nil {
			return nil, err
		}
		saved = append(saved, "pointSettings")
	}
	if v, ok := patch["checkIn"]; ok {
		if err := applySection(&next.CheckIn, toMap(v), nil); err != nil {
			return nil, err
		}
		clampCheckIn(&next.CheckIn)
		saved = append(saved, "checkIn")
	}
	if v, ok := patch["quotaRequest"]; ok {
		if err := applySection(&next.QuotaRequest, toMap(v), nil); err != nil {
			return nil, err
		}
		clampInt(&next.QuotaRequest.WeeklyLimit, 0, 1000)
		saved = append(saved, "quotaRequest")
	}
	if v, ok := patch["productionTracking"]; ok {
		if err := applySection(&next.ProductionTracking, toMap(v), nil); err != nil {
			return nil, err
		}
		saved = append(saved, "productionTracking")
	}
	if v, ok := patch["notifier"]; ok {
		if err := applySectionSecrets(&next.Notifier, toMap(v), notifierSecretKeys); err != nil {
			return nil, err
		}
		if err := clampNotifier(&next.Notifier); err != nil {
			return nil, err
		}
		saved = append(saved, "notifier")
	}
	if v, ok := patch["upstreamQuota"]; ok {
		if err := applySectionSecrets(&next.UpstreamQuota, toMap(v), upstreamSecretKeys); err != nil {
			return nil, err
		}
		if err := clampUpstreamQuota(&next.UpstreamQuota); err != nil {
			return nil, err
		}
		saved = append(saved, "upstreamQuota")
	}
	if v, ok := patch["codeReview"]; ok {
		if err := applyCodeReview(&next.CodeReview, toMap(v)); err != nil {
			return nil, err
		}
		saved = append(saved, "codeReview")
	}
	if v, ok := patch["imageBridge"]; ok {
		if err := applySection(&next.ImageBridge, toMap(v), nil); err != nil {
			return nil, err
		}
		if next.ImageBridge.Profile != "" && next.Profiles[next.ImageBridge.Profile] == nil {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "imageBridge.profile %q does not exist", next.ImageBridge.Profile)
		}
		saved = append(saved, "imageBridge")
	}
	if v, ok := patch["restrictGroupSuffix"]; ok {
		flag, parsed := parseBoolValue(v)
		if !parsed {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "restrictGroupSuffix must be a boolean")
		}
		next.RestrictGroupSuffix = flag
		saved = append(saved, "restrictGroupSuffix")
	}
	if v, ok := patch["defaultProfileGroup"]; ok {
		names, err := stringList(v)
		if err != nil {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "defaultProfileGroup must be a list of profile names")
		}
		if err := applyAnthropicGroup(next, names); err != nil {
			return nil, err
		}
		saved = append(saved, "defaultProfileGroup")
	}
	if v, ok := patch["responsesProfileGroup"]; ok {
		names, err := stringList(v)
		if err != nil {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "responsesProfileGroup must be a list of profile names")
		}
		if err := applyResponsesGroup(next, names); err != nil {
			return nil, err
		}
		saved = append(saved, "responsesProfileGroup")
	}
	if _, ok := patch["scheduleGroups"]; ok {
		if err := applyScheduleGroups(next, toMap(patch["scheduleGroups"])); err != nil {
			return nil, err
		}
		saved = append(saved, "scheduleGroups")
	}
	if _, ok := patch["scheduleRules"]; ok {
		if err := applyScheduleRules(next, toMap(patch["scheduleRules"])); err != nil {
			return nil, err
		}
		saved = append(saved, "scheduleRules")
	}
	if _, ok := patch["scheduleOverride"]; ok {
		if err := applyScheduleOverride(next, toMap(patch["scheduleOverride"])); err != nil {
			return nil, err
		}
		saved = append(saved, "scheduleOverride")
	}
	if len(saved) == 0 {
		return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "no supported settings were provided")
	}
	return saved, nil
}

// applySection merges patch into *dst, restoring masked credentials and
// decoding the result back into the typed struct.
func applySection[T any](dst *T, patch map[string]any, secretKeys map[string]bool) error {
	old := toMap(*dst)
	merged := mergeMaps(old, patch)
	var out T
	if err := unmarshalInto(merged, &out); err != nil {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid settings payload: %v", err)
	}
	*dst = out
	return nil
}

// applySectionSecrets is applySection plus restoration of masked credentials.
func applySectionSecrets[T any](dst *T, patch map[string]any, secretKeys map[string]bool) error {
	old := toMap(*dst)
	merged := mergeMaps(old, patch)
	if restored, ok := restoreMaskedSecrets(old, merged).(map[string]any); ok {
		merged = restored
	}
	var out T
	if err := unmarshalInto(merged, &out); err != nil {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid settings payload: %v", err)
	}
	*dst = out
	return nil
}

// ---- field clamping / normalization ----

func clampInt(v *int, lo, hi int) {
	if *v < lo {
		*v = lo
	}
	if *v > hi {
		*v = hi
	}
}

func clampInt64(v *int64, lo, hi int64) {
	if *v < lo {
		*v = lo
	}
	if *v > hi {
		*v = hi
	}
}

func clampFloat(v *float64, lo, hi float64) {
	if *v < lo {
		*v = lo
	}
	if *v > hi {
		*v = hi
	}
}

var defaultRetryableStatusCodes = []int{429, 502, 503, 504}

func clampProxy(p *config.ProxyConfig) {
	clampInt(&p.Timeout, 10000, 600000)
	clampInt(&p.StreamTimeout, 60000, 1800000)
	clampInt(&p.MaxRetries, 0, 10)
	clampInt(&p.RetryDelay, 100, 30000)
	clampInt(&p.MaxConcurrentPerUser, 1, 50)
	clampInt(&p.RateLimitPerMinute, 1, 600)
	clampInt(&p.CircuitBreakerFailures, 1, 50)
	clampInt(&p.CircuitBreakerCooldown, 1000, 300000)
	clampInt(&p.RateLimitFallbackSeconds, 1, 3600)
	clampInt(&p.StreamIdleTimeout, 1000, 600000)
	clampInt(&p.StickySessionTTLSeconds, 0, 86400)
	clampInt(&p.IPRateLimitPerMinute, 0, 100000)
	clampInt(&p.UploadBudgetAttempts, 0, 100)
	clampInt(&p.UploadBudgetBytesMult, 1, 1000)
	clampInt64(&p.MaxRequestBodyBytes, 0, 1<<30)
	clampInt64(&p.UploadBudgetMinBytes, 0, 1<<30)
	if len(p.RetryableStatusCodes) == 0 {
		p.RetryableStatusCodes = append([]int(nil), defaultRetryableStatusCodes...)
	}
	seen := map[int]bool{}
	codes := make([]int, 0, len(p.RetryableStatusCodes))
	for _, code := range p.RetryableStatusCodes {
		if code < 100 || code > 599 || seen[code] {
			continue
		}
		seen[code] = true
		codes = append(codes, code)
	}
	p.RetryableStatusCodes = codes
}

func clampAutoQuotaAdjust(a *config.AutoQuotaAdjustConfig) {
	clampInt(&a.EvaluationPeriodDays, 1, 90)
	clampFloat(&a.HitThreshold, 0.5, 1)
	clampFloat(&a.TriggerRate, 0.3, 1)
	clampFloat(&a.IncreaseFactor, 1, 10)
	clampFloat(&a.SafetyFactor, 0, 10)
	clampFloat(&a.MaxIncreaseFactor, 1, 10)
	clampInt64(&a.MaxAutoQuota, 0, 1_000_000_000_000)
	clampInt(&a.CooldownDays, 0, 365)
}

func clampPointSettings(p *config.PointSettings) error {
	switch p.DefaultPeriod {
	case "day", "week", "month":
	case "":
		p.DefaultPeriod = "month"
	default:
		return apiErrorf(http.StatusBadRequest, "invalid_request", "pointSettings.defaultPeriod must be day, week or month")
	}
	clampFloat(&p.CacheReadFactor, 0, 1)
	clampFloat(&p.CacheWriteFactor, 0, 1)
	return nil
}

func clampCheckIn(c *config.CheckInConfig) {
	if c.MinTokens < 0 {
		c.MinTokens = 0
	}
	if c.MaxTokens < c.MinTokens {
		c.MaxTokens = c.MinTokens
	}
	if c.PointMinPoints < 0 {
		c.PointMinPoints = 0
	}
	if c.PointMaxPoints < c.PointMinPoints {
		c.PointMaxPoints = c.PointMinPoints
	}
}

func clampNotifier(n *config.NotifierConfig) error {
	clampInt(&n.MinIntervalSeconds, 0, 86400)
	clampInt(&n.SMTPPort, 1, 65535)
	webhooks := []struct {
		name  string
		value string
	}{
		{"feishuWebhook", n.FeishuWebhook},
		{"dingtalkWebhook", n.DingtalkWebhook},
		{"wecomWebhook", n.WecomWebhook},
	}
	for _, item := range webhooks {
		if trimmed := strings.TrimSpace(item.value); trimmed != "" && !isHTTPURL(trimmed) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "notifier.%s must be an http(s) URL", item.name)
		}
	}
	if host := strings.TrimSpace(n.SMTPHost); host != "" && strings.ContainsAny(host, " \r\n") {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "notifier.smtpHost must not contain whitespace")
	}
	return nil
}

func clampUpstreamQuota(u *config.UpstreamQuotaConfig) error {
	clampInt(&u.AutoRefreshMinutes, 0, 1440)
	clampInt(&u.CacheSeconds, 0, 86400)
	clampInt(&u.TimeoutMS, 1000, 60000)
	clampInt(&u.AlertPercent, 1, 100)
	for id, provider := range u.Providers {
		if provider == nil {
			delete(u.Providers, id)
			continue
		}
		if provider.BaseURL != "" && !isHTTPURL(provider.BaseURL) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "upstreamQuota.providers.%s.baseUrl must be an http(s) URL", id)
		}
	}
	if len(u.Sites) > 60 {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "upstreamQuota.sites supports at most 60 entries")
	}
	seenSites := map[string]bool{}
	for _, site := range u.Sites {
		if site == nil {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "upstreamQuota.sites must not contain null entries")
		}
		site.Key = strings.ToLower(strings.TrimSpace(site.Key))
		if site.Key == "" || len(site.Key) > 24 {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "upstreamQuota site keys must be 1..24 characters")
		}
		if seenSites[site.Key] {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "duplicate upstreamQuota site key %q", site.Key)
		}
		seenSites[site.Key] = true
		if site.BaseURL != "" && !isHTTPURL(site.BaseURL) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "upstreamQuota site %q baseUrl must be an http(s) URL", site.Key)
		}
	}
	return nil
}

func applyCodeReview(dst *config.CodeReviewConfig, patch map[string]any) error {
	safe := cloneMap(patch)
	// Credentials are owned by dedicated flows; ignore them here.
	delete(safe, "providerKey")
	delete(safe, "apiKeys")
	delete(safe, "webhookSecret")
	delete(safe, "repos")
	if err := applySection(dst, safe, nil); err != nil {
		return err
	}
	clampInt(&dst.PerRepoDiskLimitMB, 0, 1_000_000)
	clampInt(&dst.MaxParallelJobs, 1, 8)
	clampInt(&dst.DefaultTimeoutMinutes, 1, 600)
	clampInt(&dst.DefaultConcurrency, 1, 100)
	clampInt64(&dst.DefaultMaxTokensBudget, 0, 1_000_000_000)
	clampInt(&dst.AutoResumeRounds, 0, 100)
	clampInt(&dst.LLMRequestTimeoutSeconds, 60, 3600)
	clampInt(&dst.ColdStartCommits, 0, 500)
	clampInt64(&dst.DailyTokenBudget, 0, 1_000_000_000_000)
	clampInt(&dst.RunRetentionDays, 1, 3650)
	clampInt(&dst.KeepRunsPerRepo, 0, 100000)
	clampInt(&dst.WebhookDebounceSeconds, 0, 86400)
	switch dst.NotifyOn {
	case "always", "failure", "never":
	case "":
		dst.NotifyOn = "always"
	default:
		return apiErrorf(http.StatusBadRequest, "invalid_request", "codeReview.notifyOn must be always, failure or never")
	}
	switch dst.ProviderProtocol {
	case "anthropic", "responses":
	case "":
	default:
		return apiErrorf(http.StatusBadRequest, "invalid_request", "codeReview.providerProtocol must be anthropic or responses")
	}
	if dst.ProviderURL != "" && !isHTTPURL(dst.ProviderURL) {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "codeReview.providerUrl must be an http(s) URL")
	}
	return nil
}

// applyAnthropicGroup replaces the anthropic failover chain. The first member
// becomes the default profile.
func applyAnthropicGroup(next *config.Config, names []string) error {
	names = dedupeStrings(names)
	if len(names) == 0 {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "defaultProfileGroup must contain at least one profile")
	}
	for _, name := range names {
		p := next.Profiles[name]
		if p == nil {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile %q does not exist", name)
		}
		if p.Protocol != config.ProtocolAnthropic {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile %q is not an anthropic profile", name)
		}
	}
	next.DefaultProfileGroup = names
	for name, p := range next.Profiles {
		if p.Protocol == config.ProtocolAnthropic {
			p.IsDefault = name == names[0]
		}
	}
	return nil
}

// applyResponsesGroup replaces the responses failover chain. It may be empty.
func applyResponsesGroup(next *config.Config, names []string) error {
	names = dedupeStrings(names)
	for _, name := range names {
		p := next.Profiles[name]
		if p == nil {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile %q does not exist", name)
		}
		if p.Protocol != config.ProtocolResponses {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "profile %q is not a responses profile", name)
		}
	}
	next.ResponsesProfileGroup = names
	for name, p := range next.Profiles {
		if p.Protocol == config.ProtocolResponses {
			p.IsDefault = len(names) > 0 && name == names[0]
		}
	}
	return nil
}

// ---- schedule ----

func applyScheduleGroups(next *config.Config, patch map[string]any) error {
	merged := mergeMaps(toAny(next.ScheduleGroups).(map[string]any), patch)
	var groups map[string]map[string]*config.ScheduleGroup
	if err := unmarshalInto(merged, &groups); err != nil {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid scheduleGroups payload: %v", err)
	}
	for proto, list := range groups {
		if proto != string(config.ProtocolAnthropic) && proto != string(config.ProtocolResponses) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "unknown schedule protocol %q", proto)
		}
		for name, group := range list {
			if group == nil {
				delete(list, name)
				continue
			}
			trimmed := strings.TrimSpace(name)
			if trimmed == "" || len(trimmed) > 24 || strings.HasPrefix(trimmed, "@") {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule group %q must be 1..24 characters and not start with @", name)
			}
			if trimmed != name {
				delete(list, name)
				group.Protocol = config.Protocol(proto)
				list[trimmed] = group
				name = trimmed
			}
			group.Members = dedupeStrings(group.Members)
			if len(group.Members) == 0 {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule group %q must contain at least one member", name)
			}
			for _, member := range group.Members {
				profile := next.Profiles[member]
				if profile == nil {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule group %q references unknown profile %q", name, member)
				}
				if string(profile.Protocol) != proto {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule group %q member %q belongs to another protocol", name, member)
				}
			}
		}
	}
	next.ScheduleGroups = groups
	return ensureScheduleReferences(next)
}

func applyScheduleRules(next *config.Config, patch map[string]any) error {
	merged := mergeMaps(toAny(next.ScheduleRules).(map[string]any), patch)
	var rules map[string][]config.ScheduleRule
	if err := unmarshalInto(merged, &rules); err != nil {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid scheduleRules payload: %v", err)
	}
	for proto, list := range rules {
		if proto != string(config.ProtocolAnthropic) && proto != string(config.ProtocolResponses) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "unknown schedule protocol %q", proto)
		}
		for i := range list {
			rule := &list[i]
			rule.Days = normalizeRuleDays(rule.Days)
			rule.Start = strings.TrimSpace(rule.Start)
			rule.End = strings.TrimSpace(rule.End)
			if rule.Start == "" && rule.End == "" {
				// all-day window
			} else if rule.Start == "" || rule.End == "" {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule rule %d: start and end must be provided together", i+1)
			} else {
				if !validClock(rule.Start) || !validClock(rule.End) {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule rule %d: start/end must use HH:mm", i+1)
				}
				if rule.Start == rule.End {
					return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule rule %d: start and end must differ", i+1)
				}
			}
			rule.Group = strings.TrimSpace(rule.Group)
			if rule.Group == "" {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule rule %d: group is required", i+1)
			}
		}
		rules[proto] = list
	}
	next.ScheduleRules = rules
	return ensureScheduleReferences(next)
}

func applyScheduleOverride(next *config.Config, patch map[string]any) error {
	merged := mergeMaps(toAny(next.ScheduleOverride).(map[string]any), patch)
	var override map[string]*config.ScheduleOverride
	if err := unmarshalInto(merged, &override); err != nil {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid scheduleOverride payload: %v", err)
	}
	for proto, item := range override {
		if item == nil || strings.TrimSpace(item.Group) == "" {
			delete(override, proto)
			continue
		}
		item.Protocol = proto
		item.Group = strings.TrimSpace(item.Group)
		if strings.TrimSpace(item.Until) != "" {
			if _, err := time.Parse(time.RFC3339, item.Until); err != nil {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "scheduleOverride.%s.until must be an RFC3339 timestamp", proto)
			}
		}
	}
	next.ScheduleOverride = override
	return ensureScheduleReferences(next)
}

// ensureScheduleReferences verifies that every rule and override points at an
// existing group of the same protocol.
func ensureScheduleReferences(next *config.Config) error {
	for proto, rules := range next.ScheduleRules {
		groups := next.ScheduleGroups[proto]
		for i, rule := range rules {
			if groups[rule.Group] == nil {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule rule %d references unknown group %q", i+1, rule.Group)
			}
			if len(groups[rule.Group].Members) == 0 {
				return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule rule %d references empty group %q", i+1, rule.Group)
			}
		}
	}
	for proto, item := range next.ScheduleOverride {
		if item == nil || item.Group == "" {
			continue
		}
		if next.ScheduleGroups[proto] == nil || next.ScheduleGroups[proto][item.Group] == nil {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "schedule override references unknown group %q", item.Group)
		}
	}
	return nil
}

// ---- small helpers ----

func normalizeRuleDays(days []int) []int {
	if len(days) == 0 {
		return nil
	}
	seen := map[int]bool{}
	out := make([]int, 0, len(days))
	for _, day := range days {
		if day == 0 {
			day = 7
		}
		if day < 1 || day > 7 || seen[day] {
			continue
		}
		seen[day] = true
		out = append(out, day)
	}
	return out
}

func validClock(value string) bool {
	_, err := time.Parse("15:04", value)
	return err == nil
}

func dedupeStrings(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" || seen[trimmed] {
			continue
		}
		seen[trimmed] = true
		out = append(out, trimmed)
	}
	return out
}

func stringList(v any) ([]string, error) {
	switch raw := v.(type) {
	case []string:
		return dedupeStrings(raw), nil
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			out = append(out, fmt.Sprint(item))
		}
		return dedupeStrings(out), nil
	case string:
		if strings.TrimSpace(raw) == "" {
			return nil, nil
		}
		return dedupeStrings(strings.Split(raw, ",")), nil
	case nil:
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported list value")
	}
}

func isHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func parseBoolValue(v any) (bool, bool) {
	switch raw := v.(type) {
	case bool:
		return raw, true
	case string:
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "on", "yes":
			return true, true
		case "0", "false", "off", "no", "":
			return false, true
		}
	case float64:
		return raw != 0, true
	}
	return false, false
}

// ---- form coercion ----

var boolFormKeys = map[string]bool{
	"enabled": true, "disabled": true, "superuser": true, "notifyrecovery": true,
	"smtpsecure": true, "smtpinsecure": true, "allowselfselect": true,
	"restrictgroupsuffix": true, "storefilepaths": true, "notifycommitauthor": true,
	"notifymembers": true, "storecomments": true, "automigrate": true,
	"trustproxyheaders": true, "forcepathstyle": true, "pointsseeligible": false,
	"pointseligible": true, "isdefault": true, "pushTrigger": false,
}

var csvIntKeys = map[string]bool{
	"retryablestatuscodes": true,
	"days":                 true,
}

var csvStringKeys = map[string]bool{
	"defaultprofilegroup":   true,
	"responsesprofilegroup": true,
	"exclude":               true,
	"allowedmodels":         true,
	"apikeys":               true,
	"pointtags":             true,
	"members":               true,
}

// coerceFormValue converts one dotted form field into a JSON scalar or list.
func coerceFormValue(key, raw string) any {
	raw = strings.TrimSpace(raw)
	last := key
	if idx := strings.LastIndex(key, "."); idx >= 0 {
		last = key[idx+1:]
	}
	lower := strings.ToLower(last)
	switch {
	case csvIntKeys[lower]:
		return parseIntList(raw)
	case csvStringKeys[lower]:
		parts := strings.Split(raw, ",")
		out := make([]any, 0, len(parts))
		for _, part := range parts {
			out = append(out, strings.TrimSpace(part))
		}
		return out
	case boolFormKeys[lower]:
		if value, ok := parseBoolValue(raw); ok {
			return value
		}
		return false
	}
	if raw == "" {
		return ""
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return f
	}
	return raw
}

func parseIntList(raw string) []any {
	parts := strings.Split(raw, ",")
	out := make([]any, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if n, err := strconv.Atoi(trimmed); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// assignNested stores value under the dotted path in a nested map.
func assignNested(root map[string]any, dotted string, value any) {
	parts := strings.Split(dotted, ".")
	current := root
	for i, part := range parts {
		if part == "" {
			return
		}
		if i == len(parts)-1 {
			current[part] = value
			return
		}
		next, ok := current[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			current[part] = next
		}
		current = next
	}
}

// ---- masking ----

func maskSecret(value string) string {
	if value == "" {
		return ""
	}
	if len(value) <= 8 {
		return "****"
	}
	return value[:4] + "****" + value[len(value)-4:]
}

func isMasked(value string) bool {
	return strings.Contains(value, "****")
}

// sanitizeSecrets recursively masks values whose key is in secretKeys.
func sanitizeSecrets(v any, secretKeys map[string]bool) any {
	if len(secretKeys) == 0 {
		return v
	}
	switch value := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			if secretKeys[strings.ToLower(key)] {
				out[key] = maskAny(item)
				continue
			}
			out[key] = sanitizeSecrets(item, secretKeys)
		}
		return out
	case []any:
		out := make([]any, 0, len(value))
		for _, item := range value {
			out = append(out, sanitizeSecrets(item, secretKeys))
		}
		return out
	default:
		return v
	}
}

func maskAny(v any) any {
	switch value := v.(type) {
	case nil:
		return nil
	case string:
		return maskSecret(value)
	case []any:
		out := make([]any, 0, len(value))
		for _, item := range value {
			out = append(out, maskAny(item))
		}
		return out
	default:
		return maskSecret(fmt.Sprint(value))
	}
}

// restoreMaskedSecrets replaces masked strings in next with the corresponding
// values from old, so clients can round-trip a masked settings object.
func restoreMaskedSecrets(old, next any) any {
	oldMap, oldIsMap := old.(map[string]any)
	nextMap, nextIsMap := next.(map[string]any)
	if oldIsMap && nextIsMap {
		out := cloneMap(nextMap)
		for key, nextValue := range out {
			oldValue, ok := oldMap[key]
			if !ok {
				continue
			}
			if str, isString := nextValue.(string); isString && isMasked(str) {
				out[key] = oldValue
				continue
			}
			out[key] = restoreMaskedSecrets(oldValue, nextValue)
		}
		return out
	}
	oldList, oldIsList := old.([]any)
	nextList, nextIsList := next.([]any)
	if oldIsList && nextIsList {
		out := make([]any, len(nextList))
		for i, nextValue := range nextList {
			var oldValue any
			if i < len(oldList) {
				oldValue = oldList[i]
			}
			out[i] = restoreMaskedSecrets(oldValue, nextValue)
		}
		return out
	}
	return next
}

// maskDSN masks the credential portion of a DSN or URL.
func maskDSN(dsn string) string {
	if dsn == "" {
		return ""
	}
	if at := strings.LastIndex(dsn, "@"); at >= 0 && strings.Contains(dsn, "://") {
		start := strings.Index(dsn, "://") + 3
		if start <= at {
			return dsn[:start] + "****@" + dsn[at+1:]
		}
	}
	return maskSecret(dsn)
}

// maskUpstreamURL masks userinfo passwords and secret query values.
func maskUpstreamURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return maskSecret(trimmed)
	}
	if u.User != nil {
		username := u.User.Username()
		u.User = url.UserPassword(username, "****")
	}
	if u.RawQuery != "" {
		parts := strings.Split(u.RawQuery, "&")
		for i, part := range parts {
			key, _, _ := strings.Cut(part, "=")
			if secretQueryKey(key) {
				parts[i] = key + "=****"
			}
		}
		u.RawQuery = strings.Join(parts, "&")
	}
	return u.String()
}

func secretQueryKey(key string) bool {
	lower := strings.ToLower(key)
	for _, marker := range []string{"key", "token", "secret", "pass", "cookie", "auth"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// upstreamHasCredentials reports whether an upstream URL carries a secret.
func upstreamHasCredentials(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	if u.User != nil {
		if _, hasPassword := u.User.Password(); hasPassword {
			return true
		}
	}
	for key := range u.Query() {
		if secretQueryKey(key) {
			return true
		}
	}
	return false
}
