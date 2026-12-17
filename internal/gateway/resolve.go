package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/quota"
	"cc-team-go/internal/schedule"
)

var errBodyTooLarge = errors.New("request body too large")

// bodyInfo is the shared subset of both request bodies the proxy cares about.
type bodyInfo struct {
	Model          string            `json:"model"`
	Stream         bool              `json:"stream"`
	PromptCacheKey string            `json:"prompt_cache_key"`
	System         json.RawMessage   `json:"system"`
	Messages       []json.RawMessage `json:"messages"`
	Input          json.RawMessage   `json:"input"`
	Instructions   json.RawMessage   `json:"instructions"`

	// Reasoning effort is read from every protocol's shape (Chat
	// reasoning_effort, Responses reasoning.effort, Anthropic
	// output_config.effort, and thinking as a fallback).
	ReasoningEffort string          `json:"reasoning_effort"`
	Effort          string          `json:"effort"`
	Reasoning       json.RawMessage `json:"reasoning"`
	OutputConfig    json.RawMessage `json:"output_config"`
	Thinking        json.RawMessage `json:"thinking"`
}

// proxyRequest is the per-request working state.
type proxyRequest struct {
	RequestContext
	meta         bodyInfo
	upstreamPath string
	realKey      string
}

func maxRequestBodyBytes(cfg *config.Config) int64 {
	if cfg.Server.MaxRequestBodyMB > 0 {
		return int64(cfg.Server.MaxRequestBodyMB) << 20
	}
	if cfg.Proxy.MaxRequestBodyBytes > 0 {
		return cfg.Proxy.MaxRequestBodyBytes
	}
	return 50 << 20
}

func readBodyLimited(r *http.Request, max int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, errBodyTooLarge
	}
	return data, nil
}

func parseBodyInfo(body []byte) (bodyInfo, error) {
	var bi bodyInfo
	if len(bytes.TrimSpace(body)) == 0 {
		return bi, nil
	}
	if err := json.Unmarshal(body, &bi); err != nil {
		return bodyInfo{}, err
	}
	bi.ReasoningEffort = resolveReasoningEffort(&bi)
	return bi, nil
}

func normalizeEffort(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if len(v) > 64 {
		v = v[:64]
	}
	return v
}

