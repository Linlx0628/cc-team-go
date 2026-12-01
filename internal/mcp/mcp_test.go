package mcp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cc-team-go/internal/config"
)

// testServer assembles a Server with a config that has one member key and one
// profile per protocol, plus fake member/admin APIs.
func testServer(t *testing.T, reviewEnabled bool) (*Server, *fakeAPI) {
	t.Helper()
	cfg := config.Default()
	cfg.Users = map[string]*config.User{"jx-test": {Username: "测试员"}}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]*config.Profile{}
	}
	for i, proto := range []config.Protocol{config.ProtocolAnthropic, config.ProtocolResponses} {
		suffix := []string{"glm", "codex"}[i]
		cfg.Profiles[suffix+"-profile"] = &config.Profile{
			Name:      suffix + "-profile",
			Suffix:    suffix,
			Protocol:  proto,
			IsDefault: true,
			Upstream:  "https://example.test/v1",
			Users:     map[string]*config.ProfileUser{"jx-test": {Key: "sk-real"}},
		}
	}
	if reviewEnabled {
		cfg.CodeReview.Enabled = true
		cfg.CodeReview.Repos = []*config.ReviewRepo{{
			ID: "repo-1", Name: "demo", Enabled: true, APITrigger: true,
			Members: []string{"jx-test"},
		}}
	}
	mgr := config.NewManager("", cfg)
	api := &fakeAPI{}
	wiki := t.TempDir()
	if err := os.WriteFile(filepath.Join(wiki, "README.md"), []byte("# 手册"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wiki, "_sidebar.md"), []byte("- 目录"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Config: mgr, Member: http.HandlerFunc(api.member), Admin: http.HandlerFunc(api.admin), WikiDir: wiki})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return srv, api
}

// fakeAPI records the internal calls and answers with canned payloads.
type fakeAPI struct {
	paths []string
}

func (f *fakeAPI) member(w http.ResponseWriter, r *http.Request) {
	f.paths = append(f.paths, r.URL.Path)
	if r.Header.Get("Authorization") != "Bearer jx-test" {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad key"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/my-usage":
		if r.URL.Query().Get("section") == "rates" {
			_, _ = w.Write([]byte(`{"rateCards":[{"profile":"glm-profile","rows":[{"model":"glm-4.6","rate":1}]}],"note":"价目"}`))
			return
		}
		_, _ = w.Write([]byte(`{"username":"测试员","quota":{"profiles":[]},"today":{"input":10,"output":20},"models":{},"clients":{},"hourly":{},"cache":{"hitRate":50},"range":{"start":"2026-11-01","end":"2026-11-07"}}`))
	case "/api/checkin/status":
		_, _ = w.Write([]byte(`{"checkedInToday":false,"streak":2}`))
	case "/api/quota-request":
		_, _ = w.Write([]byte(`{"remainingThisWeek":2,"pools":[]}`))
	case "/api/my-review":
		_, _ = w.Write([]byte(`{"available":true,"items":[{"id":7,"repoName":"demo","statusLabel":"完成"}]}`))
	case "/api/my-review/run":
		_, _ = w.Write([]byte(`{"item":{"id":7},"comments":[{"file":"a.go","line":3,"message":"问题"}]}`))
	default:
		_, _ = w.Write([]byte(`{}`))
	}
}

func (f *fakeAPI) admin(w http.ResponseWriter, r *http.Request) {
	f.paths = append(f.paths, r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ok":true,"queued":[7]}`))
}

func mcpPost(t *testing.T, h http.Handler, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func TestMethodAndAuth(t *testing.T) {
	srv, _ := testServer(t, false)
	req := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", rec.Code)
	}
	if rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("Allow = %q", rec.Header().Get("Allow"))
	}
	if resp := mcpPost(t, srv, "", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); resp.Code != http.StatusUnauthorized {
		t.Fatalf("no key status = %d", resp.Code)
	}
	if resp := mcpPost(t, srv, "jx-nope", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); resp.Code != http.StatusUnauthorized {
		t.Fatalf("bad key status = %d", resp.Code)
	}
}

func TestInitializeAndTools(t *testing.T) {
	srv, _ := testServer(t, false)
	rec := mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"2024-11-05"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d", rec.Code)
	}
	out := decode(t, rec)
	result := out["result"].(map[string]any)
	if result["protocolVersion"] != "2024-11-05" {
		t.Fatalf("protocolVersion = %v", result["protocolVersion"])
	}
	rec = mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`)
	if got := decode(t, rec)["result"].(map[string]any)["protocolVersion"]; got != latestProtocol {
		t.Fatalf("fallback protocol = %v", got)
	}

	rec = mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	out = decode(t, rec)
	tools := out["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("tool count without review access = %d", len(tools))
	}
	for _, raw := range tools {
		name := raw.(map[string]any)["name"].(string)
		if strings.HasPrefix(name, "code_review_") {
			t.Fatalf("review tool leaked without permission: %s", name)
		}
	}
}

func TestReviewToolsVisibleWithPermission(t *testing.T) {
	srv, _ := testServer(t, true)
	rec := mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	tools := decode(t, rec)["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 9 {
		t.Fatalf("tool count with review access = %d", len(tools))
	}
}

func TestToolsCall(t *testing.T) {
	srv, api := testServer(t, false)
	rec := mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"my_usage","arguments":{"start":"2026-11-01","end":"2026-11-07","protocol":"anthropic"}}}`)
	out := decode(t, rec)
	result := out["result"].(map[string]any)
	if result["today"] == nil || result["range"] == nil {
		t.Fatalf("my_usage result = %v", result)
	}
	// The delegated call must reach the member API with the caller's key and
	// pass the range/protocol query through.
	if len(api.paths) == 0 || api.paths[0] != "/api/my-usage" {
		t.Fatalf("paths = %v", api.paths)
	}

	rec = mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"my_quota","arguments":{}}}`)
	result = decode(t, rec)["result"].(map[string]any)
	if result["today"] == nil || result["checkin"] == nil {
		t.Fatalf("my_quota result = %v", result)
	}

	rec = mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"request_quota","arguments":{"reason":""}}}`)
	if out := decode(t, rec); out["error"] == nil {
		t.Fatalf("empty reason should fail: %v", out)
	}

	rec = mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"nope","arguments":{}}}`)
	if decode(t, rec)["error"] == nil {
		t.Fatal("unknown tool should fail")
	}
}

func TestResources(t *testing.T) {
	srv, _ := testServer(t, false)
	rec := mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`)
	resources := decode(t, rec)["result"].(map[string]any)["resources"].([]any)
	if len(resources) != 1 {
		t.Fatalf("resources = %d (docsify partials must be excluded)", len(resources))
	}
	if uri := resources[0].(map[string]any)["uri"]; uri != "wiki://README.md" {
		t.Fatalf("uri = %v", uri)
	}

	rec = mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"wiki://README.md"}}`)
	contents := decode(t, rec)["result"].(map[string]any)["contents"].([]any)
	if len(contents) != 1 || contents[0].(map[string]any)["text"] != "# 手册" {
		t.Fatalf("contents = %v", contents)
	}

	rec = mcpPost(t, srv, "jx-test", `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"wiki://../etc/passwd"}}`)
	if decode(t, rec)["error"] == nil {
		t.Fatal("path traversal must be rejected")
	}
}
