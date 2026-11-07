package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

const ssePreludeLimit = 64 * 1024

// handleProxy is the shared data-plane entry for /v1/messages and
// /v1/responses (including profile-suffixed variants).
func (g *Gateway) handleProxy(w http.ResponseWriter, r *http.Request, ib inbound) {
	cfg := g.config()
	if cfg == nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "gateway is not configured"})
		return
	}
	start := g.now()
	rc := &proxyRequest{RequestContext: RequestContext{
		Protocol:       ib.Protocol,
		Suffix:         ib.Suffix,
		IsDefaultEntry: ib.IsDefaultEntry,
		Path:           r.URL.Path,
		Query:          r.URL.RawQuery,
		APIKey:         apiKeyFromRequest(r),
		ClientIP:       clientIP(r, cfg),
		Header:         r.Header,
		Start:          start,
	}}
	rc.UserKey = resolveUserKey(cfg, rc.APIKey)
	rc.UserName = userName(cfg, rc.APIKey, rc.UserKey)
	rc.SuperUser = g.superUser(cfg, rc.APIKey, rc.UserKey)

	profile, upstreamPath, ok := g.resolveProfile(w, cfg, ib, r)
	if !ok {
		return
	}
	rc.Profile = profile
	rc.upstreamPath = upstreamPath
	if profile.Protocol != rc.Protocol {
		if rc.Protocol == config.ProtocolResponses {
			sendOpenAIError(w, http.StatusNotFound, "invalid_request", fmt.Sprintf("方案 %q 是 Anthropic Messages 方案，不能通过 /v1/responses 访问。", profile.Name), nil)
		} else {
			writeAnthropicError(w, http.StatusBadRequest, fmt.Sprintf("方案 %q 是 Responses(Codex) 方案，不能通过 /v1/messages 访问。请通过 /v1/responses 或 /%s/v1/responses 使用。", profile.Name, profile.Suffix))
		}
		return
	}
	if rc.APIKey == "unknown" {
		writeHiddenNotFound(w)
		return
	}
	// Door gate: unknown virtual keys stay hidden behind the generic 404 (the
	// contract for /v1/*), while a known key without access to the profile (or
	// to any usable group member on the default entry) is forbidden.
	if allowed, reason := g.canUseProfile(cfg, profile, rc, rc.APIKey); !allowed {
		if reason == "Unknown API key" {
			writeHiddenNotFound(w)
			return
		}
		wideGatePass := false
		if ib.IsDefaultEntry {
			wideGatePass = g.userHasUsableGroupProfile(cfg, rc.Protocol, rc, rc.APIKey)
		}
		if !wideGatePass {
			if ib.IsDefaultEntry && strings.HasPrefix(reason, "User is not allowed to use profile") {
				reason = "当前入口的方案组里没有你可用的方案，请联系管理员为你的 Key 分配至少一个组内方案"
			}
			if rc.Protocol == config.ProtocolResponses {
				sendOpenAIError(w, http.StatusForbidden, "forbidden", reason, nil)
			} else {
				writeAnthropicError(w, http.StatusForbidden, reason)
			}
			return
		}
	}
	// Legacy group-suffix restriction: a non-super member cannot address a
	// profile that participates in a failover group directly.
	if ib.Suffix != "" && !rc.SuperUser && cfg.RestrictGroupSuffix && isGroupMember(cfg, rc.Protocol, profile.Name) && anyGroupHasFailover(cfg, rc.Protocol) {
		writeGroupMemberRestricted(w, rc.Protocol, profile.Name)
		return
	}
	if !g.allowIPRate(rc.ClientIP, start) {
		writeProtocolRateLimit(w, rc.Protocol, "ip_rate_limit_exceeded", "IP rate limit exceeded. Please slow down.", 60)
		return
	}

	body, err := readBodyLimited(r, maxRequestBodyBytes(cfg))
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeRequestTooLarge(w, rc.Protocol)
		} else if !clientAborted(r) {
			writeInvalidRequest(w, rc.Protocol, "failed to read request body: "+err.Error())
		}
		return
	}
	meta, err := parseBodyInfo(body)
	if err != nil {
		writeInvalidRequest(w, rc.Protocol, "invalid JSON request body: "+err.Error())
		return
	}
	rc.Body = body
	rc.meta = meta
	rc.Model = meta.Model
	rc.IsStream = isStreamRequest(r, meta)
	rc.Client = extractClientSignal(r)
	rc.Session = extractSessionSignal(rc.Protocol, r, meta, start)
	rc.TurnKind = classifyRequestTurn(rc.Protocol, meta)

	if g.deps.Policy != nil {
		if rej := g.deps.Policy.Preflight(&rc.RequestContext); rej != nil {
			if f := policyFailure(rej); f != nil {
				g.writeFailure(w, cfg, rc, f)
				return
			}
		}
	}
	if !g.allowUserRate(rc.UserKey, start) {
		writeProtocolRateLimit(w, rc.Protocol, "rate_limit_exceeded", "Rate limit exceeded. Please slow down.", 60)
		return
	}
	if !g.acquireConcurrency(rc.UserKey) {
		writeProtocolRateLimit(w, rc.Protocol, "concurrency_exceeded", "Too many concurrent requests. Please try again later.", 1)
		return
	}
	defer g.releaseConcurrency(rc.UserKey)

	pointsMode := g.deps.RateSelector.PointsMode(rc.UserKey)
	candidates := g.buildCandidates(cfg, rc, ib, pointsMode)
	if len(candidates) == 0 && profile != nil {
		// Legacy fallback: a default-entry request with no usable group member
		// may still use its resolved default profile when the key is allowed.
		if allowed, _ := g.canUseProfile(cfg, profile, rc, rc.APIKey); allowed && !(pointsMode && !profile.PointsEligible) {
			candidates = []Candidate{{Profile: profile, Suffix: profile.Suffix}}
		}
	}
	if len(candidates) == 0 {
		if rc.IsDefaultEntry {
			writeProtocolRateLimit(w, rc.Protocol, "no_usable_profile", "当前方案组里暂时没有可用的方案，请稍后重试或联系管理员。", 60)
		} else {
			writeForbidden(w, rc.Protocol, "当前方案不可用，请联系管理员。")
		}
		return
	}
	if ib.IsDefaultEntry && rc.Session != "" {
		if bound := g.stickyProfile(rc.Protocol, rc.UserKey, rc.Session, start); bound != "" {
			candidates = reorderCandidates(candidates, bound)
		}
	}
	routeHead := ""
	if ib.IsDefaultEntry {
		routeHead = g.routeHeadName(cfg, rc.Protocol)
	}

	var lastFailure *candidateFailure
	servedBy := ""
	for _, cand := range candidates {
		if clientAborted(r) {
			return
		}
		if _, limited := g.profileRateLimited(cand.Name(), g.now()); limited {
			lastFailure = &candidateFailure{kind: "rate-limit", status: http.StatusTooManyRequests}
			continue
		}
		if _, allowed := g.breakerAllow(cand.Name(), g.now()); !allowed {
			lastFailure = &candidateFailure{kind: "breaker", status: http.StatusServiceUnavailable}
			continue
		}
		if g.deps.Policy != nil {
			if rej := g.deps.Policy.CheckCandidate(&rc.RequestContext, &cand); rej != nil {
				f := policyFailure(rej)
				lastFailure = f
				if f != nil && f.failover {
					continue
				}
				break
			}
		}
		failure, served := g.executeCandidate(w, r, cfg, rc, cand)
		if served {
			servedBy = cand.Name()
			break
		}
		if failure != nil {
			lastFailure = failure
			// Legacy failover semantics: model / real-key / upload-budget /
			// forbidden failures stop the chain; network, timeout, breaker and
			// plan-limit failures move to the next candidate.
			switch failure.kind {
			case "model", "no_real_key", "budget", "forbidden":
				goto candidatesDone
			}
			continue
		}
	}
