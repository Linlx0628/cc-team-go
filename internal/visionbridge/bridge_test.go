package visionbridge

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/gateway"
	"cc-team-go/migrations"
)

func testService(t *testing.T, upstream string) (*Service, *config.Config, *sql.DB) {
	t.Helper()
	sqlDB, dialect, err := db.Open(config.DatabaseConfig{
		Driver: "sqlite",
		DSN:    filepath.Join(t.TempDir(), "vision.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cfg := config.Default()
	cfg.Profiles = map[string]*config.Profile{
		"glm": {
			Name:            "GLM",
			Suffix:          "glm",
			Protocol:        config.ProtocolAnthropic,
			Upstream:        upstream,
			ModelAliases:    map[string]string{"glm-5": "glm-5"},
			ModelMultimodal: map[string]bool{"glm-5": false},
			ImageBridge:     config.ImageBridgeConfig{Model: "vision-model"},
			Users:           map[string]*config.ProfileUser{"u1": {Key: "real-key"}},
		},
	}
	cfg.Users = map[string]*config.User{"u1": {Username: "成员"}}
	svc := New(func() *config.Config { return cfg }, sqlDB, dialect, nil)
	return svc, cfg, sqlDB
}

func b64img() string { return base64.StdEncoding.EncodeToString([]byte("fake-image-bytes")) }

func anthropicBody(t *testing.T, withHistory bool) []byte {
	t.Helper()
	userImage := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": b64img()}}
	msgs := []any{}
	if withHistory {
		msgs = append(msgs, map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": b64img()}},
		}}, map[string]any{"role": "assistant", "content": "好的"})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "看图"},
		userImage,
	}})
	raw, _ := json.Marshal(map[string]any{"model": "glm-5", "messages": msgs})
	return raw
}

func helperReply(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"一张截图，显示按钮"}]}`))
}

func candidate(profile *config.Profile) *gateway.Candidate {
	return &gateway.Candidate{Profile: profile, Suffix: "glm"}
}

func TestBridgeReplacesFreshImageAndCaches(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		helperReply(w, r)
	}))
	defer srv.Close()
	svc, cfg, _ := testService(t, srv.URL)

	out, err := svc.Bridge(context.Background(), candidate(cfg.Profiles["glm"]), "glm-5", anthropicBody(t, false))
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if !strings.Contains(string(out), "一张截图") {
		t.Fatalf("rewritten body missing description: %s", out)
	}
	if strings.Contains(string(out), `"type":"image"`) {
		t.Fatalf("image block not replaced: %s", out)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("helper calls = %d", got)
	}
	// Second request with the same image must hit the persistent cache.
	if _, err := svc.Bridge(context.Background(), candidate(cfg.Profiles["glm"]), "glm-5", anthropicBody(t, false)); err != nil {
		t.Fatalf("bridge cached: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("helper calls after cache = %d", got)
	}
}

func TestBridgeHistoryImageBecomesPlaceholder(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		helperReply(w, r)
	}))
	defer srv.Close()
	svc, cfg, _ := testService(t, srv.URL)
	out, err := svc.Bridge(context.Background(), candidate(cfg.Profiles["glm"]), "glm-5", anthropicBody(t, true))
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if !strings.Contains(string(out), "历史图片本轮未识别") {
		t.Fatalf("history placeholder missing: %s", out)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("only fresh image should call helper, calls=%d", got)
	}
}

func TestBridgeResponsesBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"output":[{"type":"message","content":[{"type":"output_text","text":"图表显示增长"}]}]}`))
	}))
	defer srv.Close()
	svc, _, _ := testService(t, srv.URL)
	prof := &config.Profile{Name: "Codex", Suffix: "codex", Protocol: config.ProtocolResponses, Upstream: srv.URL,
		ModelAliases: map[string]string{"gpt-5.1": "gpt-5.1"}, ModelMultimodal: map[string]bool{"gpt-5.1": false},
		ImageBridge: config.ImageBridgeConfig{Model: "vision-model"},
		Users:       map[string]*config.ProfileUser{"u1": {Key: "real-key"}}}
	raw, _ := json.Marshal(map[string]any{"input": []any{map[string]any{
		"type": "message", "role": "user",
		"content": []any{
			map[string]any{"type": "input_text", "text": "看图"},
			map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + b64img()},
		},
	}}})
	out, err := svc.Bridge(context.Background(), &gateway.Candidate{Profile: prof, Suffix: "codex"}, "gpt-5.1", raw)
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if !strings.Contains(string(out), "图表显示增长") || strings.Contains(string(out), "input_image") {
		t.Fatalf("responses image not replaced: %s", out)
	}
	if !strings.Contains(string(out), `"type":"input_text"`) {
		t.Fatalf("replacement text type wrong: %s", out)
	}
}

func TestBridgeHelperFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"model does not support images"}}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	svc, cfg, _ := testService(t, srv.URL)
	_, err := svc.Bridge(context.Background(), candidate(cfg.Profiles["glm"]), "glm-5", anthropicBody(t, false))
	if err == nil || !strings.Contains(err.Error(), "图片识别失败") {
		t.Fatalf("err = %v", err)
	}
}

func TestBridgeNoImagesPassthrough(t *testing.T) {
	svc, cfg, _ := testService(t, "http://unused.invalid")
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	out, err := svc.Bridge(context.Background(), candidate(cfg.Profiles["glm"]), "m", raw)
	if err != nil || out != nil {
		t.Fatalf("out=%s err=%v", out, err)
	}
}
