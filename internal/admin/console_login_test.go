package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/config"
)

func newConsoleLoginEnv(t *testing.T) *testEnv {
	t.Helper()
	env := newTestEnv(t)
	err := env.cfg.Update(context.Background(), func(c *config.Config) error {
		c.UpstreamQuota.Enabled = true
		c.UpstreamQuota.Providers = map[string]*config.UpstreamProvider{
			"aliyun-bailian-plan": {
				Enabled: true,
				Extra:   map[string]string{"consoleSite": "domestic"},
				Label:   "阿里云百炼 Coding Plan",
			},
			"stepfun-plan": {Enabled: false, Extra: map[string]string{}},
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed upstream providers: %v", err)
	}
	return env
}

func postJSONBody(t *testing.T, h http.HandlerFunc, path string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestConsoleLoginStartAndCallback(t *testing.T) {
	env := newConsoleLoginEnv(t)

	rec := postJSONBody(t, env.srv.handleConsoleLoginStart, "/api/upstream-quota/console-login/start", map[string]any{"id": "aliyun-bailian-plan"})
	if rec.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", rec.Code, rec.Body.String())
	}
	var started struct {
		State      string `json:"state"`
		URL        string `json:"url"`
		Notice     string `json:"notice"`
		Loopback   bool   `json:"loopback"`
		Field      string `json:"field"`
		ExpiresInM int64  `json:"expiresInMs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if started.State == "" || !strings.Contains(started.URL, "console-login?notice=") || !strings.Contains(started.URL, "state="+started.State) {
		t.Fatalf("bad start payload: %+v", started)
	}
	if started.Field != "consoleToken" || started.ExpiresInM != int64(10*time.Minute/time.Millisecond) {
		t.Fatalf("bad field/ttl: %+v", started)
	}

	// 伪造 state：按官方 CLI 的约定回 400 bad state。
	bad := httptest.NewRequest(http.MethodPost, "/?state=deadbeef", strings.NewReader(`{"access_token":"x"}`))
	bad.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	if !env.srv.TryConsoleLoginCallback(badRec, bad) || badRec.Code != http.StatusBadRequest || badRec.Body.String() != "bad state\n" {
		t.Fatalf("unknown state: handled=%v code=%d body=%q", true, badRec.Code, badRec.Body.String())
	}

	// 合法回调：浏览器把令牌 POST 回根路径 ?state=…。
	cb := httptest.NewRequest(http.MethodPost, "/?state="+started.State, strings.NewReader(`{"access_token":"tok-abc-123","console_region":"cn-beijing","console_site":"international"}`))
	cb.Header.Set("Content-Type", "application/json")
	cbRec := httptest.NewRecorder()
	if !env.srv.TryConsoleLoginCallback(cbRec, cb) {
		t.Fatal("callback should be handled")
	}
	if cbRec.Code != http.StatusOK || cbRec.Body.String() != "OK\n" {
		t.Fatalf("callback status=%d body=%q", cbRec.Code, cbRec.Body.String())
	}
	if got := cbRec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("missing CORS header: %q", got)
	}

	// 配置已落盘（内存 Manager 版本）。
	p := env.cfg.Current().UpstreamQuota.Providers["aliyun-bailian-plan"]
	if p == nil || p.Extra["consoleToken"] != "tok-abc-123" || p.Extra["consoleRegion"] != "cn-beijing" || p.Extra["consoleSite"] != "international" {
		t.Fatalf("token not applied: %+v", p)
	}

	// poll 读到 saved。
	pollRec := postJSONBody(t, env.srv.handleConsoleLoginPoll, "/api/upstream-quota/console-login/poll", map[string]any{"state": started.State})
	if pollRec.Code != http.StatusOK || !strings.Contains(pollRec.Body.String(), `"status":"saved"`) {
		t.Fatalf("poll status=%d body=%s", pollRec.Code, pollRec.Body.String())
	}

	// 清除令牌。
	clearRec := postJSONBody(t, env.srv.handleConsoleLoginClear, "/api/upstream-quota/console-login/clear", map[string]any{"id": "aliyun-bailian-plan"})
	if clearRec.Code != http.StatusOK || !strings.Contains(clearRec.Body.String(), `"cleared":true`) {
		t.Fatalf("clear status=%d body=%s", clearRec.Code, clearRec.Body.String())
	}
	if p := env.cfg.Current().UpstreamQuota.Providers["aliyun-bailian-plan"]; strings.TrimSpace(p.Extra["consoleToken"]) != "" {
		t.Fatalf("token not cleared: %+v", p.Extra)
	}
}

func TestConsoleLoginUnsupportedProvider(t *testing.T) {
	env := newConsoleLoginEnv(t)
	rec := postJSONBody(t, env.srv.handleConsoleLoginStart, "/api/upstream-quota/console-login/start", map[string]any{"id": "stepfun-plan"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unsupported provider should 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	poll := postJSONBody(t, env.srv.handleConsoleLoginPoll, "/api/upstream-quota/console-login/poll", map[string]any{"state": "nope"})
	if poll.Code != http.StatusOK || !strings.Contains(poll.Body.String(), `"status":"expired"`) {
		t.Fatalf("expired poll: %d %s", poll.Code, poll.Body.String())
	}
}

func TestConsoleLoginCallbackIgnoresAPIAndV1Paths(t *testing.T) {
	env := newConsoleLoginEnv(t)
	req := httptest.NewRequest(http.MethodPost, "/api/settings?state=abc", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if env.srv.TryConsoleLoginCallback(rec, req) {
		t.Fatal("api path must not be intercepted as console callback")
	}
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages?state=abc", strings.NewReader("{}"))
	rec2 := httptest.NewRecorder()
	if env.srv.TryConsoleLoginCallback(rec2, req2) {
		t.Fatal("v1 path must not be intercepted as console callback")
	}
}
