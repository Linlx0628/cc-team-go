package gateway

import (
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

// sendOpenAIError writes the OpenAI/Responses error envelope.
func sendOpenAIError(w http.ResponseWriter, status int, code, message string, headers map[string]string) {
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}

// writeAnthropicError writes the legacy Anthropic generic error envelope.
func writeAnthropicError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"error": message})
}

// writeAnthropicRateLimitError writes the Anthropic rate_limit_error envelope.
func writeAnthropicRateLimitError(w http.ResponseWriter, message string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "rate_limit_error", "message": message},
	})
}

func writeAnthropicOverloadedError(w http.ResponseWriter, message string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "overloaded_error", "message": message},
	})
}

func writeAnthropicQuotaError(w http.ResponseWriter, message string, quota *QuotaDetail, usageURL string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	body := map[string]any{"error": message, "type": "quota_exceeded"}
	if quota != nil {
		body["quota"] = quota
	}
	if usageURL != "" {
		body["usageUrl"] = usageURL
	}
	writeJSON(w, http.StatusTooManyRequests, body)
}

func writeAnthropicProfilePointsError(w http.ResponseWriter, message string, detail *PointsDetail, usageURL string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	body := map[string]any{"error": message, "type": "profile_points_exceeded"}
	if detail != nil {
		body["profilePoints"] = detail
	}
	if usageURL != "" {
		body["usageUrl"] = usageURL
	}
	writeJSON(w, http.StatusTooManyRequests, body)
}

func writeAnthropicPointsError(w http.ResponseWriter, message string, detail *PointsDetail, usageURL string, retryAfter int) {
	if retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	}
	body := map[string]any{"error": message, "type": "points_exceeded"}
	if detail != nil {
		body["points"] = detail
	}
	if usageURL != "" {
		body["usageUrl"] = usageURL
	}
	writeJSON(w, http.StatusTooManyRequests, body)
}

// RateLimitedError is the sentinel thrown when an upstream 429 is a plan/quota
// exhaustion. It must fail over to the next candidate, not retry the same one.
type RateLimitedError struct {
	ResumeAt time.Time
	Source   string
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("upstream rate limited until %s (%s)", e.ResumeAt.Format(time.RFC3339), e.Source)
}

var (
	rateResetZHRe = regexp.MustCompile(`限额将在\s*(\d{4}-\d{2}-\d{2})\s+(\d{2}:\d{2})`)
	rateResetENRe = regexp.MustCompile(`(?i)(?:reset|renew|until|after|available)[^0-9]{0,40}(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2})`)
	rateFreqRe    = regexp.MustCompile(`(?i)("code"\s*:\s*13(02|05)|速率限制|请求频率|too many requests|requests per|Throttling\.RateQuota)`)
	ratePlanRe    = regexp.MustCompile(`(?i)("code"\s*:\s*1(310|311|113)|使用上限|usage limit|usage quota|plan limit|额度已耗尽|quota exceeded|AccountQuotaExceeded|AllocationQuota|free allocated quota)`)
)

// classifyRateLimit mirrors the legacy 429 classification: plan/quota
// exhaustion is a failover signal with a resume time; frequency limits are
// ordinary retryable errors (nil).
func classifyRateLimit(status int, body []byte, h http.Header, now time.Time, fallbackSeconds int) *RateLimitedError {
	if status != http.StatusTooManyRequests {
		return nil
	}
	text := string(body)
	if m := rateResetZHRe.FindStringSubmatch(text); m != nil {
		if t, err := time.ParseInLocation("2006-01-02 15:04", m[1]+" "+m[2], biztime.Location); err == nil {
			return &RateLimitedError{ResumeAt: t, Source: "rate limit reset (zh)"}
		}
	}
	if rateFreqRe.MatchString(text) {
		return nil
	}
	if ratePlanRe.MatchString(text) {
		if m := rateResetENRe.FindStringSubmatch(text); m != nil {
			if t, err := time.ParseInLocation("2006-01-02 15:04", m[1]+" "+m[2], biztime.Location); err == nil && t.After(now) {
				return &RateLimitedError{ResumeAt: t, Source: "plan usage limit"}
			}
		}
		if secs := retryAfterSeconds(h); secs > 0 {
			if secs < 15 {
				secs = 15
			}
			if secs > 600 {
				secs = 600
			}
			return &RateLimitedError{ResumeAt: now.Add(time.Duration(secs) * time.Second), Source: "retry-after"}
		}
		fallback := fallbackSeconds
		if fallback <= 0 {
			fallback = 120
		}
		return &RateLimitedError{ResumeAt: now.Add(time.Duration(fallback) * time.Second), Source: "plan limit fallback"}
	}
	return nil
}

