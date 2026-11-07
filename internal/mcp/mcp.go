// Package mcp implements the member-level MCP (Model Context Protocol) endpoint:
// a hand-written, stateless JSON-RPC 2.0 server reachable at POST /mcp.
//
// Legacy parity notes (token-monitor server.mjs "MCP 端点"):
//   - only POST is served; GET/others answer 405 with Allow: POST (no SSE);
//   - every POST is independent: no sessions, no batching;
//   - auth uses the same member virtual key as the member API: unknown key →401,
//     known key without any accessible profile →403;
//   - wiki pages are exposed as resources (wiki://<file>);
//   - trigger-style code-review tools are only listed for keys that may trigger
//     a review (repo member + apiTrigger enabled, or super user).
//
// Tools are executed by delegating to the existing HTTP APIs in-process, so the
// MCP surface always reflects the same numbers and permission rules as the web
// UI (my-usage, check-in, quota request, code review).
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
)

const (
	// Protocol versions accepted by the legacy server, newest first.
	protocol20250618 = "2025-06-18"
	protocol20250326 = "2025-03-26"
	protocol20241105 = "2024-11-05"

	// latestProtocol is returned when the client asks for an unknown version.
	latestProtocol = protocol20250618

	// maxBodyBytes mirrors the legacy 100KB request cap.
	maxBodyBytes = 100 * 1024

	defaultWikiDir = "wiki"
)

var protocolVersions = []string{protocol20250618, protocol20250326, protocol20241105}

// toolDef is one MCP tool descriptor.
type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	// review marks trigger-style code-review tools that are only visible to
	// keys allowed to trigger reviews.
	review bool
}

// Options wires the MCP server to the rest of the process.
type Options struct {
	// Config provides the live configuration snapshot (required).
	Config *config.Manager
	// Member is the member API handler (required). MCP authenticates the key
	// itself and then re-uses the member endpoints with that Authorization.
	Member http.Handler
	// Admin is the control-plane handler (required for code-review trigger).
	Admin http.Handler
	// WikiDir is the docsify directory exposed as MCP resources. Empty means
	// <cwd>/wiki; a missing directory yields an empty resource list.
	WikiDir string
	// Logger defaults to slog.Default.
	Logger *slog.Logger
}

// Server is the MCP endpoint handler.
type Server struct {
	cfg    *config.Manager
	member http.Handler
	admin  http.Handler
	wiki   string
	log    *slog.Logger
	tools  []toolDef
}

// New validates the dependencies and builds the handler set.
func New(opts Options) (*Server, error) {
	if opts.Config == nil {
		return nil, errors.New("mcp: 需要配置管理器")
	}
	if opts.Member == nil {
		return nil, errors.New("mcp: 需要成员 API handler")
	}
	if opts.Admin == nil {
		return nil, errors.New("mcp: 需要管理 API handler")
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	wiki := opts.WikiDir
	if wiki == "" {
		wiki = defaultWikiDir
	}
	return &Server{
		cfg:    opts.Config,
		member: opts.Member,
		admin:  opts.Admin,
		wiki:   wiki,
		log:    log,
		tools:  defaultTools(),
	}, nil
}

// ServeHTTP implements http.Handler (POST /mcp; 405 otherwise).
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handle(w, r) }

// Register mounts POST /mcp plus the 405 fallback for other methods.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("/mcp", s.handle)
}

