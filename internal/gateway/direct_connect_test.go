package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"cc-team-go/internal/config"
)

// pointsSelector is a minimal RateSelector test double: it reports points mode
// for the member key so the allowDirectConnect exemption can be exercised
// without pulling the policy package (which imports gateway, forming a cycle in
// this internal test package).
type pointsSelector struct{ points bool }

func (p pointsSelector) PointsMode(string) bool { return p.points }
func (p pointsSelector) QuotaRate(*config.Profile, string, time.Time) float64 {
	return 1
}
func (p pointsSelector) CacheReadQuotaRate(*config.Profile) float64 { return 0 }
func (p pointsSelector) PointRate(*config.Profile, string, time.Time) float64 {
	return 1
}
func (p pointsSelector) Factor(string, *config.Profile) float64 { return 1 }
func (p pointsSelector) ReadFactor() float64                    { return 0.1 }
func (p pointsSelector) WriteFactor() float64                   { return 0.01 }

// TestAllowDirectConnectPointsMember covers the legacy allowDirectConnect
// exemption of the group-suffix guard (token-monitor commit faa3e00):
//
//   - points-billing member + profile.allowDirectConnect=true  -> direct /<suffix>
//     entry is allowed even though the profile is a failover-group member;
//   - points-billing member + allowDirectConnect=false         -> 403 group_member_restricted;
//   - non-points member (quota pool or plain usage) + allow=true -> still 403.
func TestAllowDirectConnectPointsMember(t *testing.T) {
	upstreamBody := `{"id":"msg_direct","type":"message","role":"assistant","model":"claude-up","content":[{"type":"text","text":"direct"}],"usage":{"input_tokens":10,"output_tokens":2}}`
	build := func(t *testing.T, allowDirect bool, pointsMember bool) (*Gateway, *mockUpstream) {
		t.Helper()
		up := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, upstreamBody)
		})
		cfg := baseConfig()
		cfg.RestrictGroupSuffix = true
		p := addProfile(cfg, "anth1", "anth1", config.ProtocolAnthropic, up.srv.URL, "sk-anth")
		p.PointsEligible = true
		p.AllowDirectConnect = allowDirect
		// A second group member makes anyGroupHasFailover true, which is a
		// precondition of the legacy guard.
		p2 := addProfile(cfg, "anth2", "anth2", config.ProtocolAnthropic, up.srv.URL, "sk-anth-2")
		p2.PointsEligible = true
		cfg.DefaultProfileGroup = []string{"anth1", "anth2"}
		g := newTestGateway(t, cfg, Deps{RateSelector: pointsSelector{points: pointsMember}})
		return g, up
	}

	reqBody := jsonBody(map[string]any{"model": "claude-x", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	req := func(t *testing.T, g *Gateway) *httptest.ResponseRecorder {
		t.Helper()
		return doJSON(t, g.Handler(), "POST", "/anth1/v1/messages", reqBody, authHeaders("jx-a"))
	}

	t.Run("points member with allowDirectConnect is exempted", func(t *testing.T) {
		g, up := build(t, true, true)
		res := req(t, g)
		if res.Code != http.StatusOK {
			t.Fatalf("status = %d body = %s, want 200", res.Code, res.Body.String())
		}
		if res.Body.String() != upstreamBody {
			t.Fatalf("body not verbatim:\n got %s\nwant %s", res.Body.String(), upstreamBody)
		}
		if up.count() != 1 {
			t.Fatalf("upstream calls = %d, want 1", up.count())
		}
	})

	t.Run("points member without allowDirectConnect is still restricted", func(t *testing.T) {
		g, up := build(t, false, true)
		res := req(t, g)
		if res.Code != http.StatusForbidden {
			t.Fatalf("status = %d body = %s, want 403", res.Code, res.Body.String())
		}
		if up.count() != 0 {
			t.Fatalf("upstream calls = %d, want 0", up.count())
		}
	})

	t.Run("quota-pool member with allowDirectConnect is not exempted", func(t *testing.T) {
		g, up := build(t, true, false)
		res := req(t, g)
		if res.Code != http.StatusForbidden {
			t.Fatalf("status = %d body = %s, want 403", res.Code, res.Body.String())
		}
		if up.count() != 0 {
			t.Fatalf("upstream calls = %d, want 0", up.count())
		}
	})
}