func effortFromObject(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var obj struct {
		Effort string `json:"effort"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	return obj.Effort
}

// resolveReasoningEffort returns the effort the client asked for, without
// applying any upstream clamping. Named levels take precedence; an Anthropic
// thinking budget is shown as "budget:<tokens>" when no named level exists.
func resolveReasoningEffort(bi *bodyInfo) string {
	for _, v := range []string{
		bi.ReasoningEffort,
		effortFromObject(bi.Reasoning),
		effortFromObject(bi.OutputConfig),
		bi.Effort,
	} {
		if s := normalizeEffort(v); s != "" {
			return s
		}
	}
	if len(bi.Thinking) == 0 {
		return ""
	}
	var th struct {
		Type         string `json:"type"`
		BudgetTokens int64  `json:"budget_tokens"`
	}
	if err := json.Unmarshal(bi.Thinking, &th); err != nil {
		return ""
	}
	typ := normalizeEffort(th.Type)
	if typ == "disabled" || typ == "off" || typ == "none" {
		return ""
	}
	if th.BudgetTokens > 0 {
		return "budget:" + strconv.FormatInt(th.BudgetTokens, 10)
	}
	if typ == "" {
		return ""
	}
	return typ
}

func setBodyModel(body []byte, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	fields["model"] = raw
	return json.Marshal(fields)
}

func apiKeyFromRequest(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if len(auth) >= len("Bearer ") && strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
		if v := strings.TrimSpace(auth[len("Bearer "):]); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Api-Key")); v != "" {
		return v
	}
	return "unknown"
}

func resolveUserKey(cfg *config.Config, apiKey string) string {
	if apiKey == "" || apiKey == "unknown" {
		return "unknown"
	}
	if cfg.Users[apiKey] != nil {
		return apiKey
	}
	for _, p := range cfg.Profiles {
		if p != nil && p.Users[apiKey] != nil {
			return apiKey
		}
	}
	if len(apiKey) > 12 {
		return apiKey[:12]
	}
	return apiKey
}

func globalUser(cfg *config.Config, apiKey, userKey string) *config.User {
	if gu := cfg.Users[apiKey]; gu != nil {
		return gu
	}
	return cfg.Users[userKey]
}

func userName(cfg *config.Config, apiKey, userKey string) string {
	if gu := globalUser(cfg, apiKey, userKey); gu != nil && gu.Username != "" {
		return gu.Username
	}
	short := apiKey
	if len(short) > 8 {
		short = short[:8]
	}
	return "未知(" + short + ")"
}

func keyExpired(expiresAt *string, now time.Time) bool {
	if expiresAt == nil || strings.TrimSpace(*expiresAt) == "" {
		return false
	}
	raw := strings.TrimSpace(*expiresAt)
	layouts := []string{time.RFC3339, "2006-01-02 15:04:05", "2006-01-02"}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return t.Before(now)
		}
	}
	return false
}

func hasRealKey(pu *config.ProfileUser) bool {
	return pu != nil && strings.TrimSpace(pu.Key) != ""
}

// canUseProfile is the legacy authorization check for one virtual key against
// one profile.
func (g *Gateway) canUseProfile(cfg *config.Config, p *config.Profile, rc *proxyRequest, apiKey string) (bool, string) {
	if p == nil {
		return false, "Profile not found"
	}
	gu := globalUser(cfg, apiKey, rc.UserKey)
	isSuper := rc.SuperUser || (gu != nil && gu.SuperUser)
	if gu != nil && gu.Disabled {
		return false, "User is disabled."
	}
	if gu != nil && keyExpired(gu.ExpiresAt, g.now()) {
		return false, "API key has expired. Please contact your administrator."
	}
	pu, _ := p.ProfileUserFor(apiKey)
	if pu != nil && pu.Disabled {
		return false, "User is disabled."
	}
	if isSuper {
		return true, ""
	}
	if pu == nil {
		if gu == nil {
			return false, "Unknown API key"
		}
		return false, fmt.Sprintf("User is not allowed to use profile %q", p.Name)
	}
	if !hasRealKey(pu) {
		return false, fmt.Sprintf("User is not allowed to use profile %q", p.Name)
	}
	return true, ""
}

func (g *Gateway) userHasUsableGroupProfile(cfg *config.Config, protocol config.Protocol, rc *proxyRequest, apiKey string) bool {
	members := schedule.BaseMembers(cfg, protocol)
	for _, name := range members {
		if p := cfg.Profiles[name]; p != nil {
			if ok, _ := g.canUseProfile(cfg, p, rc, apiKey); ok {
				return true
			}
		}
	}
	return false
}

func resolveRealKey(p *config.Profile, apiKey string) string {
	if p == nil {
		return apiKey
	}
	if pu, ok := p.ProfileUserFor(apiKey); ok && pu != nil {
		if k := strings.TrimSpace(pu.Key); k != "" {
			return k
		}
	}
	return apiKey
}

func borrowRealKey(p *config.Profile, virtualKey string) (string, bool) {
	if p == nil {
		return "", false
	}
	for userKey, pu := range p.Users {
		if pu == nil || pu.Disabled {
			continue
		}
		k := strings.TrimSpace(pu.Key)
		if k != "" && k != userKey && k != virtualKey {
			return k, true
		}
	}
	return "", false
}

func profileBySuffix(cfg *config.Config, suffix string) *config.Profile {
	if suffix == "" {
		return nil
	}
	if p := cfg.Profiles[suffix]; p != nil && p.Suffix == suffix {
		return p
	}
	for _, p := range cfg.Profiles {
		if p != nil && p.Suffix == suffix {
			return p
		}
	}
	return nil
}

// resolveProfile maps the inbound path to a profile plus the upstream path to
// use. It writes the protocol-appropriate error and returns ok=false on
// resolution failure.
func (g *Gateway) resolveProfile(w http.ResponseWriter, cfg *config.Config, ib inbound, r *http.Request) (*config.Profile, string, bool) {
	switch ib.Kind {
	case inboundResponses:
		if ib.IsDefaultEntry {
			p, ok := cfg.DefaultProfile(config.ProtocolResponses)
			if !ok {
				sendOpenAIError(w, http.StatusServiceUnavailable, "no_responses_profile", "No responses profile configured yet. Create one in Settings to use Codex.", nil)
				return nil, "", false
			}
			return p, "", true
		}
		p := profileBySuffix(cfg, ib.Suffix)
		if p == nil {
			if _, byName := cfg.Profiles[ib.Suffix]; byName {
				sendOpenAIError(w, http.StatusNotFound, "invalid_request", fmt.Sprintf("方案 %q 是 Anthropic Messages 方案，不能通过 /v1/responses 访问。请为 Codex 创建 protocol 为 responses 的方案。", ib.Suffix), nil)
			} else {
				sendOpenAIError(w, http.StatusNotFound, "invalid_request", fmt.Sprintf("Unknown profile suffix %q", ib.Suffix), nil)
			}
			return nil, "", false
		}
		if p.Protocol != config.ProtocolResponses {
			sendOpenAIError(w, http.StatusNotFound, "invalid_request", fmt.Sprintf("方案 %q 是 Anthropic Messages 方案，不能通过 /v1/responses 访问。请为 Codex 创建 protocol 为 responses 的方案。", p.Name), nil)
			return nil, "", false
		}
		return p, "", true
	default: // anthropic
		if ib.Suffix != "" {
			p := profileBySuffix(cfg, ib.Suffix)
			if p == nil {
				writeAnthropicError(w, http.StatusNotFound, fmt.Sprintf("Unknown profile suffix %q", ib.Suffix))
				return nil, "", false
			}
			return p, ib.Path, true
		}
		p, ok := cfg.DefaultProfile(config.ProtocolAnthropic)
		if !ok {
			writeAnthropicError(w, http.StatusServiceUnavailable, "No configured proxy profile. Open Settings to configure an Anthropic upstream.")
			return nil, "", false
		}
		return p, r.URL.Path, true
	}
}

// candidateSkip records why a profile in the effective group was not offered
// to a request. It is used only for the empty-candidate error/log path and
// never affects routing.
type candidateSkip struct {
	Name     string
	Reason   string
	Detail   string
	ResumeAt time.Time
}

// buildCandidates returns the ordered candidate list for the request.
func (g *Gateway) buildCandidates(cfg *config.Config, rc *proxyRequest, ib inbound, pointsMode bool) ([]Candidate, []candidateSkip) {
	if !ib.IsDefaultEntry && ib.Suffix != "" {
		rc.Group = ""
		rc.GroupSource = "suffix"
		if rc.Profile == nil {
			return nil, nil
		}
		return []Candidate{{Profile: rc.Profile, Suffix: rc.Profile.Suffix}}, nil
	}
	protocol := rc.Protocol
	group, source := schedule.Resolve(cfg, protocol, g.now())
	rc.Group = group
	rc.GroupSource = source
	members := schedule.GroupMembers(cfg, protocol, group)
	if len(members) == 0 {
		members = schedule.BaseMembers(cfg, protocol)
	}
	now := g.now()
	seen := make(map[string]bool, len(members))
	out := make([]Candidate, 0, len(members))
	var skipped []candidateSkip
	for _, name := range members {
		if seen[name] {
			continue
		}
		seen[name] = true
		p := cfg.Profiles[name]
		if p == nil || p.Protocol != protocol {
			skipped = append(skipped, candidateSkip{Name: name, Reason: "protocol"})
			continue
		}
		if pointsMode && !p.PointsEligible {
			skipped = append(skipped, candidateSkip{Name: p.Name, Reason: "points"})
			continue
		}
		if ok, why := g.canUseProfile(cfg, p, rc, rc.APIKey); !ok {
			skipped = append(skipped, candidateSkip{Name: p.Name, Reason: "access", Detail: why})
			continue
		}
		if resume, limited := g.profileRateLimited(p.Name, now); limited {
			skipped = append(skipped, candidateSkip{Name: p.Name, Reason: "rate_limit", ResumeAt: resume})
			continue
		}
		if !g.breakerAvailable(p.Name, now) {
			skipped = append(skipped, candidateSkip{Name: p.Name, Reason: "breaker"})
			continue
		}
		out = append(out, Candidate{Profile: p, Suffix: p.Suffix})
	}
	if cfg.SmartRouting.Mode == "active" && len(out) > 1 {
		// Higher score (lower latency/error cost) first. Unknown profiles keep
		// their static position because they score 0 and sort is stable.
		sort.SliceStable(out, func(i, j int) bool {
			si, _ := g.smart.score(out[i].Suffix)
			sj, _ := g.smart.score(out[j].Suffix)
			return si < sj
		})
	}
	return out, skipped
}

// routeHeadName returns the first profile of the effective group (the sticky
// "group head" whose success rewrites the binding).
func (g *Gateway) routeHeadName(cfg *config.Config, protocol config.Protocol) string {
	group, _ := schedule.Resolve(cfg, protocol, g.now())
	members := schedule.GroupMembers(cfg, protocol, group)
	if len(members) == 0 {
		members = schedule.BaseMembers(cfg, protocol)
	}
	if len(members) == 0 {
		return ""
	}
	if p := cfg.Profiles[members[0]]; p != nil {
		return p.Name
	}
	return members[0]
}

func isGroupMember(cfg *config.Config, protocol config.Protocol, profile string) bool {
	for _, name := range schedule.BaseMembers(cfg, protocol) {
		if name == profile {
			return true
		}
	}
	for group := range schedule.Groups(cfg, protocol) {
		for _, name := range schedule.GroupMembers(cfg, protocol, group) {
			if name == profile {
				return true
			}
		}
	}
	return false
}

func anyGroupHasFailover(cfg *config.Config, protocol config.Protocol) bool {
	if len(schedule.BaseMembers(cfg, protocol)) >= 2 {
		return true
	}
	for group := range schedule.Groups(cfg, protocol) {
		if len(schedule.GroupMembers(cfg, protocol, group)) >= 2 {
			return true
		}
	}
	return false
}

func modelAliasesAt(p *config.Profile, at time.Time) map[string]string {
	if p == nil {
		return nil
	}
	if len(p.PeakModelAliases) == 0 || !quota.IsPeak(p.PeakHours, at) {
		return p.ModelAliases
	}
	merged := make(map[string]string, len(p.ModelAliases)+len(p.PeakModelAliases))
	for k, v := range p.ModelAliases {
		merged[k] = v
	}
	for k, v := range p.PeakModelAliases {
		merged[k] = v
	}
	return merged
}

func resolveModelAlias(p *config.Profile, model string, at time.Time) string {
	if p == nil || model == "" {
		return model
	}
	aliases := modelAliasesAt(p, at)
	if v, ok := aliases[model]; ok && v != "" {
		return v
	}
	lower := strings.ToLower(model)
	for alias, target := range aliases {
		if strings.ToLower(alias) == lower && target != "" {
			return target
		}
	}
	return model
}

func checkModelAllowed(p *config.Profile, requested, resolved string) (bool, string) {
	if p == nil {
		return false, ""
	}
	if requested == "" || requested == "unknown" || len(p.AllowedModels) == 0 {
		return true, ""
	}
	allowed := func(m string) bool {
		for _, a := range p.AllowedModels {
			if a == "*" || a == m {
				return true
			}
		}
		return false
	}
	if allowed(requested) || (resolved != "" && resolved != requested && allowed(resolved)) {
		return true, ""
	}
	return false, modelNotAllowedMessage(p, requested, resolved)
}

func modelNotAllowedMessage(p *config.Profile, requested, resolved string) string {
	requestedText := fmt.Sprintf("模型「%s」", requested)
	if resolved != "" && resolved != requested {
		requestedText = fmt.Sprintf("别名「%s」对应的模型「%s」", requested, resolved)
	}
	aliasHint := ""
	if len(p.ModelAliases) > 0 {
		aliases := make([]string, 0, len(p.ModelAliases))
		for alias := range p.ModelAliases {
			aliases = append(aliases, alias)
		}
		sortStrings(aliases)
		aliasHint = "；该方案的别名：" + strings.Join(aliases, "、")
	}
	return fmt.Sprintf("%s未在方案「%s」启用。请切换到该方案已启用的模型：%s%s。", requestedText, p.Name, strings.Join(p.AllowedModels, ", "), aliasHint)
}

func sortStrings(items []string) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && items[j] < items[j-1]; j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

func clientIP(r *http.Request, cfg *config.Config) string {
	if cfg != nil && cfg.Server.TrustProxyHeaders {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			if idx := strings.IndexByte(xff, ','); idx > 0 {
				return strings.TrimSpace(xff[:idx])
			}
			return xff
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-Ip")); xri != "" {
			return xri
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

// backoff sleeps with jitter between same-upstream retries. It returns false
// when the client/request context ended.
func (g *Gateway) backoff(ctx context.Context, attempt int, cfg *config.Config) bool {
	base := intOr(cfg.Proxy.RetryDelay, 1000)
	d := time.Duration(base) * time.Millisecond
	for i := 0; i < attempt; i++ {
		d *= 2
		if d >= 10*time.Second {
			break
		}
	}
	if d > 10*time.Second {
		d = 10 * time.Second
	}
	d = time.Duration(float64(d) * (0.75 + rand.Float64()*0.5))
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded")
}

func clientAborted(r *http.Request) bool { return r.Context().Err() != nil }

func splitPathQuery(p string) (string, string) {
	if idx := strings.IndexByte(p, '?'); idx >= 0 {
		return p[:idx], p[idx+1:]
	}
	return p, ""
}

// joinUpstreamPath merges the configured upstream base path with the inbound
// request path, mirroring the legacy buildUpstreamPath("/v1" prefix) rules.
func joinUpstreamPath(basePath, reqPath string) string {
	base := strings.TrimRight(basePath, "/")
	if reqPath == "" {
		reqPath = "/"
	}
	if base == "" {
		if !strings.HasPrefix(reqPath, "/") {
			return "/" + reqPath
		}
		return reqPath
	}
	rest := reqPath
	if rest == "/v1" && strings.HasSuffix(base, "/v1") {
		return base
	}
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(rest, "/v1/") {
		return base + rest[len("/v1"):]
	}
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	return base + rest
}
