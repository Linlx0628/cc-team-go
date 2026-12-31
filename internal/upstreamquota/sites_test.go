package upstreamquota

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cc-team-go/internal/config"
)

// sitesConfig 用「全部平台关掉」的基线配置，只留站点，避免测试触网。
func sitesConfig(t *testing.T, sites ...*config.UpstreamSite) *config.Config {
	t.Helper()
	c := testConfig(t, "", nil)
	c.UpstreamQuota.Sites = sites
	return c
}

func sitesService(t *testing.T, sites ...*config.UpstreamSite) (*Service, *config.Config) {
	t.Helper()
	c := sitesConfig(t, sites...)
	return New(Deps{Config: func() *config.Config { return c }}), c
}

func addProfile(c *config.Config, suffix, name, upstream string, users map[string]string) *config.Profile {
	if c.Profiles == nil {
		c.Profiles = map[string]*config.Profile{}
	}
	p := &config.Profile{Suffix: suffix, Name: name, Upstream: upstream, Users: map[string]*config.ProfileUser{}}
	for member, key := range users {
		p.Users[member] = &config.ProfileUser{Key: key}
	}
	c.Profiles[suffix] = p
	return p
}

func approx(t *testing.T, got float64, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func findStatus(list []Status, key string) *Status {
	for i := range list {
		if list[i].Key == key {
			return &list[i]
		}
	}
	return nil
}

func statusIndex(list []Status, key string) int {
	for i := range list {
		if list[i].Key == key {
			return i
		}
	}
	return -1
}

func TestSub2APISiteFromProfile(t *testing.T) {
	const memberKey = "sk-site-profile-123456"
	var paths []string
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		// 旧版站点：不认 x-api-key 控制台接口，只认 Bearer /v1/usage。
		if r.URL.Path != "/v1/usage" {
			writeJSONStatus(t, w, http.StatusNotFound, map[string]any{"message": "not found"})
			return
		}
		auth = r.Header.Get("Authorization")
		writeJSON(t, w, map[string]any{
			"data": map[string]any{
				"mode": "unrestricted", "status": "active", "isValid": true, "unit": "USD",
				"remaining": 12.5, "used": 7.5, "total": 20,
				"expires_at": "2027-01-02T03:04:05Z",
			},
		})
	}))
	defer srv.Close()

	clock := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	s, c := sitesService(t, &config.UpstreamSite{
		Key: "lemon", Type: "sub2api", Enabled: true,
		ProfileSuffix: "relay", MemberKey: "alice",
	})
	// 地址缺省从方案 upstream 推导：/api/coding/v1 尾巴应被剥掉。
	addProfile(c, "relay", "Lemon 中转", srv.URL+"/api/coding/v1", map[string]string{"alice": memberKey})
	s.SetClock(func() time.Time { return clock })

	st, err := s.Status(context.Background(), "sub2api:lemon")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK || !st.Configured {
		t.Fatalf("status = %+v", st)
	}
	// 先探测控制台接口被 404，再退到旧版 /v1/usage。
	if len(paths) != 2 || paths[0] != "/api/v1/user/profile" || paths[1] != "/v1/usage" {
		t.Fatalf("request paths = %v", paths)
	}
	if auth != "Bearer "+memberKey {
		t.Fatalf("auth = %q", auth)
	}
	if st.Kind != "site" || st.SiteKey != "lemon" || st.Provider != "sub2api" || st.Group != groupGateway {
		t.Fatalf("site fields = %+v", st)
	}
	if st.Label != "Lemon 中转" {
		t.Fatalf("label = %q, want profile name", st.Label)
	}
	if !strings.Contains(st.Source, "Lemon 中转") || !strings.Contains(st.CredLabel, "Lemon 中转") {
		t.Fatalf("credential source = %q / %q", st.Source, st.CredLabel)
	}
	if st.MaskedKey == "" || st.MaskedKey == memberKey {
		t.Fatalf("key not masked: %q", st.MaskedKey)
	}
	approx(t, st.Remaining, 12.5)
	approx(t, st.Total, 20)
	approx(t, st.Used, 7.5)
	if st.Unit != "USD" || st.Currency != "USD" {
		t.Fatalf("unit = %q currency = %q", st.Unit, st.Currency)
	}
	if len(st.Items) != 1 || st.Items[0].Kind != "balance" || st.Items[0].Label != "剩余额度" {
		t.Fatalf("items = %+v", st.Items)
	}
	if st.ResetsAt.IsZero() || !st.ResetsAt.Equal(time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("resetsAt = %v", st.ResetsAt)
	}
}

