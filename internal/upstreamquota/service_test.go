package upstreamquota

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cc-team-go/internal/config"
)

func testConfig(t *testing.T, id string, pc *config.UpstreamProvider) *config.Config {
	t.Helper()
	c := config.Default()
	c.UpstreamQuota.Enabled = true
	c.UpstreamQuota.CacheSeconds = 60
	c.UpstreamQuota.TimeoutMS = 2000
	c.UpstreamQuota.AlertPercent = 20
	c.UpstreamQuota.Providers = make(map[string]*config.UpstreamProvider, len(providerDefs))
	for _, d := range providerDefs {
		c.UpstreamQuota.Providers[d.ID] = &config.UpstreamProvider{Enabled: d.ID == id}
	}
	if pc != nil {
		enabled := *pc
		enabled.Enabled = true
		c.UpstreamQuota.Providers[id] = &enabled
	}
	return c
}

func onlyService(t *testing.T, id string, pc *config.UpstreamProvider) (*Service, *config.Config) {
	t.Helper()
	c := testConfig(t, id, pc)
	return New(Deps{Config: func() *config.Config { return c }}), c
}

func writeJSON(t *testing.T, w http.ResponseWriter, v any) {
	t.Helper()
	writeJSONStatus(t, w, http.StatusOK, v)
}

func writeJSONStatus(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Errorf("encode: %v", err)
	}
}

func TestCatalog(t *testing.T) {
	s := New(Deps{})
	cat := s.Catalog()
	if len(cat) != len(providerDefs) || len(cat) != 22 {
		t.Fatalf("catalog = %d, want 22 (= %d)", len(cat), len(providerDefs))
	}
	seen := map[string]bool{}
	for _, st := range cat {
		if st.Key == "" || st.Provider == "" || st.Kind != "provider" || st.Label == "" {
			t.Fatalf("bad catalog entry: %+v", st)
		}
		if seen[st.Key] {
			t.Fatalf("duplicate catalog key %q", st.Key)
		}
		seen[st.Key] = true
	}
	if !seen["deepseek"] || !seen["glm"] || !seen["volcengine"] {
		t.Fatalf("catalog missing well-known providers: %v", seen)
	}
	if _, err := s.Status(context.Background(), "nope"); err != ErrNotFound {
		t.Fatalf("Status(unknown) err = %v, want ErrNotFound", err)
	}
}

func TestSnapshotDisabled(t *testing.T) {
	c := config.Default()
	c.UpstreamQuota.Enabled = false
	s := New(Deps{Config: func() *config.Config { return c }})
	snap, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Enabled {
		t.Fatal("snapshot should be disabled")
	}
	if len(snap.Providers) != 22 {
		t.Fatalf("providers = %d, want catalog of 22", len(snap.Providers))
	}
	for _, st := range snap.Providers {
		if st.Error == "" || st.Configured {
			t.Fatalf("disabled provider %s: %+v", st.Key, st)
		}
	}
	if snap.Summary.Total != 22 {
		t.Fatalf("summary total = %d", snap.Summary.Total)
	}
}

func TestDeepSeekStatus(t *testing.T) {
	var auth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user/balance" {
			t.Errorf("path = %s", r.URL.Path)
		}
		auth.Store(r.Header.Get("Authorization"))
		writeJSON(t, w, map[string]any{
			"is_available": true,
			"balance_infos": []any{
				map[string]any{"currency": "CNY", "total_balance": "12.34", "granted_balance": "2", "topped_up_balance": "10.34"},
			},
		})
	}))
	defer srv.Close()

	s, _ := onlyService(t, "deepseek", &config.UpstreamProvider{
		KeySource: "inline", APIKey: "sk-deepseek-test-123456", BaseURL: srv.URL,
	})
	st, err := s.Status(context.Background(), "deepseek")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK || !st.Configured {
		t.Fatalf("status = %+v", st)
	}
	if got := auth.Load(); got != "Bearer sk-deepseek-test-123456" {
		t.Fatalf("Authorization = %v", got)
	}
	if st.Remaining != 12.34 || st.Total != 12.34 || st.Unit != "CNY" {
		t.Fatalf("flatten failed: %+v", st)
	}
	if st.MaskedKey == "" || strings.Contains(st.MaskedKey, "sk-deepseek-test-123456") {
		t.Fatalf("key not masked: %q", st.MaskedKey)
	}
	if len(st.Items) != 1 || st.Items[0].Kind != "balance" {
		t.Fatalf("items = %+v", st.Items)
	}
}

func TestGLMStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/monitor/usage/quota/limit":
			if got := r.Header.Get("Authorization"); got != "glm-key-123456" {
				t.Errorf("glm Authorization = %q", got)
			}
			writeJSON(t, w, map[string]any{
				"data": map[string]any{"limits": []any{
					map[string]any{
						"type": "TOKENS_LIMIT", "unit": 3, "usage": "1000",
						"currentValue": "500", "remaining": "500", "percentage": 50,
						"nextResetTime": "2026-01-01T00:00:00Z",
					},
					map[string]any{
						"type": "TOKENS_LIMIT", "unit": 6, "usage": "5000",
						"currentValue": "1000", "remaining": "4000", "percentage": 20,
					},
				}},
			})
		case "/api/biz/account/query-customer-account-report":
			writeJSON(t, w, map[string]any{"data": map[string]any{"availableBalance": "88.5"}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	s, _ := onlyService(t, "glm", &config.UpstreamProvider{
		KeySource: "inline", APIKey: "glm-key-123456", BaseURL: srv.URL,
	})
	st, err := s.Status(context.Background(), "glm")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK {
		t.Fatalf("status = %+v", st)
	}
	if len(st.Items) != 3 {
		t.Fatalf("items = %d: %+v", len(st.Items), st.Items)
	}
	// 套餐窗口排最前，且 percentage=50 表示 50%（不是 0.5%）。
	first := st.Items[0]
	if first.Label != "5 小时窗口" || !first.Plan {
		t.Fatalf("first item = %+v", first)
	}
	if first.Percent == nil || *first.Percent != 50 {
		t.Fatalf("percent = %v", first.Percent)
	}
	if first.ResetsAt == nil || first.ResetsAt.IsZero() {
		t.Fatalf("resetsAt missing: %+v", first)
	}
}

func TestCacheAndStale(t *testing.T) {
	var calls, fail atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if fail.Load() == 1 {
			http.Error(w, `{"error":"boom"}`, http.StatusBadGateway)
			return
		}
		writeJSON(t, w, map[string]any{"balance_infos": []any{
			map[string]any{"currency": "CNY", "total_balance": "12.34"},
		}})
	}))
	defer srv.Close()

	s, _ := onlyService(t, "deepseek", &config.UpstreamProvider{
		KeySource: "inline", APIKey: "sk-key-abcdef", BaseURL: srv.URL,
	})
	now := time.Unix(1_700_000_000, 0)
	s.SetClock(func() time.Time { return now })

	first, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := findProvider(first, "deepseek"); !got.OK || got.FromCache {
		t.Fatalf("first snapshot: %+v", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d", calls.Load())
	}

	// TTL 内再次快照：命中缓存，不再请求上游。
	now = now.Add(10 * time.Second)
	second, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := findProvider(second, "deepseek")
	if !got.FromCache || calls.Load() != 1 {
		t.Fatalf("cache not used: fromCache=%v calls=%d", got.FromCache, calls.Load())
	}

	// TTL 过期：快照立即返回旧值（stale），后台刷新，不阻塞页面。
	fail.Store(1)
	now = now.Add(120 * time.Second)
	started := time.Now()
	third, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		t.Fatalf("stale snapshot blocked: %v", elapsed)
	}
	got = findProvider(third, "deepseek")
	if got.OK || !got.Stale {
		t.Fatalf("stale fallback failed: %+v", got)
	}
	if got.Remaining != 12.34 {
		t.Fatalf("stale value should be preserved: %+v", got)
	}
	// 后台刷新会再次请求上游（失败结果也进缓存）。
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatalf("background refresh did not run, calls=%d", calls.Load())
	}
}

func findProvider(snap *Snapshot, key string) Status {
	for _, st := range snap.Providers {
		if st.Key == key {
			return st
		}
	}
	return Status{}
}

func TestVolcengineStatus(t *testing.T) {
	var sawAuth, sawDate atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if strings.HasPrefix(r.Header.Get("Authorization"), "HMAC-SHA256 Credential=AKIDTEST/") {
			sawAuth.Store(true)
		}
		if r.Header.Get("X-Date") != "" && r.Header.Get("X-Content-Sha256") != "" {
			sawDate.Store(true)
		}
		switch r.URL.Query().Get("Action") {
		case "GetCodingPlanUsage":
			writeJSON(t, w, map[string]any{"Result": map[string]any{
				"QuotaUsage": []any{map[string]any{
					"Level": "session", "Percent": 80, "Cap": 100,
					"ResetTimestamp": int64(1_767_225_600_000), "Status": "active",
				}},
			}})
		case "GetAgentPlanAFPUsage":
			writeJSON(t, w, map[string]any{"Result": map[string]any{}})
		case "QueryBalanceAcct":
			writeJSON(t, w, map[string]any{"Result": map[string]any{
				"AvailableBalance": 12.5, "CashBalance": 10, "CreditLimit": 2.5,
			}})
		default:
			t.Errorf("unexpected action %q", r.URL.Query().Get("Action"))
		}
	}))
	defer srv.Close()

	s, _ := onlyService(t, "volcengine", &config.UpstreamProvider{
		BaseURL: srv.URL,
		Extra:   map[string]string{"accessKeyId": "AKIDTEST", "accessKeySecret": "SECRET"},
	})
	st, err := s.Status(context.Background(), "volcengine")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK {
		t.Fatalf("status = %+v", st)
	}
	if !sawAuth.Load() || !sawDate.Load() {
		t.Fatalf("signature headers missing (auth=%v date=%v)", sawAuth.Load(), sawDate.Load())
	}
	if st.Remaining != 12.5 || st.Unit != "CNY" {
		t.Fatalf("balance flatten = %+v", st)
	}
	if !st.Alert {
		t.Fatalf("80%% window should alert: %+v", st.Items)
	}
}

func TestTencentStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-TC-Action") != "DescribeAccountBalance" || r.Header.Get("X-TC-Timestamp") == "" {
			t.Errorf("tc3 headers = %+v", r.Header)
		}
		writeJSON(t, w, map[string]any{"Response": map[string]any{
			"RealBalance": 12345, "CashAccountBalance": 10000, "PresentAccountBalance": 2345,
		}})
	}))
	defer srv.Close()

	s, _ := onlyService(t, "tencent", &config.UpstreamProvider{
		BaseURL: srv.URL,
		Extra:   map[string]string{"accessKeyId": "AKIDTC", "accessKeySecret": "TCSECRET"},
	})
	st, err := s.Status(context.Background(), "tencent")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK || st.Remaining != 123.45 || st.Unit != "CNY" {
		t.Fatalf("status = %+v", st)
	}
}

func TestAliyunStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("Action") != "QueryAccountBalance" || r.URL.Query().Get("Signature") == "" {
			t.Errorf("aliyun query = %s", r.URL.RawQuery)
		}
		writeJSON(t, w, map[string]any{
			"Code": "200", "Success": true,
			"Data": map[string]any{"AvailableAmount": "50.25", "AvailableCashAmount": "50.25"},
		})
	}))
	defer srv.Close()

	s, _ := onlyService(t, "aliyun", &config.UpstreamProvider{
		BaseURL: srv.URL,
		Extra:   map[string]string{"accessKeyId": "AK", "accessKeySecret": "SK"},
	})
	st, err := s.Status(context.Background(), "aliyun")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK || st.Remaining != 50.25 {
		t.Fatalf("status = %+v", st)
	}
}

func TestValidate(t *testing.T) {
	uq := config.UpstreamQuotaConfig{}
	if err := Validate(uq); err != nil {
		t.Fatalf("empty config should validate: %v", err)
	}
	uq.Providers = map[string]*config.UpstreamProvider{"nope": {Enabled: true}}
	if err := Validate(uq); err != nil {
		t.Fatalf("unknown provider should not block save: %v", err)
	}
	uq = config.UpstreamQuotaConfig{Sites: []*config.UpstreamSite{{Key: "", Type: "newapi"}}}
	if err := Validate(uq); err == nil || !strings.Contains(err.Error(), "key") {
		t.Fatalf("site without key err = %v", err)
	}
	uq = config.UpstreamQuotaConfig{Sites: []*config.UpstreamSite{{Key: "s1", Type: "newapi"}}}
	if err := Validate(uq); err != nil {
		t.Fatalf("valid site err = %v", err)
	}
}

func TestXiaomiMiMoPlanDefAndParser(t *testing.T) {
	d := providerDef("xiaomimimo-plan")
	if d == nil || d.Bucket != bucketPlan || d.Credential != "apiKey" {
		t.Fatalf("def = %+v", d)
	}
	j := map[string]any{
		"plan_code": "mimo-pro",
		"quota": map[string]any{
			"total_credits": float64(1000), "used_credits": float64(250), "remaining_credits": float64(750),
		},
		"period": map[string]any{"start_at": "2026-12-01T00:00:00Z", "end_at": "2027-01-01T00:00:00Z"},
	}
	items, plan, err := parseXiaomiMiMoTokenPlan(j)
	if err != nil || len(items) != 1 || plan != "mimo-pro" {
		t.Fatalf("items=%+v plan=%q err=%v", items, plan, err)
	}
	it := items[0]
	if it.Total == nil || *it.Total != 1000 || it.Used == nil || *it.Used != 250 || it.Percent == nil || *it.Percent != 25 {
		t.Fatalf("item = %+v", it)
	}
	if it.ResetsAt == nil || it.ResetsAt.Year() != 2027 {
		t.Fatalf("resetsAt = %v", it.ResetsAt)
	}
}