func classifyRateLimitText(text string, now time.Time, fallbackSeconds int) *RateLimitedError {
	return classifyRateLimit(http.StatusTooManyRequests, []byte(text), nil, now, fallbackSeconds)
}

func retryAfterSeconds(h http.Header) int {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if n, err := strconv.Atoi(raw); err == nil {
		return n
	}
	if t, err := http.ParseTime(raw); err == nil {
		return int(math.Ceil(time.Until(t).Seconds()))
	}
	return 0
}

func retryHeader(seconds int) map[string]string {
	if seconds < 1 {
		seconds = 1
	}
	return map[string]string{"Retry-After": strconv.Itoa(seconds)}
}

func secondsUntil(t, now time.Time) int {
	d := t.Sub(now)
	if d <= 0 {
		return 0
	}
	return int(math.Ceil(d.Seconds()))
}

// candidateFailure is the final reason a candidate could not serve a request.
type candidateFailure struct {
	kind        string
	status      int
	code        string
	message     string
	retryAfter  int
	resumeAt    time.Time
	pointsReset time.Time
	quota       *QuotaDetail
	points      *PointsDetail
	failover    bool
}

func (g *Gateway) usageURL(cfg *config.Config) string {
	if cfg.Server.BaseURL != "" {
		return strings.TrimRight(cfg.Server.BaseURL, "/") + "/usage"
	}
	return "/usage"
}

func (g *Gateway) rateLimitMessage(resumeAt time.Time) string {
	if resumeAt.IsZero() {
		return "所有可用方案均已限额，请稍后重试。"
	}
	return fmt.Sprintf("所有可用方案均已限额，最早 %s 恢复。", resumeAt.In(biztime.Location).Format("2006-01-02 15:04"))
}

func (g *Gateway) writeFailure(w http.ResponseWriter, cfg *config.Config, rc *proxyRequest, f *candidateFailure) {
	if rc.Protocol == config.ProtocolResponses {
		g.writeResponsesFailure(w, cfg, rc, f)
		return
	}
	g.writeAnthropicFailure(w, cfg, rc, f)
}

func (g *Gateway) writeResponsesFailure(w http.ResponseWriter, cfg *config.Config, rc *proxyRequest, f *candidateFailure) {
	now := g.now()
	msg := f.message
	switch f.kind {
	case "model":
		if msg == "" {
			msg = "该模型未在当前方案启用。"
		}
		sendOpenAIError(w, http.StatusForbidden, "model_not_allowed", msg, nil)
	case "breaker":
		if msg == "" {
			msg = "Upstream temporarily unavailable. Please retry later."
		}
		sendOpenAIError(w, http.StatusServiceUnavailable, "upstream_unavailable", msg, nil)
	case "points":
		if msg == "" {
			msg = "点数预算已用尽。"
		}
		ra := intOr(f.retryAfter, 60)
		headers := retryHeader(ra)
		headers["X-CC-Points-Reset"] = pointsResetValue(f, now)
		sendOpenAIError(w, http.StatusTooManyRequests, "points_exceeded", msg, headers)
	case "quota":
		if msg == "" {
			msg = "配额已用尽。"
		}
		sendOpenAIError(w, http.StatusTooManyRequests, "quota_exceeded", msg, retryHeader(secondsUntil(biztime.NextDayStart(now), now)))
	case "profile_points":
		if msg == "" {
			msg = "该方案的点数预算已用尽。"
		}
		ra := intOr(f.retryAfter, 60)
		headers := retryHeader(ra)
		headers["X-CC-Points-Reset"] = pointsResetValue(f, now)
		sendOpenAIError(w, http.StatusTooManyRequests, "profile_points_exceeded", msg, headers)
	case "rate-limit":
		if msg == "" {
			msg = g.rateLimitMessage(f.resumeAt)
		}
		ra := f.retryAfter
		if ra <= 0 {
			ra = secondsUntil(f.resumeAt, now)
		}
		if ra <= 0 {
			ra = 60
		}
		sendOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", msg, retryHeader(ra))
	case "budget":
		if msg == "" {
			msg = "Request body exceeds the configured upload budget."
		}
		sendOpenAIError(w, http.StatusServiceUnavailable, "upload_budget_exceeded", msg, retryHeader(30))
	case "no_real_key":
		sendOpenAIError(w, http.StatusForbidden, "no_real_key", msg, nil)
	case "forbidden":
		sendOpenAIError(w, http.StatusForbidden, "forbidden", msg, nil)
	default:
		status := f.status
		if status == 0 {
			status = http.StatusBadGateway
		}
		if msg == "" {
			msg = fmt.Sprintf("Proxy %s. Please try again later.", http.StatusText(status))
		}
		sendOpenAIError(w, status, "proxy_error", msg, nil)
	}
}