func TestSub2APISiteQuotaWindowsInlineKey(t *testing.T) {
	const inlineKey = "sk-inline-site-abcdef"
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/usage" {
			writeJSONStatus(t, w, http.StatusUnauthorized, map[string]any{"code": "INVALID_API_KEY"})
			return
		}
		auth = r.Header.Get("Authorization")
		writeJSON(t, w, map[string]any{
			"data": map[string]any{
				"mode": "quota_limited",
				"rate_limits": []any{
					map[string]any{"window": "5h", "limit": 100, "used": 25, "reset_after_seconds": 3600, "status": "active"},
					map[string]any{"window": "1d", "total": 200, "used": 50, "reset_at": "2026-01-02T00:00:00Z", "percent": 0.5},
					map[string]any{"window": "7d", "total": 100, "remaining": 80},
					map[string]any{"window": "weird"},
				},
			},
		})
	}))
	defer srv.Close()

	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, _ := sitesService(t, &config.UpstreamSite{
		Key: "lemon", Type: "sub2api", Label: "柠檬中转", Enabled: true,
		KeySource: "inline", APIKey: inlineKey, BaseURL: srv.URL + "/",
	})
	s.SetClock(func() time.Time { return clock })

	st, err := s.Status(context.Background(), "sub2api:lemon")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK {
		t.Fatalf("status = %+v", st)
	}
	if auth != "Bearer "+inlineKey {
		t.Fatalf("auth = %q", auth)
	}
	if st.Label != "柠檬中转" {
		t.Fatalf("label = %q", st.Label)
	}
	if len(st.Items) != 3 {
		t.Fatalf("items = %d, want 3 (%+v)", len(st.Items), st.Items)
	}
	labels := []string{st.Items[0].Label, st.Items[1].Label, st.Items[2].Label}
	want := []string{"5 小时窗口", "1 天窗口", "7 天窗口"}
	for i := range want {
		if labels[i] != want[i] {
			t.Fatalf("labels = %v, want %v", labels, want)
		}
	}
	approx(t, *st.Items[0].Remaining, 75)
	approx(t, *st.Items[0].Percent, 25)
	if !st.Items[0].ResetsAt.Equal(clock.Add(time.Hour)) {
		t.Fatalf("5h reset = %v", st.Items[0].ResetsAt)
	}
	approx(t, *st.Items[1].Percent, 50)
	if !st.Items[1].ResetsAt.Equal(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("1d reset = %v", st.Items[1].ResetsAt)
	}
	if st.Items[2].Used != nil || st.Items[2].Percent != nil {
		t.Fatalf("7d item = %+v", st.Items[2])
	}
	// 主数字取第一条窗口；25% 超过告警线 20%。
	approx(t, st.Total, 100)
	approx(t, st.Used, 25)
	approx(t, st.Remaining, 75)
	approx(t, st.Percent, 25)
	if st.Plan != "5 小时窗口" || !st.Alert {
		t.Fatalf("plan/alert = %q / %v", st.Plan, st.Alert)
	}
}

