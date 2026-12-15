package upstreamquota

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"cc-team-go/internal/config"
)

func TestSiliconFlowConsoleProxyBase(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		want     string
		migrated bool
	}{
		{"default", "", "https://cloud.siliconflow.cn/walletd-server", false},
		{"old domain", "https://walletd.siliconflow.cn", "https://cloud.siliconflow.cn/walletd-server", true},
		{"old domain trailing slash", "https://walletd.siliconflow.cn/", "https://cloud.siliconflow.cn/walletd-server", true},
		{"new proxy trailing slash", "https://cloud.siliconflow.cn/walletd-server/", "https://cloud.siliconflow.cn/walletd-server", false},
		{"custom", "https://walletd.example.com/", "https://walletd.example.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, migrated := siliconFlowBase(tc.raw)
			if got != tc.want || migrated != tc.migrated {
				t.Fatalf("siliconFlowBase(%q) = (%q, %v), want (%q, %v)", tc.raw, got, migrated, tc.want, tc.migrated)
			}
		})
	}
}

func TestRunSiliconFlowConsoleProxy(t *testing.T) {
	var gotCookie, gotSubject string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotSubject = r.Header.Get("x-subject-id")
		switch r.URL.Path {
		case "/api/v1/subject/profile":
			writeJSON(t, w, map[string]any{
				"data": map[string]any{"financialInfo": map[string]any{"balance": "12.5"}},
			})
		case "/api/v1/subject/wallets":
			writeJSON(t, w, map[string]any{"data": map[string]any{"wallets": []any{}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s, _ := onlyService(t, "siliconflow", &config.UpstreamProvider{
		KeySource: "inline", BaseURL: srv.URL,
		Extra: map[string]string{"sessionToken": "sf-session-test", "subjectId": "subj-test"},
	})
	st, err := s.Status(context.Background(), "siliconflow")
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK {
		t.Fatalf("status = %+v", st)
	}
	if gotCookie != "__SF_auth.session-token=sf-session-test" {
		t.Fatalf("cookie = %q", gotCookie)
	}
	if gotSubject != "subj-test" {
		t.Fatalf("x-subject-id = %q", gotSubject)
	}
	if st.Remaining != 12.5 || st.Unit != "CNY" {
		t.Fatalf("flatten = %+v", st)
	}
}
