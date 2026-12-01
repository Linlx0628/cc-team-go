package gateway

import (
	"context"
	"io"
	"net/http"
	"testing"

	"cc-team-go/internal/config"
)

type staticPreferred struct {
	anthropic string
	responses string
	calls     int
}

func (s *staticPreferred) PreferredSuffix(_ context.Context, _ string, protocol config.Protocol) string {
	s.calls++
	if protocol == config.ProtocolResponses {
		return s.responses
	}
	return s.anthropic
}

func TestPreferredProfilePinsRouting(t *testing.T) {
	headUp := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		t.Fatalf("group head must not be used when a preferred profile is pinned")
	})
	prefUp := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","content":[]}`)
	})
	cfg := baseConfig()
	p1 := addProfile(cfg, "head", "head", config.ProtocolAnthropic, headUp.srv.URL, "sk-head")
	p2 := addProfile(cfg, "preferred", "preferred", config.ProtocolAnthropic, prefUp.srv.URL, "sk-pref")
	p1.PointsEligible = true
	p2.PointsEligible = true
	cfg.DefaultProfileGroup = []string{"head", "preferred"}
	cfg.PointBudgets = map[string]*config.PointBudget{"jx-a": {Enabled: true, BudgetPoints: 100000}}
	cfg.PointSettings.AllowSelfSelect = true
	pref := &staticPreferred{anthropic: "preferred"}
	g := newTestGateway(t, cfg, Deps{RateSelector: testRateSelector{points: true}, Preferred: pref})

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
	}
	if prefUp.count() != 1 || headUp.count() != 0 {
		t.Fatalf("preferred upstream=%d head upstream=%d", prefUp.count(), headUp.count())
	}

	// An unusable preference must fail loudly instead of silently using the group.
	pref.anthropic = "deleted-profile"
	res = doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusConflict {
		t.Fatalf("missing preferred status = %d, want 409", res.Code)
	}
	if headUp.count() != 0 {
		t.Fatalf("group head was used after an invalid preferred profile")
	}
}

func TestPreferredProfileHonoursSelfSelectSwitch(t *testing.T) {
	headUp := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg","type":"message","role":"assistant","content":[]}`)
	})
	prefUp := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		t.Fatalf("preferred profile must be ignored when self-select is disabled")
	})
	cfg := baseConfig()
	p1 := addProfile(cfg, "head", "head", config.ProtocolAnthropic, headUp.srv.URL, "sk-head")
	p2 := addProfile(cfg, "preferred", "preferred", config.ProtocolAnthropic, prefUp.srv.URL, "sk-pref")
	p1.PointsEligible = true
	p2.PointsEligible = true
	cfg.DefaultProfileGroup = []string{"head", "preferred"}
	cfg.PointBudgets = map[string]*config.PointBudget{"jx-a": {Enabled: true, BudgetPoints: 100000}}
	pref := &staticPreferred{anthropic: "preferred"}
	g := newTestGateway(t, cfg, Deps{RateSelector: testRateSelector{points: true}, Preferred: pref})

	res := doJSON(t, g.Handler(), "POST", "/v1/messages", jsonBody(map[string]any{"model": "m", "messages": []any{}}), authHeaders("jx-a"))
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d", res.Code)
	}
	if headUp.count() != 1 || prefUp.count() != 0 {
		t.Fatalf("head=%d preferred=%d", headUp.count(), prefUp.count())
	}
}