// fastaitoken 这类 Sub2API 站点只认控制台接口：
//
//	x-api-key: <key>   GET /api/v1/user/profile
//
// 旧版 Bearer /v1/usage 对它返回 401，所以第一套探测必须成功，且不能再发第二次请求。
func TestSub2APISiteConsoleProfileXApiKey(t *testing.T) {
	const key = "user-8968e2e2c90d790ec17024675ef0dbb4a710d305b363b9dea653b304238c2bf4"
	var paths []string
	var xkey, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		xkey, auth = r.Header.Get("x-api-key"), r.Header.Get("Authorization")
		if r.URL.Path != "/api/v1/user/profile" {
			writeJSONStatus(t, w, http.StatusUnauthorized, map[string]any{"code": "INVALID_API_KEY", "message": "Invalid API key"})
			return
		}
		if xkey != key {
			writeJSONStatus(t, w, http.StatusUnauthorized, map[string]any{"code": "INVALID_API_KEY", "message": "Invalid API key"})
			return
		}
		writeJSON(t, w, map[string]any{
			"code": 0, "message": "success",
			"data": map[string]any{
				"id": 77549, "username": "Jay628", "role": "user",
				"balance":         -0.05596565,
				"total_recharged": 20,
				"concurrency":     5, "rpm_limit": 40, "status": "active",
			},
		})
	}))
	defer srv.Close()

	s, _ := sitesService(t, &config.UpstreamSite{
		Key: "fastai", Type: "sub2api", Label: "FastAI", Enabled: true,
		KeySource: "inline", APIKey: key, BaseURL: srv.URL + "/",
	})

	st, err := s.Status(context.Background(), "sub2api:fastai")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK {
		t.Fatalf("status = %+v", st)
	}
	if len(paths) != 1 || paths[0] != "/api/v1/user/profile" {
		t.Fatalf("request paths = %v, want only the console profile", paths)
	}
	if xkey != key || auth != "" {
		t.Fatalf("x-api-key = %q authorization = %q", xkey, auth)
	}
	approx(t, st.Remaining, -0.05596565)
	approx(t, st.Total, 20)
	approx(t, st.Used, 20.05596565)
	if st.Unit != "USD" {
		t.Fatalf("unit = %q", st.Unit)
	}
	if len(st.Items) != 1 || st.Items[0].Kind != "balance" || st.Items[0].Label != "账户余额" {
		t.Fatalf("items = %+v", st.Items)
	}
	for _, want := range []string{"余额为负", "状态 active", "RPM 40", "并发 5"} {
		if !strings.Contains(st.Items[0].Note, want) {
			t.Fatalf("note %q missing %q", st.Items[0].Note, want)
		}
	}
}

// 两套探测都返回 401：报错要是最后一次的 HTTP 401，而不是吞成「没数据」。
func TestSub2APISiteBothProbesUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSONStatus(t, w, http.StatusUnauthorized, map[string]any{"code": "INVALID_API_KEY", "message": "Invalid API key"})
	}))
	defer srv.Close()

	s, _ := sitesService(t, &config.UpstreamSite{
		Key: "lemon", Type: "sub2api", Enabled: true,
		KeySource: "inline", APIKey: "sk-wrong", BaseURL: srv.URL,
	})

	st, err := s.Status(context.Background(), "sub2api:lemon")
	if err != nil {
		t.Fatal(err)
	}
	if st.OK || !strings.Contains(st.Error, "HTTP 401") || !strings.Contains(st.Error, "INVALID_API_KEY") {
		t.Fatalf("status = %+v, want HTTP 401 INVALID_API_KEY", st)
	}
	if strings.Contains(st.Error, "sk-wrong") {
		t.Fatalf("error leaks key: %q", st.Error)
	}
}

// 第一套探测撞上 5xx 不是「不认」，必须直接报出来，不能再去试旧版路径。
func TestSub2APISiteServerErrorNoFallback(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		writeJSONStatus(t, w, http.StatusBadGateway, map[string]any{"message": "upstream down"})
	}))
	defer srv.Close()

	s, _ := sitesService(t, &config.UpstreamSite{
		Key: "lemon", Type: "sub2api", Enabled: true,
		KeySource: "inline", APIKey: "sk-x", BaseURL: srv.URL,
	})

	st, err := s.Status(context.Background(), "sub2api:lemon")
	if err != nil {
		t.Fatal(err)
	}
	if st.OK || !strings.Contains(st.Error, "HTTP 502") {
		t.Fatalf("status = %+v, want HTTP 502", st)
	}
	if len(paths) != 1 {
		t.Fatalf("request paths = %v, want no fallback after 5xx", paths)
	}
}

func TestSub2APISiteMemberKey(t *testing.T) {
	const bobKey = "sk-bob-member-key"
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/usage" {
			writeJSONStatus(t, w, http.StatusUnauthorized, map[string]any{"code": "INVALID_API_KEY"})
			return
		}
		auth = r.Header.Get("Authorization")
		writeJSON(t, w, map[string]any{"data": map[string]any{"remaining": 3}})
	}))
	defer srv.Close()

	s, c := sitesService(t, &config.UpstreamSite{
		Key: "lemon", Type: "sub2api", Enabled: true,
		KeySource: "member", MemberKey: "bob", BaseURL: srv.URL,
	})
	addProfile(c, "relay", "Lemon 中转", "https://relay.example/v1", map[string]string{
		"alice": "sk-alice", "bob": bobKey,
	})

	st, err := s.Status(context.Background(), "sub2api:lemon")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK || auth != "Bearer "+bobKey {
		t.Fatalf("status=%+v auth=%q", st, auth)
	}
	if st.Remaining != 3 {
		t.Fatalf("remaining = %v", st.Remaining)
	}
}

