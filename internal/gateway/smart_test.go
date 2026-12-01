package gateway

import "testing"

func TestScoreSignalsOrdersLatencyAndErrors(t *testing.T) {
	in := []RouteSignal{
		{Suffix: "slow", Success: 10, Failure: 0, LatencyMs: 900},
		{Suffix: "fast", Success: 10, Failure: 0, LatencyMs: 120},
		{Suffix: "flaky", Success: 5, Failure: 5, LatencyMs: 100},
		{Suffix: "cold", Success: 0, Failure: 0, LatencyMs: 0},
	}
	scores, scored := scoreSignals(in, smartScoringConfig{WeightLatency: 1, WeightErrors: 300})
	if len(scored) != 3 {
		t.Fatalf("scored=%d, want 3 (cold skipped)", len(scored))
	}
	if scored[0].Suffix != "fast" {
		t.Fatalf("first=%s, want fast", scored[0].Suffix)
	}
	if _, ok := scores["cold"]; ok {
		t.Fatalf("cold profile must not be scored")
	}
	if scored[len(scored)-1].Suffix != "flaky" {
		t.Fatalf("last=%s, want flaky", scored[len(scored)-1].Suffix)
	}
}

func TestCollectScoresResetsWindow(t *testing.T) {
	g := &Gateway{health: newRouteHealth(), smart: &smartRouter{}}
	g.health.observe("a", true, 1000)
	g.health.observe("a", false, 2000)
	scored := g.CollectScores(1, 300)
	if len(scored) != 1 || scored[0].Suffix != "a" || scored[0].Success != 1 || scored[0].Failure != 1 {
		t.Fatalf("unexpected scored: %+v", scored)
	}
	scores, updated := g.SmartScores()
	if _, ok := scores["a"]; !ok || updated == 0 {
		t.Fatalf("snapshot missing: %+v %d", scores, updated)
	}
	if sig := g.SmartSignals(); len(sig) != 1 {
		t.Fatalf("window should still list profile keys: %+v", sig)
	}
}