// --- HTTP layer ----------------------------------------------------------

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key := auth.ExtractVirtualKey(r)
	member, status, message := s.authenticate(key)
	if status != 0 {
		writeJSON(w, status, map[string]any{"error": message})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "读取请求失败"})
		return
	}
	if len(body) > maxBodyBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "请求体过大（上限 100KB）"})
		return
	}

	var msg rpcRequest
	if err := json.Unmarshal(body, &msg); err != nil {
		s.writeRPCError(w, nil, -32700, "Parse error")
		return
	}
	if strings.TrimSpace(msg.Method) == "" {
		s.writeRPCError(w, msg.ID, -32600, "Invalid Request")
		return
	}
	if strings.HasPrefix(msg.Method, "notifications/") {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	ctx := r.Context()
	switch msg.Method {
	case "initialize":
		requested := ""
		if msg.Params != nil {
			requested = msg.Params.ProtocolVersion
		}
		s.writeRPCResult(w, msg.ID, map[string]any{
			"protocolVersion": s.protocolVersion(requested),
			"capabilities":    map[string]any{"tools": map[string]any{}, "resources": map[string]any{}},
			"serverInfo":      map[string]any{"name": "cc-team", "version": "1.0.0"},
		})
	case "ping":
		s.writeRPCResult(w, msg.ID, map[string]any{})
	case "tools/list":
		s.writeRPCResult(w, msg.ID, map[string]any{"tools": s.visibleTools(member)})
	case "tools/call":
		if msg.Params == nil {
			s.writeRPCError(w, msg.ID, -32602, "Invalid params")
			return
		}
		result, err := s.callTool(ctx, member, msg.Params.Name, msg.Params.Arguments)
		if err != nil {
			s.writeRPCError(w, msg.ID, -32603, err.Error())
			return
		}
		s.writeRPCResult(w, msg.ID, result)
	case "resources/list":
		s.writeRPCResult(w, msg.ID, map[string]any{"resources": s.resources()})
	case "resources/read":
		if msg.Params == nil || msg.Params.URI == "" {
			s.writeRPCError(w, msg.ID, -32602, "Invalid params")
			return
		}
		content, err := s.readResource(msg.Params.URI)
		if err != nil {
			s.writeRPCError(w, msg.ID, -32602, err.Error())
			return
		}
		s.writeRPCResult(w, msg.ID, map[string]any{"contents": []any{content}})
	default:
		s.writeRPCError(w, msg.ID, -32601, "Method not found")
	}
}

func (s *Server) protocolVersion(requested string) string {
	for _, v := range protocolVersions {
		if v == requested {
			return v
		}
	}
	return latestProtocol
}

// authenticate resolves the member virtual key. It mirrors the member API:
// unknown key →401, known but disabled/expired →403, no usable profile →403.
func (s *Server) authenticate(raw string) (*auth.Member, int, string) {
	if raw == "" {
		return nil, http.StatusUnauthorized, memberAuthError
	}
	cfg := s.cfg.Current()
	key := resolveUserKey(cfg, raw)
	if u := cfg.Users[key]; u != nil {
		if u.Disabled {
			return nil, http.StatusForbidden, "该虚拟Key已被禁用"
		}
		if u.ExpiresAt != nil && *u.ExpiresAt != "" {
			if t, err := time.Parse(time.RFC3339, *u.ExpiresAt); err == nil && t.Before(time.Now()) {
				return nil, http.StatusForbidden, "该虚拟Key已过期"
			}
		}
	}
	member, ok := auth.AuthenticateMember(cfg, key)
	if !ok || member == nil {
		return nil, http.StatusUnauthorized, memberAuthError
	}
	if len(cfg.AccessibleProfiles(key, member.Super, config.ProtocolAnthropic))+len(cfg.AccessibleProfiles(key, member.Super, config.ProtocolResponses)) == 0 {
		return nil, http.StatusForbidden, "该虚拟Key没有可用的方案"
	}
	return member, 0, ""
}

const memberAuthError = "认证失败：请提供有效的虚拟Key (Authorization: Bearer jx-...)"

// resolveUserKey accepts either the full virtual key or an unambiguous prefix
// (legacy /usage/<short> links use the 8-char prefix).
func resolveUserKey(cfg *config.Config, raw string) string {
	if _, ok := cfg.Users[raw]; ok {
		return raw
	}
	if len(raw) < 8 {
		return raw
	}
	match, n := "", 0
	for k := range cfg.Users {
		if strings.HasPrefix(k, raw) {
			match = k
			n++
		}
	}
	if n == 1 {
		return match
	}
	return raw
}