func TestSub2APISiteMissingData(t *testing.T) {
	const key = "sk-should-not-leak-987654"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/usage" {
			writeJSONStatus(t, w, http.StatusUnauthorized, map[string]any{"code": "INVALID_API_KEY"})
			return
		}
		writeJSON(t, w, map[string]any{"data": map[string]any{"mode": "quota_limited"}})
	}))
	defer srv.Close()

	s, _ := sitesService(t, &config.UpstreamSite{
		Key: "lemon", Type: "sub2api", Enabled: true,
		KeySource: "inline", APIKey: key, BaseURL: srv.URL,
	})
	st, err := s.Status(context.Background(), "sub2api:lemon")
	if err != nil {
		t.Fatal(err)
	}
	if st.OK || !st.Configured {
		t.Fatalf("status = %+v", st)
	}
	if !strings.Contains(st.Error, "既没有余额也没有 rate_limits") {
		t.Fatalf("error = %q", st.Error)
	}
	if strings.Contains(st.Error, key) {
		t.Fatalf("error leaked key: %q", st.Error)
	}
}

func TestNewAPISite(t *testing.T) {
	const token = "sys-token-abcdef123456"
	var auth, userHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			writeJSON(t, w, map[string]any{
				"quota_per_unit": 500000, "display_in_currency": true, "custom_currency_symbol": "$",
			})
		case "/api/user/self":
			auth = r.Header.Get("Authorization")
			userHeader = r.Header.Get("New-Api-User")
			writeJSON(t, w, map[string]any{
				"success": true,
				"data": map[string]any{
					"quota": 1234567, "used_quota": 2345678,
					"display_name": "Alice", "group": "vip", "request_count": 7,
				},
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	s, _ := sitesService(t, &config.UpstreamSite{
		Key: "cola", Type: "newapi", Label: "可乐中转", Enabled: true,
		KeySource: "inline", APIKey: token, BaseURL: srv.URL,
		Extra: map[string]string{"userId": "42"},
	})

	st, err := s.Status(context.Background(), "newapi:cola")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK || !st.Configured {
		t.Fatalf("status = %+v", st)
	}
	if auth != token {
		t.Fatalf("Authorization = %q, want raw token (no Bearer)", auth)
	}
	if userHeader != "42" {
		t.Fatalf("New-Api-User = %q", userHeader)
	}
	if st.Kind != "site" || st.SiteKey != "cola" || st.Provider != "newapi" || st.Label != "可乐中转" {
		t.Fatalf("site fields = %+v", st)
	}
	approx(t, st.Remaining, 1234567.0/500000)
	approx(t, st.Used, 2345678.0/500000)
	approx(t, st.Total, (1234567.0+2345678.0)/500000)
	if st.Unit != "$" || st.Currency != "" {
		t.Fatalf("unit=%q currency=%q", st.Unit, st.Currency)
	}
	if len(st.Items) != 1 || st.Items[0].Kind != "balance" || st.Items[0].Label != "剩余额度" {
		t.Fatalf("items = %+v", st.Items)
	}
	for _, want := range []string{"用户 Alice", "用户组 vip", "1 $ = 500000 单位"} {
		if !strings.Contains(st.Items[0].Note, want) {
			t.Fatalf("note %q missing %q", st.Items[0].Note, want)
		}
	}
}

func TestNewAPISiteStatusFallbackAndExtraPerUnit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/api/user/self":
			writeJSON(t, w, map[string]any{"success": true, "data": map[string]any{"quota": 500000, "used_quota": 0}})
		}
	}))
	defer srv.Close()

	s, _ := sitesService(t, &config.UpstreamSite{
		Key: "cola", Type: "newapi", Enabled: true,
		KeySource: "inline", APIKey: "tok", BaseURL: srv.URL,
		Extra: map[string]string{"quotaPerUnit": "250000"},
	})
	st, err := s.Status(context.Background(), "newapi:cola")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK {
		t.Fatalf("status = %+v", st)
	}
	// /api/status 失败时回退到 extra.quotaPerUnit。
	approx(t, st.Remaining, 2)
	if len(st.Warnings) == 0 || !strings.Contains(st.Warnings[0], "/api/status 读不到") {
		t.Fatalf("warnings = %v", st.Warnings)
	}
}

