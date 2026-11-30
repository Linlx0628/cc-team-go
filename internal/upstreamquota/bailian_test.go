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

// bailianMockServer 模拟百炼控制台 cli/api.json 与 ModelStudio 的令牌签发接口。
type bailianMock struct {
	mintCount int32
	usage     map[string]any
	coding    map[string]any
	failCode  string
}

func (m *bailianMock) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/modelstudio/cli/generateAccessToken") {
			atomic.AddInt32(&m.mintCount, 1)
			_, _ = w.Write([]byte(`{"cliAccessToken":"tok-mint"}`))
			return
		}
		if m.failCode != "" {
			_, _ = w.Write([]byte(`{"data":{"success":false,"errorCode":"` + m.failCode + `","errorMsg":"denied"}}`))
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok-console" && got != "Bearer tok-mint" {
			t.Errorf("unexpected Authorization %q", got)
		}
		api := r.URL.Query().Get("api")
		var inner map[string]any
		switch {
		case strings.Contains(api, "personal/api/v2/usage"):
			inner = m.usage
		case strings.Contains(api, "personal/api/v2/subscription"):
			inner = m.coding
		default:
			inner = m.coding
		}
		out := map[string]any{"data": map[string]any{"success": true, "DataV2": map[string]any{"data": map[string]any{"data": inner}}}}
		raw, _ := json.Marshal(out)
		_, _ = w.Write(raw)
	}
}

func startBailianMock(t *testing.T, m *bailianMock) (*httptest.Server, func()) {
	t.Helper()
	srv := httptest.NewServer(m.handler(t))
	bailianGatewayOverride = srv.URL
	return srv, func() {
		bailianGatewayOverride = ""
		forgetBailianToken()
		srv.Close()
	}
}

func bailianTestEnv(t *testing.T) *queryEnv {
	t.Helper()
	c := config.Default()
	return &queryEnv{cfg: c, uq: &c.UpstreamQuota, timeoutMS: 2000, now: time.Now()}
}

func TestAliyunTokenPlanPersonalUsage(t *testing.T) {
	reset := time.Now().Add(5 * 24 * time.Hour).UnixMilli()
	m := &bailianMock{
		usage:  map[string]any{"per1MonthPercentage": 0.42, "per1MonthResetTime": reset},
		coding: map[string]any{"specCode": "bailian_pro_1", "remainingDays": 17, "startTime": 1, "endTime": 2},
	}
	srv, stop := startBailianMock(t, m)
	defer stop()
	s := New(Deps{Config: func() *config.Config { c := config.Default(); return c }, HTTPClient: srv.Client()})
	d := defByID["aliyun-tokenplan"]
	cred := &credential{Kind: "accessKey", Extra: map[string]string{"consoleToken": "tok-console"}}
	res, err := runAliyunTokenPlan(context.Background(), s, d, nil, cred, bailianTestEnv(t))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(res.Items) != 1 {
		t.Fatalf("items=%d", len(res.Items))
	}
	it := res.Items[0]
	if it.Label != "套餐月额度" || it.Kind != "quota" || !it.Plan {
		t.Fatalf("unexpected item %+v", it)
	}
	if it.Percent == nil || *it.Percent != 42 {
		t.Fatalf("percent=%v want 42", it.Percent)
	}
	if !strings.Contains(strings.Join(res.Warnings, " "), "订阅") {
		t.Fatalf("warnings=%v", res.Warnings)
	}
}

func TestAliyunBailianPlanWindows(t *testing.T) {
	info := map[string]any{
		"instanceName": "Coding Plan 个人版",
		"codingPlanQuotaInfo": map[string]any{
			"per5HourTotalQuota": 100, "per5HourUsedQuota": 25, "per5HourQuotaNextRefreshTime": time.Now().UnixMilli(),
			"perWeekTotalQuota": 1000, "perWeekUsedQuota": 400, "perWeekQuotaNextRefreshTime": time.Now().Add(48 * time.Hour).UnixMilli(),
			"perBillMonthTotalQuota": 5000, "perBillMonthUsedQuota": 500, "perBillMonthQuotaNextRefreshTime": time.Now().Add(10 * 24 * time.Hour).UnixMilli(),
		},
	}
	m := &bailianMock{coding: map[string]any{"codingPlanInstanceInfos": []any{info}}}
	srv, stop := startBailianMock(t, m)
	defer stop()
	s := New(Deps{Config: func() *config.Config { c := config.Default(); return c }, HTTPClient: srv.Client()})
	d := defByID["aliyun-bailian-plan"]
	cred := &credential{Kind: "accessKey", Extra: map[string]string{"consoleToken": "tok-console"}}
	res, err := runAliyunBailianPlan(context.Background(), s, d, nil, cred, bailianTestEnv(t))
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(res.Items) != 3 {
		t.Fatalf("items=%d want 3: %+v", len(res.Items), res.Items)
	}
	byLabel := map[string]Item{}
	for _, it := range res.Items {
		byLabel[it.Label] = it
	}
	if got := byLabel["5 小时窗口"]; got.Percent == nil || *got.Percent != 25 || got.ResetsAt != nil {
		t.Fatalf("5h item %+v", got)
	}
	if got := byLabel["每周窗口"]; got.Percent == nil || *got.Percent != 40 || got.ResetsAt == nil {
		t.Fatalf("week item %+v", got)
	}
	if got := byLabel["计费月窗口"]; got.Percent == nil || *got.Percent != 10 {
		t.Fatalf("month item %+v", got)
	}
}

func TestAliyunTokenPlanMintsTokenFromAccessKey(t *testing.T) {
	t.Setenv("BAILIAN_CONFIG_DIR", t.TempDir())
	m := &bailianMock{
		usage:  map[string]any{"per1MonthPercentage": 0.1, "per1MonthResetTime": time.Now().Add(time.Hour).UnixMilli()},
		coding: map[string]any{},
	}
	srv, stop := startBailianMock(t, m)
	defer stop()
	c := config.Default()
	s := New(Deps{Config: func() *config.Config { return c }, HTTPClient: srv.Client()})
	d := defByID["aliyun-tokenplan"]
	cred := &credential{Kind: "accessKey", Key: "ak-test", Secret: "sk-test", Extra: map[string]string{}}
	env := bailianTestEnv(t)
	for i := 0; i < 2; i++ {
		res, err := runAliyunTokenPlan(context.Background(), s, d, nil, cred, env)
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if i == 0 && !strings.Contains(strings.Join(res.Warnings, " "), "自动换取") {
			t.Fatalf("first call should mention minting, warnings=%v", res.Warnings)
		}
		if i == 1 && strings.Contains(strings.Join(res.Warnings, " "), "自动换取") {
			t.Fatalf("second call should use token cache, warnings=%v", res.Warnings)
		}
	}
	if got := atomic.LoadInt32(&m.mintCount); got != 1 {
		t.Fatalf("mintCount=%d want 1 (token cache)", got)
	}
}

func TestAliyunTokenPlanNotLoginedMessage(t *testing.T) {
	m := &bailianMock{failCode: "NotLogined"}
	srv, stop := startBailianMock(t, m)
	defer stop()
	s := New(Deps{Config: func() *config.Config { c := config.Default(); return c }, HTTPClient: srv.Client()})
	d := defByID["aliyun-tokenplan"]
	cred := &credential{Kind: "accessKey", Extra: map[string]string{"consoleToken": "tok-console"}}
	_, err := runAliyunTokenPlan(context.Background(), s, d, nil, cred, bailianTestEnv(t))
	if err == nil || !strings.Contains(err.Error(), "NotLogined") {
		t.Fatalf("err=%v", err)
	}
}