// --- tools ---------------------------------------------------------------

func (s *Server) visibleTools(member *auth.Member) []toolDef {
	canReview := s.canTrigger(member)
	out := make([]toolDef, 0, len(s.tools))
	for _, t := range s.tools {
		if t.review && !canReview {
			continue
		}
		out = append(out, t)
	}
	return out
}

// canTrigger reports whether the member may trigger code reviews: enabled
// feature, at least one visible repo, and (super user or API trigger allowed).
func (s *Server) canTrigger(member *auth.Member) bool {
	if member == nil {
		return false
	}
	cfg := s.cfg.Current()
	if !cfg.CodeReview.Enabled {
		return false
	}
	if member.Super {
		return true
	}
	for _, repo := range cfg.CodeReview.Repos {
		if repo == nil || !repo.Enabled || !repo.APITrigger {
			continue
		}
		for _, m := range repo.Members {
			if m == member.Key || (member.Name != "" && m == member.Name) {
				return true
			}
		}
	}
	return false
}

func (s *Server) callTool(ctx context.Context, member *auth.Member, name string, args map[string]any) (map[string]any, error) {
	switch name {
	case "my_quota":
		return s.toolMyQuota(ctx, member)
	case "price_list":
		return s.toolPriceList(ctx, member)
	case "check_in":
		return s.toolCheckIn(ctx, member, args)
	case "request_quota":
		return s.toolRequestQuota(ctx, member, args)
	case "my_usage":
		return s.toolMyUsage(ctx, member, args)
	case "leaderboard":
		return s.toolLeaderboard(ctx, member, args)
	case "code_review_list":
		return s.toolReviewList(ctx, member, args)
	case "code_review_trigger":
		return s.toolReviewTrigger(ctx, member, args)
	case "code_review_findings":
		return s.toolReviewFindings(ctx, member, args)
	default:
		return nil, fmt.Errorf("未知工具: %s", name)
	}
}

func (s *Server) toolMyQuota(ctx context.Context, m *auth.Member) (map[string]any, error) {
	var usage map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodGet, "/api/my-usage?section=overview", nil, &usage); err != nil {
		return nil, err
	}
	var checkin map[string]any
	_ = s.memberJSON(ctx, m.Key, http.MethodGet, "/api/checkin/status", nil, &checkin)
	var request map[string]any
	_ = s.memberJSON(ctx, m.Key, http.MethodGet, "/api/quota-request", nil, &request)
	return map[string]any{
		"username": usage["username"],
		"quotas":   usage["quota"],
		"today":    usage["today"],
		"checkin":  checkin,
		"quotaRequest": map[string]any{
			"remainingThisWeek": request["remainingThisWeek"],
			"pools":             request["pools"],
		},
	}, nil
}

func (s *Server) toolPriceList(ctx context.Context, m *auth.Member) (map[string]any, error) {
	var usage map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodGet, "/api/my-usage?section=rates", nil, &usage); err != nil {
		return nil, err
	}
	return map[string]any{"rateCards": usage["rateCards"], "note": usage["note"]}, nil
}

