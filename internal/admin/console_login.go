package admin

// 阿里云百炼「控制台令牌」的浏览器授权回路（旧版 lib/bailian-console-login.mjs 的 Go 迁移）。
//
// 流程：管理员点「一键获取令牌」→ 后端开一个一次性 state 会话并返回控制台授权 URL →
// 浏览器在已登录的百炼控制台完成授权 → 控制台页面把 access_token POST 回本面板的
// 根路径（?state=…）→ 后端按 state 认领、把令牌写进 upstreamQuota.providers[id].extra。
//
// 回调契约与官方 bl CLI 一致：
//   - state 不匹配/已过期/伪造 → 400 "bad state\n"
//   - 成功 → 200 "OK\n"，并回 CORS 头（浏览器从 console.aliyun.com 跨域 POST 过来）
//   - 缺 access_token → 400 "missing access_token\n"
//
// 会话只存进程内 Map，10 分钟过期（与旧版一致）；多实例部署时应让该交互落在同一实例
// （面板通常单实例，或由运维在 LB 上固定 admin 流量）。

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/config"
)

const (
	bailianLoginTTL     = 10 * time.Minute
	bailianCallbackBody = 64 << 10
)

const (
	bailianOriginDomestic      = "https://bailian.console.aliyun.com"
	bailianOriginInternational = "https://modelstudio.console.alibabacloud.com"
)

// bailianConsoleField 是支持「一键获取控制台令牌」的 provider 及其目标 extra 字段。
var bailianConsoleField = map[string]string{
	"aliyun-tokenplan":    "consoleToken",
	"aliyun-bailian-plan": "consoleToken",
}

var bailianCallbackCORS = map[string]string{
	"Access-Control-Allow-Origin":          "*",
	"Access-Control-Allow-Methods":         "GET, POST, PUT, PATCH, OPTIONS",
	"Access-Control-Allow-Headers":         "Content-Type",
	"Access-Control-Allow-Private-Network": "true",
}

type bailianSession struct {
	ID         string
	State      string
	Site       string
	Status     string // pending | saved | error
	Error      string
	CreatedAt  time.Time
	Notice     string
	Loopback   bool
	NoticeFrom string
	Field      string
	SavedAt    *time.Time
}

var bailianSessions = struct {
	sync.Mutex
	m map[string]*bailianSession
}{m: map[string]*bailianSession{}}

func sweepBailianSessions(now time.Time) {
	bailianSessions.Lock()
	defer bailianSessions.Unlock()
	for state, s := range bailianSessions.m {
		if now.Sub(s.CreatedAt) > bailianLoginTTL {
			delete(bailianSessions.m, state)
		}
	}
}

func bailianOrigin(site string) string {
	if strings.EqualFold(strings.TrimSpace(site), "international") {
		return bailianOriginInternational
	}
	return bailianOriginDomestic
}