candidatesDone:
	if servedBy == "" {
		if lastFailure == nil {
			lastFailure = &candidateFailure{kind: "proxy", status: http.StatusBadGateway}
		}
		if !clientAborted(r) {
			g.writeFailure(w, cfg, rc, lastFailure)
		}
		return
	}
	if ib.IsDefaultEntry && rc.Session != "" {
		if routeHead != "" && servedBy == routeHead {
			g.setStickyProfile(rc.Protocol, rc.UserKey, rc.Session, servedBy)
		} else {
			g.deleteStickyProfile(rc.Protocol, rc.UserKey, rc.Session)
		}
	}
}

// executeCandidate runs one candidate attempt. served=true means the response
// (upstream success or upstream error pass-through) was already written.
func (g *Gateway) executeCandidate(w http.ResponseWriter, r *http.Request, cfg *config.Config, rc *proxyRequest, cand Candidate) (*candidateFailure, bool) {
	if cand.Profile == nil {
		return &candidateFailure{kind: "proxy", status: http.StatusBadGateway, message: "网关内部错误：空方案候选。"}, false
	}
	now := g.now()
	resolved := resolveModelAlias(cand.Profile, rc.Model, now)
	body := rc.Body
	if resolved != "" && resolved != rc.Model {
		if updated, err := setBodyModel(body, resolved); err == nil {
			body = updated
		}
	}
	rc.ResolvedModel = resolved
	if allowed, msg := checkModelAllowed(cand.Profile, rc.Model, resolved); !allowed {
		return &candidateFailure{kind: "model", status: http.StatusForbidden, message: msg}, false
	}
	realKey := resolveRealKey(cand.Profile, rc.APIKey)
	if realKey == rc.APIKey && !rc.SuperUser {
		return &candidateFailure{
			kind:    "no_real_key",
			status:  http.StatusForbidden,
			message: fmt.Sprintf("内部路由异常：方案 %q 没有分配给你的真实 Key，已阻止转发。请联系管理员。", cand.Name()),
		}, false
	}
	if realKey == rc.APIKey && rc.SuperUser {
		borrowed, ok := borrowRealKey(cand.Profile, rc.APIKey)
		if !ok {
			return &candidateFailure{
				kind:    "no_real_key",
				status:  http.StatusForbidden,
				message: fmt.Sprintf("方案 %q 未配置任何可用真实Key，无法为超级用户转发请求。请先在设置中为该方案分配真实Key。", cand.Name()),
			}, false
		}
		realKey = borrowed
	}
	rc.realKey = realKey
	upstreamURL, err := upstreamURLFor(cand.Profile, rc)
	if err != nil {
		return &candidateFailure{kind: "proxy", status: http.StatusBadGateway, message: err.Error()}, false
	}
	headers := upstreamHeaders(r.Header, realKey, len(body))
	timeout := time.Duration(intOr(cfg.Proxy.Timeout, 180000)) * time.Millisecond
	if rc.IsStream {
		timeout = time.Duration(intOr(cfg.Proxy.StreamTimeout, 600000)) * time.Millisecond
	}
	if rc.IsStream {
		return g.handleStream(w, r, cfg, rc, cand, body, headers, upstreamURL, timeout)
	}
	return g.handleJSON(w, r, cfg, rc, cand, body, headers, upstreamURL, timeout)
}