func (s *Server) toolCheckIn(ctx context.Context, m *auth.Member, args map[string]any) (map[string]any, error) {
	var out map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodPost, "/api/checkin", args, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) toolRequestQuota(ctx context.Context, m *auth.Member, args map[string]any) (map[string]any, error) {
	reason, _ := args["reason"].(string)
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil, errors.New("必须填写加量申请理由")
	}
	body := map[string]any{"reason": reason}
	if pool, _ := args["pool"].(string); strings.TrimSpace(pool) != "" {
		body["pool"] = strings.TrimSpace(pool)
	}
	var out map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodPost, "/api/quota-request", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) toolMyUsage(ctx context.Context, m *auth.Member, args map[string]any) (map[string]any, error) {
	path := "/api/my-usage?section=overview"
	if start, _ := args["start"].(string); strings.TrimSpace(start) != "" {
		path += "&start=" + url.QueryEscape(strings.TrimSpace(start))
	}
	if end, _ := args["end"].(string); strings.TrimSpace(end) != "" {
		path += "&end=" + url.QueryEscape(strings.TrimSpace(end))
	}
	if proto, _ := args["protocol"].(string); proto == "anthropic" || proto == "responses" {
		path += "&protocol=" + proto
	}
	var out map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return map[string]any{
		"range":   out["range"],
		"today":   out["today"],
		"models":  out["models"],
		"clients": out["clients"],
		"hourly":  out["hourly"],
		"cache":   out["cache"],
		"quota":   out["quota"],
	}, nil
}

func (s *Server) toolLeaderboard(ctx context.Context, m *auth.Member, args map[string]any) (map[string]any, error) {
	dim, _ := args["dimension"].(string)
	win, _ := args["window"].(string)
	path := "/api/my-usage?section=leaderboard"
	if dim != "" {
		path += "&dimension=" + url.QueryEscape(dim)
	}
	if win != "" {
		path += "&window=" + url.QueryEscape(win)
	}
	var out map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return map[string]any{"leaderboard": out["leaderboard"], "note": out["note"]}, nil
}

func (s *Server) toolReviewList(ctx context.Context, m *auth.Member, args map[string]any) (map[string]any, error) {
	limit := 10
	if v, ok := args["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	if limit > 50 {
		limit = 50
	}
	var out map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodGet, fmt.Sprintf("/api/my-review?limit=%d", limit), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) toolReviewTrigger(ctx context.Context, m *auth.Member, args map[string]any) (map[string]any, error) {
	body := map[string]any{}
	if repo, _ := args["repo"].(string); strings.TrimSpace(repo) != "" {
		body["repo"] = strings.TrimSpace(repo)
	}
	var out map[string]any
	if err := s.adminJSON(ctx, m.Key, http.MethodPost, "/api/code-review/trigger", body, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) toolReviewFindings(ctx context.Context, m *auth.Member, args map[string]any) (map[string]any, error) {
	var list map[string]any
	if err := s.memberJSON(ctx, m.Key, http.MethodGet, "/api/my-review?limit=10", nil, &list); err != nil {
		return nil, err
	}
	items, _ := list["items"].([]any)
	limit := 20
	if v, ok := args["limit"].(float64); ok && v > 0 {
		limit = int(v)
	}
	if limit > 100 {
		limit = 100
	}
	findings := []any{}
	for _, it := range items {
		row, _ := it.(map[string]any)
		id, _ := row["id"].(float64)
		if id <= 0 {
			continue
		}
		var detail map[string]any
		if err := s.memberJSON(ctx, m.Key, http.MethodGet, fmt.Sprintf("/api/my-review/run?id=%d", int64(id)), nil, &detail); err != nil {
			continue
		}
		comments, _ := detail["comments"].([]any)
		for _, c := range comments {
			cm, _ := c.(map[string]any)
			if cm == nil {
				continue
			}
			cm["repoName"] = row["repoName"]
			cm["runId"] = row["id"]
			cm["runStatus"] = row["statusLabel"]
			findings = append(findings, cm)
			if len(findings) >= limit {
				break
			}
		}
		if len(findings) >= limit {
			break
		}
	}
	return map[string]any{"findings": findings, "count": len(findings), "note": "只返回我是成员的仓库的评审意见；未评完（partial/coverageIncomplete）的运行不代表没有问题"}, nil
}

// --- internal API calls --------------------------------------------------

const usageURLTimeout = 5 * time.Second

// memberJSON performs a member-API call in-process with the caller's key.
func (s *Server) memberJSON(ctx context.Context, key, method, path string, body any, out any) error {
	return s.doJSON(ctx, s.member, key, method, path, body, out)
}

// adminJSON performs a control-plane call; only public member-key endpoints
// (currently the code-review trigger/webhook family) are called this way.
func (s *Server) adminJSON(ctx context.Context, key, method, path string, body any, out any) error {
	return s.doJSON(ctx, s.admin, key, method, path, body, out)
}

func (s *Server) doJSON(ctx context.Context, h http.Handler, key, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	reqCtx, cancel := context.WithTimeout(ctx, usageURLTimeout)
	defer cancel()
	req := httptest.NewRequest(method, path, reader).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	raw := rec.Body.Bytes()
	if rec.Code >= 400 {
		var e map[string]any
		_ = json.Unmarshal(raw, &e)
		msg, _ := e["error"].(string)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", rec.Code)
		}
		return errors.New(msg)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("解析接口响应失败: %w", err)
	}
	return nil
}