// isLoopbackNotice 的判断与旧版一致：只有回环地址不会被浏览器按 mixed-content 拦下
// （百炼控制台授权页的回调硬编码 http）。
func isLoopbackNotice(notice string) bool {
	raw := strings.ToLower(strings.TrimSpace(notice))
	if raw == "" {
		return false
	}
	host := raw
	if strings.HasPrefix(host, "[") {
		if end := strings.Index(host, "]"); end > 0 {
			host = host[1:end]
		} else {
			host = host[1:]
		}
	} else if strings.Count(host, ":") == 1 {
		host = strings.SplitN(host, ":", 2)[0]
	}
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// resolveBailianNotice：显式覆盖 > 浏览器 Host > 本机回环+端口。
func resolveBailianNotice(override, hostHeader string, localPort int) (notice, source string) {
	if v := strings.TrimSpace(override); v != "" {
		return v, "override"
	}
	if v := strings.TrimSpace(hostHeader); v != "" {
		return v, "host"
	}
	return "127.0.0.1:" + strconv.Itoa(localPort), "fallback"
}

type bailianCreds struct {
	Token  string
	APIKey string
	Site   string
	Region string
}

var bailianTokenKeys = []string{"access_token", "accessToken", "token"}
var bailianAPIKeyKeys = []string{"api_key", "apiKey"}
var bailianSiteKeys = []string{"console_site", "consoleSite", "site"}
var bailianRegionKeys = []string{"console_region", "consoleRegion", "region"}

func pickString(rec map[string]any, keys []string) string {
	for _, k := range keys {
		if v, ok := rec[k]; ok {
			s := strings.TrimSpace(fmt.Sprint(v))
			if s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

func fromBailianRecord(rec map[string]any, out *bailianCreds) {
	if rec == nil {
		return
	}
	if out.Token == "" {
		out.Token = pickString(rec, bailianTokenKeys)
	}
	if out.APIKey == "" {
		out.APIKey = pickString(rec, bailianAPIKeyKeys)
	}
	if out.Site == "" {
		out.Site = pickString(rec, bailianSiteKeys)
	}
	if out.Region == "" {
		out.Region = pickString(rec, bailianRegionKeys)
	}
	if data, ok := rec["data"].(map[string]any); ok {
		fromBailianRecord(data, out)
	}
}

func parseBailianMultipart(body, boundary string) map[string]any {
	out := map[string]any{}
	if boundary == "" {
		return out
	}
	for _, part := range strings.Split(body, "--"+boundary) {
		name := ""
		if i := strings.Index(part, `name="`); i >= 0 {
			rest := part[i+6:]
			if j := strings.Index(rest, `"`); j > 0 {
				name = rest[:j]
			}
		}
		if name == "" {
			continue
		}
		if idx := strings.Index(part, "\r\n\r\n"); idx >= 0 {
			out[name] = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(part[idx+4:], "\r\n"), "\n--"))
		}
	}
	return out
}

// extractBailianCreds：query 优先，body 覆盖；支持 JSON / 表单 / multipart / 裸令牌。
func extractBailianCreds(rawURL, contentType, body string) bailianCreds {
	var out bailianCreds
	if u, err := http.NewRequest(http.MethodPost, rawURL, nil); err == nil {
		q := u.URL.Query()
		rec := map[string]any{}
		for k := range q {
			rec[k] = q.Get(k)
		}
		fromBailianRecord(rec, &out)
	}
	raw := strings.TrimSpace(body)
	if raw == "" {
		return out
	}
	ct := strings.ToLower(contentType)
	var parsed map[string]any
	switch {
	case strings.Contains(ct, "json"):
		_ = json.Unmarshal([]byte(raw), &parsed)
	case strings.Contains(ct, "x-www-form-urlencoded"):
		parsed = map[string]any{}
		for k, v := range parseForm(raw) {
			parsed[k] = v
		}
	case strings.Contains(ct, "multipart/form-data"):
		if _, params, err := mime.ParseMediaType(contentType); err == nil {
			parsed = parseBailianMultipart(raw, params["boundary"])
		}
	}
	if parsed == nil {
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			if form := parseForm(raw); len(form) > 0 {
				parsed = map[string]any{}
				for k, v := range form {
					parsed[k] = v
				}
			}
		}
	}
	fromBailianRecord(parsed, &out)
	if out.Token == "" && !strings.ContainsAny(raw, " \t\r\n") && len(raw) >= 16 {
		out.Token = raw
	}
	return out
}

func parseForm(raw string) map[string]string {
	out := map[string]string{}
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		ku, err1 := urlQueryUnescape(k)
		vu, err2 := urlQueryUnescape(v)
		if err1 != nil || err2 != nil {
			continue
		}
		out[ku] = vu
	}
	return out
}

func urlQueryUnescape(s string) (string, error) { return url.QueryUnescape(s) }
func urlQueryEscape(s string) string            { return url.QueryEscape(s) }

// handleConsoleLoginStart handles POST /api/upstream-quota/console-login/start.
func (s *Server) handleConsoleLoginStart(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		ID string `json:"id"`
	}
	if !readJSON(w, r, &payload, 1<<20) {
		return
	}
	id := strings.TrimSpace(payload.ID)
	field, ok := bailianConsoleField[id]
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "该接入点不支持一键获取令牌")
		return
	}
	sweepBailianSessions(time.Now())

	cfg := s.cfg.Current()
	uq := cfg.UpstreamQuota
	site := "domestic"
	override := ""
	if p := uq.Providers[id]; p != nil {
		if v := strings.TrimSpace(p.Extra["consoleSite"]); v != "" {
			site = v
		}
		override = strings.TrimSpace(p.Extra["consoleCallback"])
	}
	localPort := 0
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		if host, port, err := net.SplitHostPort(addr.String()); err == nil && host != "" {
			_ = host
			if p, err := strconv.Atoi(port); err == nil {
				localPort = p
			}
		}
	}
	notice, source := resolveBailianNotice(override, r.Host, localPort)
	state := randomHex(16)
	origin := bailianOrigin(site)
	url := origin + "/console-login?notice=" + notice + "?state=" + urlQueryEscape(state)

	bailianSessions.Lock()
	bailianSessions.m[state] = &bailianSession{
		ID: id, State: state, Site: site, Status: "pending",
		CreatedAt: time.Now(), Notice: notice, Loopback: isLoopbackNotice(notice),
		NoticeFrom: source, Field: field,
	}
	bailianSessions.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"state":        state,
		"url":          url,
		"notice":       notice,
		"loopback":     isLoopbackNotice(notice),
		"noticeSource": source,
		"expiresInMs":  int64(bailianLoginTTL / time.Millisecond),
		"field":        field,
	})
}