// handleJSON proxies a non-streaming request with same-upstream retries.
func (g *Gateway) handleJSON(w http.ResponseWriter, r *http.Request, cfg *config.Config, rc *proxyRequest, cand Candidate, body []byte, headers http.Header, upstreamURL string, timeout time.Duration) (*candidateFailure, bool) {
	maxRetries := intOr(cfg.Proxy.MaxRetries, 3)
	for attempt := 0; attempt <= maxRetries+1; attempt++ {
		resp, err := g.doUpstream(r.Context(), cand.Profile, body, headers, upstreamURL, timeout)
		if err != nil {
			if clientAborted(r) {
				return nil, true
			}
			var rl *RateLimitedError
			if errors.As(err, &rl) {
				return &candidateFailure{kind: "rate-limit", status: http.StatusTooManyRequests, resumeAt: rl.ResumeAt}, false
			}
			g.breakerFailure(cand.Name(), g.now())
			if attempt < maxRetries && g.backoff(r.Context(), attempt, cfg) {
				continue
			}
			status := http.StatusBadGateway
			if isTimeoutError(err) {
				status = http.StatusGatewayTimeout
			}
			return &candidateFailure{kind: "proxy", status: status}, false
		}
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			if clientAborted(r) {
				return nil, true
			}
			g.breakerFailure(cand.Name(), g.now())
			if attempt < maxRetries && g.backoff(r.Context(), attempt, cfg) {
				continue
			}
			return &candidateFailure{kind: "proxy", status: http.StatusBadGateway}, false
		}
		if resp.StatusCode >= 400 {
			if rl := classifyRateLimit(resp.StatusCode, respBody, resp.Header, g.now(), intOr(cfg.Proxy.RateLimitFallbackSeconds, 120)); rl != nil {
				g.markProfileRateLimited(cand.Name(), rl.ResumeAt, rl.Source)
				return &candidateFailure{kind: "rate-limit", status: http.StatusTooManyRequests, resumeAt: rl.ResumeAt}, false
			}
			if !rc.healUsed && g.deps.Healer != nil {
				if healed := g.deps.Healer.Heal(&rc.RequestContext, &cand, resp.StatusCode, respBody); healed != nil && !bytes.Equal(healed, body) {
					body = healed
					rc.healUsed = true
					continue
				}
			}
			if isRetryableStatus(cfg, resp.StatusCode) && attempt < maxRetries {
				if g.backoff(r.Context(), attempt, cfg) {
					continue
				}
				return nil, true
			}
			if resp.StatusCode >= 500 {
				g.breakerFailure(cand.Name(), g.now())
			} else {
				g.breakerSuccess(cand.Name())
			}
			g.recordUpstreamError(rc, cand, resp.StatusCode, respBody)
			g.writeJSONResponse(w, resp.StatusCode, resp.Header, respBody, attempt)
			return nil, true
		}
		g.breakerSuccess(cand.Name())
		model, counts := extractJSONUsage(respBody)
		counts.Model = model
		g.recordUsage(rc, cand, counts)
		g.writeJSONResponse(w, resp.StatusCode, resp.Header, respBody, attempt)
		return nil, true
	}
	return &candidateFailure{kind: "proxy", status: http.StatusBadGateway}, false
}

