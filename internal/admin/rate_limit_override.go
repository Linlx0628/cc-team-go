package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/state"
)

// rateLimitOverrideHandler implements the legacy POST /api/rate-limit/override
// (server.mjs:7094 branch): it pins one profile's "rate-limited until" window
// with source="manual" so operators can cover a third-party plan's quota reset
// at a time they know, without waiting for the upstream 429 to be re-observed.
//
// The record is the same JSON value the gateway reads from the shared state
// store (gateway/state.go rateWindow): {"resumeAtMs", "source"}. Writing with
// the shared store keeps the admin process and every gateway instance in sync.

// adminRateWindow mirrors gateway.rateWindow. Kept local so the control plane
// never imports the data-plane package.
type adminRateWindow struct {
	ResumeAtMS int64  `json:"resumeAtMs"`
	Source     string `json:"source,omitempty"`
}

// manualResumeRe matches the legacy Beijing-time input: "YYYY-MM-DD HH:mm" with
// an optional ":ss". A "T" separator is accepted as well.
var manualResumeRe = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})[ T](\d{2}):(\d{2})(?::(\d{2}))?$`)

// parseBeijingDateTime parses "YYYY-MM-DD HH:mm[:ss]" as Beijing time (UTC+8).
// The round-trip through time.Date rejects calendar overflow such as
// 2026-02-30 or 25:00, which plain time.Parse would silently normalise.
// ISO8601/RFC3339 input (with an explicit offset) is accepted as a fallback.
func parseBeijingDateTime(text string) (time.Time, bool) {
	text = strings.TrimSpace(text)
	if m := manualResumeRe.FindStringSubmatch(text); m != nil {
		num := func(i int) int {
			v, _ := strconv.Atoi(m[i])
			return v
		}
		year, month, day := num(1), num(2), num(3)
		hour, minute := num(4), num(5)
		second := 0
		if m[6] != "" {
			second = num(6)
		}
		if month < 1 || month > 12 || day < 1 || day > 31 || hour > 23 || minute > 59 || second > 59 {
			return time.Time{}, false
		}
		t := time.Date(year, time.Month(month), day, hour, minute, second, 0, biztime.Location)
		ty, tm, td := t.Date()
		th, tmin, ts := t.Clock()
		if ty != year || int(tm) != month || td != day || th != hour || tmin != minute || ts != second {
			return time.Time{}, false
		}
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, text); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// handleRateLimitOverride serves POST /api/rate-limit/override.
//
// Contract (legacy-compatible):
//
//	body   {"suffix": "<profile suffix>", "until": "YYYY-MM-DD HH:mm[:ss]"}
//	200    {"ok":true,"profile":<name>,"suffix":<suffix>,"resumeAt":<unix ms>,"source":"manual"}
//	400    {"error":"..."} — unknown suffix, profile not rate-limited, bad or
//	       past `until`; nothing is written in any of those cases.
func (s *Server) handleRateLimitOverride(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		writeError(w, http.StatusServiceUnavailable, "state_unavailable", "共享状态存储不可用，无法设置限额到期时间")
		return
	}
	var body struct {
		Suffix string `json:"suffix"`
		Until  string `json:"until"`
	}
	if !readJSON(w, r, &body, 4096) {
		return
	}
	cfg := s.cfg.Current()
	rawSuffix := strings.TrimSpace(body.Suffix)
	suffix := normalizeSuffix(rawSuffix)
	if suffix == "" {
		writeError(w, http.StatusBadRequest, "invalid_suffix", "未知方案 \""+rawSuffix+"\"")
		return
	}
	name := resolveProfileName(cfg, suffix)
	if name == "" {
		writeError(w, http.StatusBadRequest, "invalid_suffix", "未知方案 \""+rawSuffix+"\"")
		return
	}

	now := s.now()
	oldResume, limited := s.rateWindow(name, now)
	if !limited {
		writeError(w, http.StatusBadRequest, "not_rate_limited", "方案 \""+name+"\" 当前不在限额状态，无需设置到期时间")
		return
	}

	until, ok := parseBeijingDateTime(body.Until)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_until", "到期时间格式应为 YYYY-MM-DD HH:mm:ss（北京时间）或 ISO8601")
		return
	}
	if !until.After(now) {
		writeError(w, http.StatusBadRequest, "invalid_until", "到期时间必须晚于当前时间")
		return
	}

	record, err := json.Marshal(adminRateWindow{ResumeAtMS: until.UnixMilli(), Source: "manual"})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "failed to encode rate window")
		return
	}
	// Keep the record alive past the deadline so the admin list still shows the
	// manual source right after it expires; the gateway removes expired entries
	// lazily on the next check.
	ttl := time.Until(until) + 24*time.Hour
	if ttl < time.Hour {
		ttl = time.Hour
	}
	s.st.Set(r.Context(), state.Key("rlstate", name), string(record), ttl)
	s.auditEvent(r, "ratelimit.override", name,
		"手动设置方案 \""+name+"\" 的限额到期时间："+beijingTimeString(oldResume)+" → "+beijingTimeString(until)+"（到期前自动切换到备选方案）")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"profile":  name,
		"suffix":   suffix,
		"resumeAt": until.UnixMilli(),
		"source":   "manual",
	})
}

// rateWindow reads the shared rate-limit record for one profile. Expired or
// malformed records are treated as "not limited" (and cleaned up when they
// exist), matching gateway.profileRateLimited.
func (s *Server) rateWindow(profile string, now time.Time) (time.Time, bool) {
	raw, ok := s.st.Get(context.Background(), state.Key("rlstate", profile))
	if !ok {
		return time.Time{}, false
	}
	var win adminRateWindow
	if err := json.Unmarshal([]byte(raw), &win); err != nil || win.ResumeAtMS == 0 {
		s.st.Del(context.Background(), state.Key("rlstate", profile))
		return time.Time{}, false
	}
	resume := time.UnixMilli(win.ResumeAtMS)
	if !now.Before(resume) {
		s.st.Del(context.Background(), state.Key("rlstate", profile))
		return time.Time{}, false
	}
	return resume, true
}

// beijingTimeString formats a timestamp as Beijing "YYYY-MM-DD HH:mm:ss".
func beijingTimeString(t time.Time) string {
	return biztime.In(t).Format("2006-01-02 15:04:05")
}