// --- wiki resources ------------------------------------------------------

type resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	MimeType    string `json:"mimeType"`
	Description string `json:"description"`
}

var wikiDescriptions = map[string]string{
	"README.md":            "手册首页与全站导航",
	"quick-start.md":       "快速上手：管理员与成员各自的第一步",
	"concepts.md":          "核心概念与术语表：方案/额度池/倍率/熔断/粘性会话…",
	"mechanism-quota.md":   "配额与计费机制：weighted_tokens 公式、额度池判定、429 结构",
	"mechanism-proxy.md":   "代理与调度机制：重试、熔断、failover、粘性会话、调度求值",
	"metrics-reference.md": "指标口径参考：每个数字怎么算出来的",
	"my-usage.md":          "我的用量页：签到、日历、用量分析、排行榜",
	"setup-guide.md":       "接入配置：Claude Code / Codex 三种接入方式",
	"faq.md":               "常见问题：429 的几种含义、报表与扣额对不上等",
	"mcp.md":               "MCP 接入：在 Claude Code / Codex 里使用成员工具",
}

// resources lists wiki pages as MCP resources (docsify partials excluded).
func (s *Server) resources() []resource {
	entries, err := os.ReadDir(s.wiki)
	if err != nil {
		return []resource{}
	}
	out := make([]resource, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".md")
		desc := wikiDescriptions[e.Name()]
		if desc == "" {
			desc = "使用手册页面"
		}
		out = append(out, resource{
			URI:         "wiki://" + e.Name(),
			Name:        name,
			Title:       e.Name(),
			MimeType:    "text/markdown",
			Description: desc,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].URI < out[j].URI })
	return out
}

func (s *Server) readResource(uri string) (map[string]any, error) {
	if !strings.HasPrefix(uri, "wiki://") {
		return nil, errors.New("未知资源: " + uri)
	}
	name := strings.TrimPrefix(uri, "wiki://")
	if name == "" || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		return nil, errors.New("非法的资源 URI")
	}
	path := filepath.Join(s.wiki, name)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("资源不存在: %s", name)
	}
	return map[string]any{
		"uri":      uri,
		"mimeType": "text/markdown",
		"text":     string(raw),
	}, nil
}

// --- JSON-RPC -----------------------------------------------------------------

type rpcRequest struct {
	JSONRPC string     `json:"jsonrpc"`
	ID      any        `json:"id"`
	Method  string     `json:"method"`
	Params  *rpcParams `json:"params"`
}

type rpcParams struct {
	Name            string         `json:"name"`
	Arguments       map[string]any `json:"arguments"`
	URI             string         `json:"uri"`
	ProtocolVersion string         `json:"protocolVersion"`
}

func (s *Server) writeRPCResult(w http.ResponseWriter, id any, result any) {
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *Server) writeRPCError(w http.ResponseWriter, id any, code int, message string) {
	writeJSON(w, http.StatusOK, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