// handleStream proxies a streaming request. Upstream errors are buffered until
// the first SSE event is committed; a plan-limit 429 (or a first-frame
// response.failed quota error) fails over to the next candidate.
func (g *Gateway) handleStream(w http.ResponseWriter, r *http.Request, cfg *config.Config, rc *proxyRequest, cand Candidate, body []byte, headers http.Header, upstreamURL string, timeout time.Duration) (*candidateFailure, bool) {
	maxRetries := intOr(cfg.Proxy.MaxRetries, 3)
	for attempt := 0; attempt <= maxRetries+1; attempt++ {
		resp, err := g.doUpstream(r.Context(), cand.Profile, body, headers, upstreamURL, timeout)
		if err != nil {
			if clientAborted(r) {
				return nil, true
			}
			var rl *RateLimitedError
			if errors.As(err, &rl) {
				return &candidateFailure{kind: "rate-limit", status: http.StatusTooManyRequests, resumeAt: rl.ResumeAt}, false
			}
			g.breakerFailure(cand.Name(), g.now())
			if attempt < maxRetries && g.backoff(r.Context(), attempt, cfg) {
				continue
			}
			status := http.StatusBadGateway
			if isTimeoutError(err) {
				status = http.StatusGatewayTimeout
			}
			return &candidateFailure{kind: "proxy", status: status}, false
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			_ = resp.Body.Close()
			if rl := classifyRateLimit(resp.StatusCode, data, resp.Header, g.now(), intOr(cfg.Proxy.RateLimitFallbackSeconds, 120)); rl != nil {
				g.markProfileRateLimited(cand.Name(), rl.ResumeAt, rl.Source)
				return &candidateFailure{kind: "rate-limit", status: http.StatusTooManyRequests, resumeAt: rl.ResumeAt}, false
			}
			if attempt < maxRetries && g.backoff(r.Context(), attempt, cfg) {
				continue
			}
			g.writeBufferedResponse(w, resp.StatusCode, resp.Header, data)
			return nil, true
		}
		if resp.StatusCode >= 400 {
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			_ = resp.Body.Close()
			if !rc.healUsed && g.deps.Healer != nil {
				if healed := g.deps.Healer.Heal(&rc.RequestContext, &cand, resp.StatusCode, data); healed != nil && !bytes.Equal(healed, body) {
					body = healed
					rc.healUsed = true
					continue
				}
			}
			if isRetryableStatus(cfg, resp.StatusCode) && attempt < maxRetries {
				if g.backoff(r.Context(), attempt, cfg) {
					continue
				}
				return nil, true
			}
			if resp.StatusCode >= 500 {
				g.breakerFailure(cand.Name(), g.now())
			} else {
				g.breakerSuccess(cand.Name())
			}
			g.recordUpstreamError(rc, cand, resp.StatusCode, data)
			g.writeBufferedResponse(w, resp.StatusCode, resp.Header, data)
			return nil, true
		}
		g.breakerSuccess(cand.Name())
		pump := &streamPump{
			g:      g,
			w:      w,
			rc:     rc,
			cand:   cand,
			status: resp.StatusCode,
			header: resp.Header,
		}
		if fail := pump.run(resp); fail != nil {
			return fail, false
		}
		return nil, true
	}
	return &candidateFailure{kind: "proxy", status: http.StatusBadGateway}, false
}

