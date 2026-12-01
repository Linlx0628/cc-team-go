package gateway

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"cc-team-go/internal/config"
)

type inboundKind int

const (
	inboundAnthropic inboundKind = iota
	inboundResponses
	inboundModels
	inboundUnsupported
)

type inbound struct {
	Kind           inboundKind
	Protocol       config.Protocol
	Suffix         string
	Path           string
	IsDefaultEntry bool
	Reason         string
}

var (
	profileSuffixRe      = regexp.MustCompile(`^/([a-zA-Z0-9_-]{2,20})(/.*)?$`)
	responsesRetrievalRe = regexp.MustCompile(`/(?:v1/)?responses/[^/]+$`)
)

// reservedSuffixes mirrors the legacy server: a first path segment in this set
// is never interpreted as a profile suffix.
var reservedSuffixes = map[string]bool{
	"dashboard": true, "settings": true, "api": true, "health": true,
	"usage": true, "my-usage": true, "v1": true, "login": true, "logout": true,
	"favicon": true, "robots": true, "js": true, "css": true, "responses": true,
	"models": true, "leaderboard": true, "sessions": true, "my-activity": true,
	"wiki": true, "mcp": true, "metrics": true, "readyz": true, "healthz": true,
	"static": true, "assets": true, "docs": true, "openapi": true,
}

const (
	unsupportedChatCompletions = "Chat Completions is not supported. Codex must use the Responses API (POST /v1/responses) against a responses-protocol profile."
	unsupportedRetrieval       = "Response retrieval is not supported: Codex runs with store:false and replays the full conversation each turn."
	unsupportedMethod          = "Unsupported HTTP method for this endpoint."
)

// classifyInboundPath implements the legacy path classification (server.mjs
// classifyInboundPath): /chat/completions and GET /responses/{id} are rejected,
// model listing is local, and everything else is either a Responses or an
// Anthropic Messages proxy request (optionally prefixed by a profile suffix).
func classifyInboundPath(pathname string) inbound {
	path := pathname
	if decoded, err := url.PathUnescape(pathname); err == nil {
		path = decoded
	}
	suffix := ""
	rest := ""
	if m := profileSuffixRe.FindStringSubmatch(path); len(m) == 3 {
		cand := strings.ToLower(m[1])
		if !reservedSuffixes[cand] {
			suffix = cand
			rest = m[2]
		}
	}
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		return inbound{Kind: inboundUnsupported, Protocol: config.ProtocolResponses, Reason: unsupportedChatCompletions}
	case responsesRetrievalRe.MatchString(path):
		return inbound{Kind: inboundUnsupported, Protocol: config.ProtocolResponses, Reason: unsupportedRetrieval}
	case path == "/v1/models" || path == "/models" || (suffix != "" && (rest == "/v1/models" || rest == "/models")):
		return inbound{Kind: inboundModels, Protocol: config.ProtocolResponses, Suffix: suffix, IsDefaultEntry: suffix == "", Path: rest}
	case path == "/v1/responses" || path == "/responses" || (suffix != "" && (rest == "/v1/responses" || rest == "/responses")):
		return inbound{Kind: inboundResponses, Protocol: config.ProtocolResponses, Suffix: suffix, IsDefaultEntry: suffix == "", Path: rest}
	default:
		defaultEntry := suffix == "" && (path == "/v1" || strings.HasPrefix(path, "/v1/"))
		sub := path
		if suffix != "" {
			sub = rest
			if sub == "" {
				sub = "/"
			}
		}
		return inbound{Kind: inboundAnthropic, Protocol: config.ProtocolAnthropic, Suffix: suffix, IsDefaultEntry: defaultEntry, Path: sub}
	}
}

type modelItem struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// handleModels synthesises GET/HEAD /v1/models locally; it never touches an
// upstream. The catalog is the profile's allowed models plus alias names and
// alias targets.
func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request, ib inbound) {
	cfg := g.config()
	apiKey := apiKeyFromRequest(r)
	if apiKey == "" || apiKey == "unknown" {
		sendOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "Invalid API key. Pass a virtual key in Authorization or x-api-key.", nil)
		return
	}
	userKey := resolveUserKey(cfg, apiKey)
	rc := &proxyRequest{RequestContext: RequestContext{
		APIKey:    apiKey,
		UserKey:   userKey,
		SuperUser: cfg.IsSuperUser(apiKey),
		Header:    r.Header.Clone(),
		Start:     g.now(),
	}}
	var target *config.Profile
	if ib.Suffix != "" {
		p := profileBySuffix(cfg, ib.Suffix)
		if p == nil || p.Protocol != config.ProtocolResponses {
			sendOpenAIError(w, http.StatusNotFound, "profile_not_found", fmt.Sprintf("No responses-protocol profile with suffix %q.", ib.Suffix), nil)
			return
		}
		target = p
	} else {
		pointsMode := g.deps.RateSelector.PointsMode(userKey)
		if pointsMode && cfg.PointSettings.AllowSelfSelect && g.deps.Preferred != nil {
			if suffix := g.deps.Preferred.PreferredSuffix(r.Context(), userKey, config.ProtocolResponses); suffix != "" {
				if p := profileBySuffix(cfg, suffix); p != nil && p.Protocol == config.ProtocolResponses && p.PointsEligible {
					if ok, _ := g.canUseProfile(cfg, p, rc, apiKey); ok {
						target = p
					}
				}
			}
		}
		hadCandidate := target != nil
		for _, name := range cfg.ResponsesProfileGroup {
			if target != nil {
				break
			}
			p := cfg.Profiles[name]
			if p == nil || p.Protocol != config.ProtocolResponses {
				continue
			}
			hadCandidate = true
			if pointsMode && !p.PointsEligible {
				continue
			}
			if ok, _ := g.canUseProfile(cfg, p, rc, apiKey); ok {
				target = p
				break
			}
		}
		if target == nil {
			if hadCandidate {
				sendOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "Responses 方案组里没有你可用的方案，请联系管理员为你的 Key 分配组内方案。", nil)
				return
			}
			sendOpenAIError(w, http.StatusServiceUnavailable, "no_responses_profile", "No responses profile configured yet. Create one in Settings to use Codex.", nil)
			return
		}
	}
	if ok, reason := g.canUseProfile(cfg, target, rc, apiKey); !ok {
		if ib.Suffix != "" {
			sendOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "Invalid API key for this profile.", nil)
		} else {
			sendOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", reason, nil)
		}
		return
	}
	if g.deps.RateSelector.PointsMode(userKey) && !target.PointsEligible {
		sendOpenAIError(w, http.StatusForbidden, "points_profile_not_allowed", "该方案未开放点数计费，不能通过点数预算使用。", nil)
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	ids := modelCatalog(target)
	data := make([]modelItem, 0, len(ids))
	for _, id := range ids {
		data = append(data, modelItem{ID: id, Object: "model", Created: 0, OwnedBy: "cc-team"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func modelCatalog(p *config.Profile) []string {
	seen := make(map[string]bool)
	add := func(id string) {
		if id == "" || id == "*" || seen[id] {
			return
		}
		seen[id] = true
	}
	for _, id := range p.AllowedModels {
		add(id)
	}
	for alias, target := range p.ModelAliases {
		add(alias)
		add(target)
	}
	for alias, target := range p.PeakModelAliases {
		add(alias)
		add(target)
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