// handleConsoleLoginPoll handles POST /api/upstream-quota/console-login/poll.
func (s *Server) handleConsoleLoginPoll(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		State string `json:"state"`
	}
	if !readJSON(w, r, &payload, 1<<20) {
		return
	}
	state := strings.TrimSpace(payload.State)
	bailianSessions.Lock()
	sess := bailianSessions.m[state]
	bailianSessions.Unlock()
	if sess == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "expired", "error": "授权会话不存在或已过期，请重新点「获取令牌」"})
		return
	}
	switch sess.Status {
	case "saved":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "saved", "field": sess.Field})
		time.AfterFunc(time.Minute, func() {
			bailianSessions.Lock()
			delete(bailianSessions.m, state)
			bailianSessions.Unlock()
		})
	case "error":
		bailianSessions.Lock()
		delete(bailianSessions.m, state)
		bailianSessions.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "status": "error", "error": sess.Error})
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "pending"})
	}
}

// handleConsoleLoginClear handles POST /api/upstream-quota/console-login/clear.
func (s *Server) handleConsoleLoginClear(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		ID string `json:"id"`
	}
	if !readJSON(w, r, &payload, 1<<20) {
		return
	}
	id := strings.TrimSpace(payload.ID)
	name, ok := providerDisplayName(s.cfg.Current(), id)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "该接入点没有「控制台令牌」这个字段")
		return
	}
	cleared := false
	err := s.cfg.Update(r.Context(), func(c *config.Config) error {
		p := c.UpstreamQuota.Providers[id]
		if p == nil {
			return fmt.Errorf("接入点 %q 不存在", id)
		}
		if p.Extra == nil {
			p.Extra = map[string]string{}
		}
		if strings.TrimSpace(p.Extra["consoleToken"]) != "" {
			cleared = true
			delete(p.Extra, "consoleToken")
		}
		return nil
	})
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.auditEvent(r, "upstreamQuota.clearConsoleToken", name, "清除了已保存的控制台令牌")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": cleared, "field": bailianConsoleField[id]})
}

// TryConsoleLoginCallback 在根路径上认领百炼控制台的回调（旧版在全局请求入口按
// ?state= 认领）。返回 true 表示请求由此处理。
func (s *Server) TryConsoleLoginCallback(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost && r.Method != http.MethodOptions {
		return false
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" || !strings.HasPrefix(r.URL.Path, "/") || strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/v1/") {
		return false
	}
	writeCORS := func(status int, body string) {
		for k, v := range bailianCallbackCORS {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	bailianSessions.Lock()
	sess := bailianSessions.m[state]
	bailianSessions.Unlock()
	if sess == nil {
		writeCORS(http.StatusBadRequest, "bad state\n")
		return true
	}
	if r.Method == http.MethodOptions {
		for k, v := range bailianCallbackCORS {
			w.Header().Set(k, v)
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, bailianCallbackBody))
	creds := extractBailianCreds(r.URL.RequestURI(), r.Header.Get("Content-Type"), string(body))
	if creds.Token == "" {
		writeCORS(http.StatusBadRequest, "missing access_token\n")
		return true
	}
	if err := s.applyBailianConsoleToken(r, sess, creds); err != nil {
		sess.Status = "error"
		sess.Error = err.Error()
		writeCORS(http.StatusInternalServerError, "save failed\n")
		return true
	}
	writeCORS(http.StatusOK, "OK\n")
	return true
}

func (s *Server) applyBailianConsoleToken(r *http.Request, sess *bailianSession, creds bailianCreds) error {
	err := s.cfg.Update(r.Context(), func(c *config.Config) error {
		p := c.UpstreamQuota.Providers[sess.ID]
		if p == nil {
			return fmt.Errorf("接入点 %q 不存在", sess.ID)
		}
		if p.Extra == nil {
			p.Extra = map[string]string{}
		}
		p.Extra[sess.Field] = creds.Token
		if creds.Region != "" {
			p.Extra["consoleRegion"] = creds.Region
		}
		if creds.Site != "" {
			p.Extra["consoleSite"] = creds.Site
		}
		return nil
	})
	if err != nil {
		return err
	}
	now := time.Now()
	sess.Status = "saved"
	sess.SavedAt = &now
	s.auditEvent(r, "upstreamQuota.consoleLogin", sess.ID, "通过浏览器授权更新了控制台令牌")
	return nil
}

func providerDisplayName(cfg *config.Config, id string) (string, bool) {
	if _, ok := bailianConsoleField[id]; !ok {
		return "", false
	}
	if p := cfg.UpstreamQuota.Providers[id]; p != nil {
		if strings.TrimSpace(p.Label) != "" {
			return strings.TrimSpace(p.Label), true
		}
	}
	return id, true
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}