// doUpstream issues one upstream request. The caller owns resp.Body.
func (g *Gateway) doUpstream(ctx context.Context, p *config.Profile, body []byte, headers http.Header, upstreamURL string, timeout time.Duration) (*http.Response, error) {
	if p == nil {
		return nil, errors.New("gateway: nil profile")
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, upstreamURL, bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header = headers
	resp, err := g.client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return err
}

// streamPump forwards one SSE stream verbatim, buffering up to 64KB before the
// first content event so a first-frame plan-limit failure can fail over
// without having written a single byte.
type streamPump struct {
	g      *Gateway
	w      http.ResponseWriter
	rc     *proxyRequest
	cand   Candidate
	status int
	header http.Header

	prelude       bytes.Buffer
	started       bool
	counts        usageCounts
	model         string
	streamFailure string
}

func (p *streamPump) run(resp *http.Response) *candidateFailure {
	defer func() { _ = resp.Body.Close() }()
	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			if p.started {
				_, _ = p.w.Write(line)
			} else {
				p.prelude.Write(line)
			}
			if fail := p.handleLine(line); fail != nil {
				return fail
			}
			if !p.started && p.prelude.Len() >= ssePreludeLimit {
				p.flushPrelude()
			}
			if p.started && len(bytes.TrimSpace(line)) == 0 {
				flushResponse(p.w)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) || clientAborted(nil) {
				break
			}
			if p.started {
				break
			}
			break
		}
	}
	if !p.started {
		p.flushPrelude()
	} else {
		flushResponse(p.w)
	}
	if p.counts.hasTokens() {
		p.g.recordUsage(p.rc, p.cand, p.counts)
	}
	if p.streamFailure != "" {
		p.recordStreamError()
	}
	return nil
}

func (p *streamPump) flushPrelude() {
	if p.started {
		return
	}
	p.started = true
	copyResponseHeaders(p.w.Header(), p.header)
	p.w.Header().Set("Content-Type", "text/event-stream")
	p.w.Header().Set("Cache-Control", "no-cache")
	p.w.Header().Set("Connection", "keep-alive")
	p.w.WriteHeader(p.status)
	if p.prelude.Len() > 0 {
		_, _ = p.w.Write(p.prelude.Bytes())
		p.prelude.Reset()
	}
	flushResponse(p.w)
}

