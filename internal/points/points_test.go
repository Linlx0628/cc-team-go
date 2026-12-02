package points

import (
	"testing"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

func at(hh, mm int) time.Time {
	return time.Date(2026, 11, 7, hh, mm, 0, 0, biztime.Location)
}

func TestRatePrecedence(t *testing.T) {
	p := &config.Profile{
		PeakHours:        []config.PeakHour{{Start: "14:00", End: "18:00"}},
		PointPeakRate:    2,
		PointOffPeakRate: 0.5,
		PointModelRates: map[string]config.ModelRate{
			"glm-5.3": {Peak: 1.5, OffPeak: 0.25},
		},
	}
	if r, peak := Rate(p, "glm-5.3", at(15, 0), nil); !peak || r != 1.5 {
		t.Fatalf("model peak = %v,%v", r, peak)
	}
	if r, _ := Rate(p, "other", at(15, 0), nil); r != 2 {
		t.Fatalf("global peak = %v", r)
	}
	manual := 0.5
	if r, _ := Rate(p, "other", at(15, 0), &manual); r != 0.5 {
		t.Fatalf("manual = %v", r)
	}
}

func TestFactors(t *testing.T) {
	if f := Factors(2, 3); f != 6 {
		t.Fatalf("factors = %v", f)
	}
	if f := Factors(0.01, 1); f != 0.1 {
		t.Fatalf("min clamp = %v", f)
	}
	if f := Factors(50, 50); f != 100 {
		t.Fatalf("cap = %v", f)
	}
	if f := Factors(0, 0); f != 1 {
		t.Fatalf("default = %v", f)
	}
}

func TestComputeAnthropic(t *testing.T) {
	u := Usage{Protocol: config.ProtocolAnthropic, InputTokens: 1000, OutputTokens: 500, CacheCreation: 200, CacheRead: 300}
	r := Compute(u, 2, 1, config.Default().PointSettings)
	// billable = 1000 + 300*0.1 + 200*0.01 = 1032; billing = (1032+500)*2 = 3064
	if r.BillingWeighted != 3064 {
		t.Fatalf("billing = %d (billable %v, cacheRead %d)", r.BillingWeighted, r.PointBillable, r.PointCacheRead)
	}
	if r.CacheInInput != 0 || r.StoreInput != 1000 {
		t.Fatalf("cache-in-input = %d store=%d", r.CacheInInput, r.StoreInput)
	}
}

func TestComputeResponses(t *testing.T) {
	u := Usage{Protocol: config.ProtocolResponses, InputTokens: 1000, OutputTokens: 500, CacheRead: 400}
	r := Compute(u, 1, 1, config.Default().PointSettings)
	// store=600, pointCacheRead=400, billable=600+40=640, billing=(640+500)=1140
	if r.CacheInInput != 400 || r.StoreInput != 600 || r.BillingWeighted != 1140 {
		t.Fatalf("result = %+v", r)
	}
}

func TestBudgetHelpers(t *testing.T) {
	if !Precheck(999, 1000) || Precheck(1000, 1000) || !Precheck(5, 0) {
		t.Fatal("precheck")
	}
	if Remaining(200, 1000) != 800 || Remaining(2000, 1000) != 0 || Remaining(1, 0) != -1 {
		t.Fatal("remaining")
	}
	if FromBilling(20000) != 2 || ToBilling(3) != 30000 {
		t.Fatal("unit conversion")
	}
	if Unit != 10000 || MaxBudget != 10_000_000 {
		t.Fatal("constants")
	}
}

func TestPeriodBounds(t *testing.T) {
	at := time.Date(2026, 11, 7, 12, 0, 0, 0, biztime.Location)
	start, end := PeriodBounds("day", at)
	if biztime.Date(start) != "2026-11-07" || end.Sub(start) != 24*time.Hour {
		t.Fatalf("day = %v %v", start, end)
	}
	start, end = PeriodBounds("week", at)
	if biztime.Date(start) != "2026-11-02" || end.Sub(start) != 7*24*time.Hour {
		t.Fatalf("week = %v %v", start, end)
	}
	start, end = PeriodBounds("month", at)
	if biztime.Date(start) != "2026-11-01" || biztime.Date(end) != "2026-12-01" {
		t.Fatalf("month = %v %v", start, end)
	}
}

func TestPeakOffPeak(t *testing.T) {
	p := &config.Profile{
		PointPeakRate:    1,
		PointOffPeakRate: 0.5,
		PointModelRates: map[string]config.ModelRate{
			"glm-5.3": {Peak: 1.2, OffPeak: 0.3},
			"free":    {},
		},
	}
	if peak, off := PeakOffPeak(p, "glm-5.3"); peak != 1.2 || off != 0.3 {
		t.Fatalf("model override = %v/%v", peak, off)
	}
	if peak, off := PeakOffPeak(p, "other"); peak != 1 || off != 0.5 {
		t.Fatalf("profile default = %v/%v", peak, off)
	}
	if peak, off := PeakOffPeak(p, "free"); peak != 1 || off != 1 {
		t.Fatalf("explicit zero override = %v/%v", peak, off)
	}
}