func (g *Gateway) writeAnthropicFailure(w http.ResponseWriter, cfg *config.Config, rc *proxyRequest, f *candidateFailure) {
	now := g.now()
	msg := f.message
	switch f.kind {
	case "model":
		if msg == "" {
			msg = "该模型未在当前方案启用。"
		}
		writeAnthropicError(w, http.StatusForbidden, msg)
	case "breaker":
		if msg == "" {
			msg = "Upstream temporarily unavailable. Please retry later."
		}
		writeAnthropicError(w, http.StatusServiceUnavailable, msg)
	case "points":
		if msg == "" {
			msg = "点数预算已用尽。"
		}
		ra := intOr(f.retryAfter, 60)
		w.Header().Set("X-CC-Points-Reset", pointsResetValue(f, now))
		writeAnthropicPointsError(w, msg, f.points, g.usageURL(cfg), ra)
	case "quota":
		if msg == "" {
			msg = "配额已用尽。"
		}
		ra := secondsUntil(biztime.NextDayStart(now), now)
		if ra <= 0 {
			ra = 60
		}
		writeAnthropicQuotaError(w, msg, f.quota, g.usageURL(cfg), ra)
	case "profile_points":
		if msg == "" {
			msg = "该方案的点数预算已用尽。"
		}
		ra := intOr(f.retryAfter, 60)
		w.Header().Set("X-CC-Points-Reset", pointsResetValue(f, now))
		writeAnthropicProfilePointsError(w, msg, f.points, g.usageURL(cfg), ra)
	case "rate-limit":
		if msg == "" {
			msg = g.rateLimitMessage(f.resumeAt)
		}
		ra := f.retryAfter
		if ra <= 0 {
			ra = secondsUntil(f.resumeAt, now)
		}
		if ra <= 0 {
			ra = 60
		}
		writeAnthropicRateLimitError(w, msg, ra)
	case "budget":
		if msg == "" {
			msg = "Request body exceeds the configured upload budget."
		}
		writeAnthropicOverloadedError(w, msg, 30)
	case "no_real_key", "forbidden":
		writeAnthropicError(w, http.StatusForbidden, msg)
	default:
		status := f.status
		if status == 0 {
			status = http.StatusBadGateway
		}
		if msg == "" {
			msg = fmt.Sprintf("Proxy %s. Please try again later.", http.StatusText(status))
		}
		writeAnthropicError(w, status, msg)
	}
}

// pointsResetValue renders the points-window reset boundary as the Beijing
// business date, matching the legacy X-CC-Points-Reset header.
func pointsResetValue(f *candidateFailure, now time.Time) string {
	reset := f.pointsReset
	if reset.IsZero() {
		reset = now.Add(time.Duration(intOr(f.retryAfter, 60)) * time.Second)
	}
	return reset.In(biztime.Location).Format(biztime.DateLayout)
}