// handleLine parses one raw SSE line for usage, model and in-band failures.
func (p *streamPump) handleLine(line []byte) *candidateFailure {
	trim := bytes.TrimSpace(line)
	if len(trim) == 0 {
		return nil
	}
	var payload []byte
	switch {
	case bytes.HasPrefix(trim, []byte("data:")):
		payload = bytes.TrimSpace(trim[len("data:"):])
	case trim[0] == '{':
		payload = trim
	default:
		return nil
	}
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return nil
	}
	var ev map[string]any
	if err := json.Unmarshal(payload, &ev); err != nil {
		return nil
	}
	if msg, ok := ev["message"].(map[string]any); ok {
		if model, ok := msg["model"].(string); ok && model != "" {
			p.model = model
		}
		if usage, ok := msg["usage"]; ok {
			mergeUsage(&p.counts, usage)
		}
	}
	if usage, ok := ev["usage"]; ok {
		mergeUsage(&p.counts, usage)
	}
	if resp, ok := ev["response"].(map[string]any); ok {
		if model, ok := resp["model"].(string); ok && model != "" {
			p.model = model
		}
		if usage, ok := resp["usage"]; ok {
			mergeUsage(&p.counts, usage)
		}
	}
	if model, ok := ev["model"].(string); ok && model != "" {
		p.model = model
	}
	typ, _ := ev["type"].(string)
	switch typ {
	case "response.failed", "response.incomplete", "error":
		detail := ""
		if e, ok := ev["error"].(map[string]any); ok {
			detail, _ = e["message"].(string)
		}
		if detail == "" {
			if resp, ok := ev["response"].(map[string]any); ok {
				if e, ok := resp["error"].(map[string]any); ok {
					detail, _ = e["message"].(string)
				}
			}
		}
		p.streamFailure = typ + ": " + detail
		if !p.started && detail != "" {
			if rl := classifyRateLimitText(detail, p.g.now(), 120); rl != nil {
				return &candidateFailure{kind: "rate-limit", status: http.StatusTooManyRequests, resumeAt: rl.ResumeAt}
			}
		}
	case "response.created":
		// handshake event: keep buffering
	default:
		if !p.started {
			p.flushPrelude()
		}
	}
	return nil
}

func (p *streamPump) recordStreamError() {
	rec := p.g.deps.ErrorRecorder
	if rec == nil {
		return
	}
	profile := ""
	if p.cand.Profile != nil {
		profile = p.cand.Profile.Name
	}
	rec.RecordError(profile, p.rc.UserKey, p.rc.UserName, p.rc.ResolvedModel, p.rc.Path, http.StatusBadGateway, p.streamFailure, p.g.now())
}