func TestParseNewApiSelfPerUnitPriority(t *testing.T) {
	self := map[string]any{"success": true, "data": map[string]any{"quota": 500000, "used_quota": 500000}}
	items, err := parseNewApiSelf(self, map[string]any{"quota_per_unit": 500000}, map[string]string{"quotaPerUnit": "1000000"})
	if err != nil {
		t.Fatal(err)
	}
	approx(t, *items[0].Remaining, 1)
	approx(t, *items[0].Used, 1)
	approx(t, *items[0].Total, 2)

	items, err = parseNewApiSelf(self, nil, map[string]string{"quotaPerUnit": "1000000"})
	if err != nil {
		t.Fatal(err)
	}
	approx(t, *items[0].Remaining, 0.5)
}

func TestNewAPISiteErrors(t *testing.T) {
	t.Run("success false", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/status" {
				writeJSON(t, w, map[string]any{"quota_per_unit": 500000})
				return
			}
			writeJSON(t, w, map[string]any{"success": false, "message": "无效的访问令牌"})
		}))
		defer srv.Close()

		s, _ := sitesService(t, &config.UpstreamSite{
			Key: "cola", Type: "newapi", Enabled: true,
			KeySource: "inline", APIKey: "tok", BaseURL: srv.URL,
		})
		st, err := s.Status(context.Background(), "newapi:cola")
		if err != nil {
			t.Fatal(err)
		}
		if st.OK || st.Error != "无效的访问令牌" {
			t.Fatalf("status = %+v", st)
		}
	})

	t.Run("missing quota", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/status" {
				writeJSON(t, w, map[string]any{"quota_per_unit": 500000})
				return
			}
			writeJSON(t, w, map[string]any{"success": true, "data": map[string]any{"id": 1}})
		}))
		defer srv.Close()

		s, _ := sitesService(t, &config.UpstreamSite{
			Key: "cola", Type: "newapi", Enabled: true,
			KeySource: "inline", APIKey: "tok", BaseURL: srv.URL,
		})
		st, err := s.Status(context.Background(), "newapi:cola")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(st.Error, "没有 quota / used_quota") {
			t.Fatalf("error = %q", st.Error)
		}
	})

	t.Run("http 401 with user id hint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/status" {
				writeJSON(t, w, map[string]any{"quota_per_unit": 500000})
				return
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer srv.Close()

		s, _ := sitesService(t, &config.UpstreamSite{
			Key: "cola", Type: "newapi", Enabled: true,
			KeySource: "inline", APIKey: "tok", BaseURL: srv.URL,
		})
		st, err := s.Status(context.Background(), "newapi:cola")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(st.Error, "HTTP 401") || !strings.Contains(st.Error, "没填用户 ID") {
			t.Fatalf("error = %q", st.Error)
		}
	})
}

func TestSitesSnapshotEnabledAndDisabled(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		writeJSON(t, w, map[string]any{"data": map[string]any{"remaining": 9}})
	}))
	defer srv.Close()

	s, _ := sitesService(t,
		&config.UpstreamSite{
			Key: "lemon", Type: "sub2api", Label: "柠檬中转", Enabled: true,
			KeySource: "inline", APIKey: "sk-live", BaseURL: srv.URL,
		},
		&config.UpstreamSite{
			Key: "paused", Type: "sub2api", Label: "停用站点", Enabled: false,
			KeySource: "inline", APIKey: "sk-paused", BaseURL: srv.URL,
		},
	)

	snap, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("requests = %d, want 1 (disabled site must not query)", got)
	}
	if len(snap.Providers) != 22 {
		t.Fatalf("providers = %d, want 22", len(snap.Providers))
	}
	if len(snap.Sites) != 2 {
		t.Fatalf("sites = %d, want 2", len(snap.Sites))
	}
	live := findStatus(snap.Sites, "sub2api:lemon")
	if live == nil || !live.OK || !live.Enabled || live.Label != "柠檬中转" || live.Remaining != 9 {
		t.Fatalf("live site = %+v", live)
	}
	paused := findStatus(snap.Sites, "sub2api:paused")
	if paused == nil || paused.Enabled || paused.OK || paused.Error != "" || len(paused.Items) != 0 {
		t.Fatalf("paused site = %+v", paused)
	}
	// 站点型平台自身不再报「尚未实现」。
	for _, st := range snap.Providers {
		if st.Key == "sub2api" || st.Key == "newapi" {
			if st.Error != "" || !strings.Contains(st.Note, "站点型平台") {
				t.Fatalf("gateway provider placeholder = %+v", st)
			}
		}
	}
	want := Summary{Total: 24, Configured: 1, OK: 1, Unconfigured: 21, AlertPercent: 20}
	if snap.Summary != want {
		t.Fatalf("summary = %+v, want %+v", snap.Summary, want)
	}
}

