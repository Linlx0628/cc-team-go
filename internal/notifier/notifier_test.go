package notifier

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/state"
)

type recorded struct {
	method string
	path   string
	body   string
}

func TestNotifyFanout(t *testing.T) {
	var (
		mu  sync.Mutex
		got []recorded
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, recorded{method: r.Method, path: r.URL.Path, body: string(body)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"errcode":0}`))
	}))
	defer srv.Close()

	cfg := config.NotifierConfig{
		Enabled:         true,
		FeishuWebhook:   srv.URL + "/feishu",
		DingtalkWebhook: srv.URL + "/dingtalk",
		WecomWebhook:    srv.URL + "/wecom",
		BarkServer:      srv.URL,
		BarkDeviceKey:   "device-1",
	}
	n := New(func() config.NotifierConfig { return cfg }, nil, nil)
	res := n.Notify(context.Background(), Event{
		Kind:  KindTest,
		Title: "上游熔断",
		Text:  "GLM 连续失败 5 次",
		URL:   "https://example.test/dashboard",
	})
	if len(res.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", res.Errors)
	}
	if len(res.Sent) != 4 {
		t.Fatalf("sent = %v, want 4 channels", res.Sent)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("recorded %d requests, want 4: %+v", len(got), got)
	}
	for _, rec := range got {
		if rec.path == "/feishu" {
			if !strings.Contains(rec.body, `"msg_type":"text"`) || !strings.Contains(rec.body, "上游熔断") {
				t.Errorf("feishu payload wrong: %s", rec.body)
			}
		}
		if rec.path == "/bark" || strings.HasPrefix(rec.path, "/device-1/") {
			if rec.method != http.MethodGet {
				t.Errorf("bark method = %s, want GET", rec.method)
			}
		}
	}
}

func TestNotifierDisabled(t *testing.T) {
	cfg := config.NotifierConfig{Enabled: false, FeishuWebhook: "http://127.0.0.1:1/hook"}
	n := New(func() config.NotifierConfig { return cfg }, nil, nil)
	res := n.Notify(context.Background(), Event{Kind: KindIncident, Title: "x"})
	if !res.Skipped {
		t.Fatal("disabled notifier should skip")
	}
	// Force (settings test button) still attempts delivery.
	res = n.Notify(context.Background(), Event{Kind: KindTest, Title: "x", Force: true})
	if res.Skipped {
		t.Fatal("forced notification must not be skipped by the enabled flag")
	}
}

func TestRecoveryGated(t *testing.T) {
	cfg := config.NotifierConfig{Enabled: true, NotifyRecovery: false}
	n := New(func() config.NotifierConfig { return cfg }, nil, nil)
	if res := n.Notify(context.Background(), Event{Kind: KindRecovery, Title: "恢复"}); !res.Skipped {
		t.Fatal("recovery must be skipped when notifyRecovery=false")
	}
}

func TestIncidentDedupeSharedState(t *testing.T) {
	st := state.NewMemory("test:")
	cfg := config.NotifierConfig{Enabled: true, MinIntervalSeconds: 300}
	n := New(func() config.NotifierConfig { return cfg }, st, nil)
	ctx := context.Background()
	first := n.Notify(ctx, Event{Kind: KindIncident, Title: "boom", DedupeKey: "group-a"})
	if first.Skipped {
		t.Fatal("first incident should pass (even though no channel is configured)")
	}
	second := n.Notify(ctx, Event{Kind: KindIncident, Title: "boom", DedupeKey: "group-a"})
	if !second.Skipped {
		t.Fatal("second incident with the same dedupe key must be skipped")
	}
	other := n.Notify(ctx, Event{Kind: KindIncident, Title: "boom", DedupeKey: "group-b"})
	if other.Skipped {
		t.Fatal("a different dedupe key must pass")
	}
}

func TestIncidentDedupeLocalFallback(t *testing.T) {
	cfg := config.NotifierConfig{Enabled: true, MinIntervalSeconds: 300}
	n := New(func() config.NotifierConfig { return cfg }, nil, nil)
	ctx := context.Background()
	n.Notify(ctx, Event{Kind: KindIncident, Title: "a"})
	if res := n.Notify(ctx, Event{Kind: KindIncident, Title: "b"}); !res.Skipped {
		t.Fatal("global incident window should dedupe without an explicit key")
	}
}

func TestNoChannels(t *testing.T) {
	cfg := config.NotifierConfig{Enabled: true}
	n := New(func() config.NotifierConfig { return cfg }, nil, nil)
	res := n.Notify(context.Background(), Event{Kind: KindTest, Title: "x", Force: true})
	if res.Skipped || res.Errors["*"] == "" {
		t.Fatalf("expected no-channel error, got %+v", res)
	}
	if err := res.Err(); err == nil {
		t.Fatal("Err() must aggregate channel errors")
	}
}

func TestBuildEmail(t *testing.T) {
	cfg := config.NotifierConfig{
		SMTPHost:     "smtp.example.test",
		SMTPFrom:     "bot@example.test",
		SMTPFromName: "CC Team",
	}
	recipients := []string{"a@example.test", "b@example.test"}
	raw := string(buildEmail(cfg, recipients, message{title: "配额告警", text: "今日用量 95%", url: "https://example.test"}, time.Unix(1_760_000_000, 0)))
	for _, want := range []string{
		"To: a@example.test, b@example.test\r\n",
		"Content-Transfer-Encoding: base64\r\n",
		"Content-Type: text/plain; charset=UTF-8\r\n",
		"Subject: =?UTF-8?",
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("email missing %q:\n%s", want, raw)
		}
	}
	bodyPart := raw[strings.Index(raw, "\r\n\r\n")+4:]
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.TrimSpace(bodyPart), "\r\n", ""))
	if err != nil {
		t.Fatalf("body is not base64: %v", err)
	}
	if !strings.Contains(string(decoded), "配额告警") || !strings.Contains(string(decoded), "今日用量 95%") {
		t.Errorf("decoded body = %q", decoded)
	}
}

func TestPostJSONProviderError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":19001,"msg":"invalid webhook"}`))
	}))
	defer srv.Close()
	cfg := config.NotifierConfig{Enabled: true, FeishuWebhook: srv.URL}
	n := New(func() config.NotifierConfig { return cfg }, nil, nil)
	res := n.Notify(context.Background(), Event{Kind: KindTest, Title: "x", Force: true})
	if res.Errors["feishu"] == "" {
		t.Fatalf("expected feishu error, got %+v", res)
	}
	// sanity: a successful JSON payload is still valid JSON for the parser.
	marshaled, _ := json.Marshal(map[string]any{"ok": true})
	if string(marshaled) != `{"ok":true}` {
		t.Fatalf("json marshal sanity failed: %s", marshaled)
	}
}