func (g *Gateway) recordUpstreamError(rc *proxyRequest, cand Candidate, status int, body []byte) {
	rec := g.deps.ErrorRecorder
	if rec == nil {
		return
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	profile := ""
	if cand.Profile != nil {
		profile = cand.Profile.Name
	}
	rec.RecordError(profile, rc.UserKey, rc.UserName, rc.ResolvedModel, rc.Path, status, msg, g.now())
}

func isStreamRequest(r *http.Request, meta bodyInfo) bool {
	if meta.Stream {
		return true
	}
	for _, part := range strings.Split(r.Header.Get("Accept"), ",") {
		if strings.Contains(strings.ToLower(part), "text/event-stream") {
			return true
		}
	}
	return false
}

func isRetryableStatus(cfg *config.Config, status int) bool {
	codes := cfg.Proxy.RetryableStatusCodes
	if len(codes) == 0 {
		codes = []int{429, 502, 503, 504}
	}
	for _, code := range codes {
		if code == status {
			return true
		}
	}
	return false
}

func reorderCandidates(candidates []Candidate, bound string) []Candidate {
	if bound == "" || len(candidates) < 2 {
		return candidates
	}
	idx := -1
	for i, cand := range candidates {
		if cand.Name() == bound {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return candidates
	}
	out := make([]Candidate, 0, len(candidates))
	out = append(out, candidates[idx])
	out = append(out, candidates[:idx]...)
	out = append(out, candidates[idx+1:]...)
	return out
}

func upstreamHeaders(in http.Header, realKey string, bodyLen int) http.Header {
	out := make(http.Header, len(in)+3)
	for k, vv := range in {
		canonical := http.CanonicalHeaderKey(k)
		if isHopByHop(canonical) || canonical == "Accept-Encoding" {
			continue
		}
		for _, v := range vv {
			out.Add(canonical, v)
		}
	}
	out.Set("Content-Length", strconv.Itoa(bodyLen))
	if realKey != "" {
		out.Set("Authorization", "Bearer "+realKey)
		out.Set("X-Api-Key", realKey)
	}
	return out
}

// upstreamURLFor merges the profile base URL with the protocol path and the
// client's remaining path/query.
func upstreamURLFor(p *config.Profile, rc *proxyRequest) (string, error) {
	base, err := url.Parse(strings.TrimSpace(p.Upstream))
	if err != nil {
		return "", fmt.Errorf("gateway: invalid upstream %q: %w", p.Upstream, err)
	}
	if base.Scheme == "" || base.Host == "" {
		return "", fmt.Errorf("gateway: upstream %q has no scheme/host", p.Upstream)
	}
	path := rc.upstreamPath
	if rc.Protocol == config.ProtocolResponses {
		path = p.ResponsesPath
		if path == "" {
			path = "/v1/responses"
		}
	}
	if path == "" {
		path = rc.Path
	}
	base.Path = joinUpstreamPath(base.Path, path)
	query := rc.Query
	if base.RawQuery != "" {
		if query != "" {
			query = base.RawQuery + "&" + query
		} else {
			query = base.RawQuery
		}
	}
	base.RawQuery = query
	return base.String(), nil
}

func (g *Gateway) superUser(cfg *config.Config, apiKey, userKey string) bool {
	gu := globalUser(cfg, apiKey, userKey)
	return gu != nil && gu.SuperUser && !gu.Disabled
}

func writeProtocolRateLimit(w http.ResponseWriter, protocol config.Protocol, code, message string, retryAfter int) {
	if protocol == config.ProtocolResponses {
		sendOpenAIError(w, http.StatusTooManyRequests, code, message, retryHeader(retryAfter))
		return
	}
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": message, "type": code})
}

// writeHiddenNotFound is the contract response for unknown virtual keys: a
// bare 404 so the endpoint is indistinguishable from a non-existent route.
func writeHiddenNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, "Not found")
}

func writeRequestTooLarge(w http.ResponseWriter, _ config.Protocol) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_, _ = io.WriteString(w, "Request body too large.")
}

// writeGroupMemberRestricted writes the legacy group_member_restricted error.
func writeGroupMemberRestricted(w http.ResponseWriter, protocol config.Protocol, profile string) {
	if protocol == config.ProtocolResponses {
		sendOpenAIError(w, http.StatusForbidden, "group_member_restricted", fmt.Sprintf("方案 %q 是 Responses 方案组成员，请通过 /v1/responses 入口使用（系统按 failover 顺序自动调度）。", profile), nil)
		return
	}
	writeJSON(w, http.StatusForbidden, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "group_member_restricted",
			"message": fmt.Sprintf("方案 %q 是默认方案组成员，请通过 /v1 入口使用（系统按 failover 顺序自动调度）。", profile),
		},
		"hint": "Use /v1/messages instead.",
	})
}

func writeInvalidRequest(w http.ResponseWriter, protocol config.Protocol, message string) {
	if protocol == config.ProtocolResponses {
		sendOpenAIError(w, http.StatusBadRequest, "invalid_request", message, nil)
		return
	}
	writeAnthropicError(w, http.StatusBadRequest, message)
}

func writeForbidden(w http.ResponseWriter, protocol config.Protocol, message string) {
	if protocol == config.ProtocolResponses {
		sendOpenAIError(w, http.StatusForbidden, "forbidden", message, nil)
		return
	}
	writeAnthropicError(w, http.StatusForbidden, message)
}