func TestSitesCatalogGrouping(t *testing.T) {
	c := sitesConfig(t,
		&config.UpstreamSite{Key: "lemon", Type: "sub2api", Label: "柠檬中转", Enabled: true},
		&config.UpstreamSite{Key: "cola", Type: "newapi", Label: "可乐中转", Enabled: false},
	)
	s := New(Deps{Config: func() *config.Config { return c }})

	cat := s.Catalog()
	if len(cat) != 24 {
		t.Fatalf("catalog = %d, want 22 providers + 2 sites", len(cat))
	}
	lemon := findStatus(cat, "sub2api:lemon")
	if lemon == nil || lemon.Kind != "site" || lemon.SiteKey != "lemon" ||
		lemon.Provider != "sub2api" || lemon.Group != groupGateway || !lemon.Enabled {
		t.Fatalf("lemon catalog = %+v", lemon)
	}
	cola := findStatus(cat, "newapi:cola")
	if cola == nil || cola.Kind != "site" || cola.SiteKey != "cola" || cola.Enabled {
		t.Fatalf("cola catalog = %+v", cola)
	}

	// 站点紧跟同类型平台，且都落在「中转站」分组（早于「仅控制台」的 tencent-codingplan）。
	idx := func(key string) int { return statusIndex(cat, key) }
	if !(idx("sub2api") < idx("sub2api:lemon") &&
		idx("sub2api:lemon") < idx("newapi") &&
		idx("newapi") < idx("newapi:cola") &&
		idx("newapi:cola") < idx("tencent-codingplan")) {
		t.Fatalf("catalog order wrong: sub2api=%d lemon=%d newapi=%d cola=%d console=%d",
			idx("sub2api"), idx("sub2api:lemon"), idx("newapi"), idx("newapi:cola"), idx("tencent-codingplan"))
	}
}

func TestValidateSiteTypes(t *testing.T) {
	cases := []struct {
		name string
		site *config.UpstreamSite
		want string
	}{
		{"valid sub2api", &config.UpstreamSite{Key: "a", Type: "sub2api", Enabled: true, KeySource: "profile", ProfileSuffix: "relay"}, ""},
		{"valid newapi", &config.UpstreamSite{Key: "b", Type: "newapi", Enabled: true, KeySource: "inline", APIKey: "tok"}, ""},
		{"unknown type", &config.UpstreamSite{Key: "c", Type: "openai"}, "只支持 sub2api / newapi"},
		{"missing type", &config.UpstreamSite{Key: "d"}, "缺少 type"},
		{"missing key", &config.UpstreamSite{Type: "newapi"}, "站点缺少 key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(config.UpstreamQuotaConfig{Sites: []*config.UpstreamSite{tc.site}})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want contains %q", err, tc.want)
			}
		})
	}
}

func TestSiteBaseFromUpstream(t *testing.T) {
	cases := map[string]string{
		"https://gw.example/v1":                      "https://gw.example",
		"https://gw.example/api/coding":              "https://gw.example",
		"https://gw.example/relay/v1":                "https://gw.example/relay",
		"https://gw.example/anthropic/v1":            "https://gw.example",
		"https://gw.example/step_plan":               "https://gw.example",
		"https://gw.example/relay/api":               "https://gw.example/relay",
		"https://gw.example/sub/v1/chat/completions": "https://gw.example/sub",
		"": "",
	}
	for in, want := range cases {
		if got := siteBaseFromUpstream(in); got != want {
			t.Errorf("siteBaseFromUpstream(%q) = %q, want %q", in, got, want)
		}
	}
}
