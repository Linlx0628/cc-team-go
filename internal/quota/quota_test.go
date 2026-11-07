package quota

import (
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

func at(hh, mm int) time.Time {
	return time.Date(2026, 11, 7, hh, mm, 0, 0, biztime.Location)
}

func TestIsPeak(t *testing.T) {
	hours := []config.PeakHour{{Start: "14:00", End: "18:00"}}
	cases := []struct {
		hh, mm int
		want   bool
	}{
		{13, 59, false}, {14, 0, true}, {17, 59, true}, {18, 0, false},
	}
	for _, c := range cases {
		if got := IsPeak(hours, at(c.hh, c.mm)); got != c.want {
			t.Fatalf("%02d:%02d = %v, want %v", c.hh, c.mm, got, c.want)
		}
	}
}

func TestIsPeakCrossMidnight(t *testing.T) {
	hours := []config.PeakHour{{Start: "22:00", End: "02:00"}}
	cases := []struct {
		hh, mm int
		want   bool
	}{{23, 0, true}, {0, 30, true}, {1, 59, true}, {2, 0, false}, {12, 0, false}}
	for _, c := range cases {
		if got := IsPeak(hours, at(c.hh, c.mm)); got != c.want {
			t.Fatalf("%02d:%02d = %v, want %v", c.hh, c.mm, got, c.want)
		}
	}
}

func TestRatePrecedence(t *testing.T) {
	p := &config.Profile{
		PeakHours:        []config.PeakHour{{Start: "14:00", End: "18:00"}},
		PeakQuotaRate:    2,
		OffPeakQuotaRate: 0.5,
		ModelQuotaRates: map[string]config.ModelRate{
			"glm-5.3": {Peak: 1.5, OffPeak: 0.25},
		},
	}
	if r, peak := Rate(p, "glm-5.3", at(15, 0), nil); !peak || r != 1.5 {
		t.Fatalf("model peak = %v,%v", r, peak)
	}
	if r, _ := Rate(p, "glm-5.3", at(10, 0), nil); r != 0.25 {
		t.Fatalf("model offpeak = %v", r)
	}
	if r, _ := Rate(p, "other", at(15, 0), nil); r != 2 {
		t.Fatalf("global peak = %v", r)
	}
	if r, _ := Rate(p, "other", at(10, 0), nil); r != 0.5 {
		t.Fatalf("global offpeak = %v", r)
	}
	manual := 0.75
	if r, _ := Rate(p, "glm-5.3", at(15, 0), &manual); r != 0.75 {
		t.Fatalf("manual = %v", r)
	}
	if Clamp(12.345) != 10 || Clamp(0.3333) != 0.33 {
		t.Fatalf("clamp = %v %v", Clamp(12.345), Clamp(0.3333))
	}
}

func TestComputeAnthropic(t *testing.T) {
	u := Usage{Protocol: config.ProtocolAnthropic, InputTokens: 1000, OutputTokens: 500, CacheCreation: 200, CacheRead: 300}
	r := Compute(u, 2, 0)
	if r.CacheInInput != 0 || r.StoreInput != 1000 || r.BillableInput != 1000 {
		t.Fatalf("result = %+v", r)
	}
	if r.Weighted != 3000 {
		t.Fatalf("weighted = %d", r.Weighted)
	}
}

func TestComputeResponsesCache(t *testing.T) {
	u := Usage{Protocol: config.ProtocolResponses, InputTokens: 1000, OutputTokens: 500, CacheRead: 400}
	// Cache read fully discounted at rate 0.
	if r := Compute(u, 1, 0); r.CacheInInput != 400 || r.StoreInput != 600 || r.Weighted != 1100 {
		t.Fatalf("discounted = %+v", r)
	}
	// Cache read counted at 0.5x.
	if r := Compute(u, 1, 0.5); r.BillableInput != 600+200 || r.Weighted != 1300 {
		t.Fatalf("half = %+v", r)
	}
	// Cache read larger than input is not deducted.
	u.CacheRead = 5000
	if r := Compute(u, 1, 0); r.CacheInInput != 0 || r.StoreInput != 1000 {
		t.Fatalf("overflow cache = %+v", r)
	}
	// Weighted rounds half up.
	if r := Compute(Usage{InputTokens: 3, OutputTokens: 0}, 1.005, 0); r.Weighted != 3 {
		t.Fatalf("rounding = %d", r.Weighted)
	}
}

func TestLimitHelpers(t *testing.T) {
	if Used(1000, 300) != 700 || Used(100, 300) != 0 {
		t.Fatal("used")
	}
	if Remaining(1000, 700) != 300 || Remaining(1000, 2000) != 0 || Remaining(0, 10) != -1 {
		t.Fatal("remaining")
	}
	if !Exceeded(1000, 1000) || Exceeded(1000, 999) || Exceeded(0, 99999) {
		t.Fatal("exceeded")
	}
}
