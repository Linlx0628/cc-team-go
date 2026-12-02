// Package points implements the points billing system layered on top of usage.
//
// Formula (frozen at completion time):
//
//	pointCacheRead = responses ? cacheInInput : cacheRead
//	pointBillable  = storeInput + pointCacheRead*readFactor + cacheCreation*writeFactor
//	billing        = round((pointBillable + output) * pointRate * factor)
//
// Factor is the product of the member factor and the profile factor, each
// clamped to [0.1,10], with the product capped at 100. One point is 10,000
// billing tokens.
package points

import (
	"math"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

const (
	// Unit is the number of billing-weighted tokens per point.
	Unit int64 = 10000
	// MaxBudget caps a single budget in points (1e7 points).
	MaxBudget int64 = 10_000_000
	// Factor limits.
	MinFactor          = 0.1
	MaxFactor          = 10.0
	MaxCombinedFactor  = 100.0
	DefaultReadFactor  = 0.1
	DefaultWriteFactor = 0.01
)

// Usage is the per-request token breakdown.
type Usage struct {
	Protocol      config.Protocol
	InputTokens   int64
	OutputTokens  int64
	CacheCreation int64
	CacheRead     int64
}

// Result is the frozen points accounting output.
type Result struct {
	PointBillable   float64 // weighted "points input" before rate/factor
	BillingWeighted int64   // billing-weighted tokens stored and compared to budgets
	PointRate       float64
	Factor          float64
	CacheInInput    int64
	StoreInput      int64
	PointCacheRead  int64
}

// Factors returns the effective combined factor for a member/profile pair.
func Factors(userFactor, profileFactor float64) float64 {
	if userFactor <= 0 {
		userFactor = 1
	}
	if profileFactor <= 0 {
		profileFactor = 1
	}
	userFactor = clampFactor(userFactor)
	profileFactor = clampFactor(profileFactor)
	userFactor = math.Round(userFactor*100) / 100
	profileFactor = math.Round(profileFactor*100) / 100
	product := userFactor * profileFactor
	if product > MaxCombinedFactor {
		product = MaxCombinedFactor
	}
	return math.Round(product*10000) / 10000
}

func clampFactor(f float64) float64 {
	if f < MinFactor {
		return MinFactor
	}
	if f > MaxFactor {
		return MaxFactor
	}
	return f
}

// Rate resolves the point multiplier frozen at completion.
// Precedence: manual > per-model > global peak/off-peak, clamped to [0,10].
func Rate(p *config.Profile, model string, at time.Time, manual *float64) (rate float64, peak bool) {
	if manual != nil {
		return clampRate(*manual), peakAt(p, at)
	}
	peak = peakAt(p, at)
	rate = 1
	if mr, ok := lookupPointModelRate(p.PointModelRates, model); ok {
		if peak && mr.Peak > 0 {
			rate = mr.Peak
		} else if !peak && mr.OffPeak > 0 {
			rate = mr.OffPeak
		}
	} else if peak && p.PointPeakRate > 0 {
		rate = p.PointPeakRate
	} else if !peak && p.PointOffPeakRate > 0 {
		rate = p.PointOffPeakRate
	}
	return clampRate(rate), peak
}

// lookupPointModelRate mirrors the legacy tolerance: exact match first, then a
// case-insensitive sweep.
func lookupPointModelRate(rates map[string]config.ModelRate, model string) (config.ModelRate, bool) {
	if rates == nil || model == "" {
		return config.ModelRate{}, false
	}
	if mr, ok := rates[model]; ok {
		return mr, true
	}
	lower := strings.ToLower(model)
	for name, mr := range rates {
		if strings.ToLower(name) == lower {
			return mr, true
		}
	}
	return config.ModelRate{}, false
}

func peakAt(p *config.Profile, at time.Time) bool {
	minute := biztime.MinutesOfDay(at)
	for _, w := range p.PeakHours {
		start, ok1 := biztime.ParseHHMM(w.Start)
		end, ok2 := biztime.ParseHHMM(w.End)
		if !ok1 || !ok2 || start == end {
			continue
		}
		if start < end {
			if minute >= start && minute < end {
				return true
			}
		} else if minute >= start || minute < end {
			return true
		}
	}
	return false
}

func clampRate(rate float64) float64 {
	if rate < 0 {
		rate = 0
	}
	if rate > 10 {
		rate = 10
	}
	return math.Round(rate*100) / 100
}

// Compute applies the points formula.
func Compute(u Usage, pointRate, factor float64, settings config.PointSettings) Result {
	readFactor := settings.CacheReadFactor
	if readFactor <= 0 {
		readFactor = DefaultReadFactor
	}
	writeFactor := settings.CacheWriteFactor
	if writeFactor <= 0 {
		writeFactor = DefaultWriteFactor
	}
	input := max64(u.InputTokens, 0)
	output := max64(u.OutputTokens, 0)
	cacheC := max64(u.CacheCreation, 0)
	cacheR := max64(u.CacheRead, 0)

	cacheInInput := int64(0)
	if u.Protocol == config.ProtocolResponses && cacheR > 0 && cacheR <= input {
		cacheInInput = cacheR
	}
	storeInput := input - cacheInInput
	pointCacheRead := cacheR
	if u.Protocol == config.ProtocolResponses {
		pointCacheRead = cacheInInput
	}
	billable := float64(storeInput) + float64(pointCacheRead)*readFactor + float64(cacheC)*writeFactor
	billing := int64(math.Round((billable + float64(output)) * pointRate * factor))
	if billing < 0 {
		billing = 0
	}
	return Result{
		PointBillable:   billable,
		BillingWeighted: billing,
		PointRate:       pointRate,
		Factor:          factor,
		CacheInInput:    cacheInInput,
		StoreInput:      storeInput,
		PointCacheRead:  pointCacheRead,
	}
}

// Precheck reports whether used is below budget. A non-positive budget means no
// enforcement.
func Precheck(used, budget int64) bool {
	if budget <= 0 {
		return true
	}
	return used < budget
}

// Remaining returns budget-used clamped at zero; -1 means unlimited.
func Remaining(used, budget int64) int64 {
	if budget <= 0 {
		return -1
	}
	left := budget - used
	if left < 0 {
		return 0
	}
	return left
}

// FromBilling converts billing-weighted tokens into points.
func FromBilling(billing int64) float64 { return float64(billing) / float64(Unit) }

// ToBilling converts points into billing-weighted tokens.
func ToBilling(points int64) int64 { return points * Unit }

// PeriodBounds resolves day/week/month bounds in Beijing time.
func PeriodBounds(period string, at time.Time) (time.Time, time.Time) {
	return biztime.PeriodBounds(period, at)
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// PeakOffPeak returns the configured point-rate pair for a model. Model-specific
// entries use their own peak/off-peak values; unset values fall back to the
// profile defaults, mirroring Rate's resolution order.
func PeakOffPeak(p *config.Profile, model string) (peak, off float64) {
	if mr, ok := lookupPointModelRate(p.PointModelRates, model); ok {
		peak, off = 1, 1
		if mr.Peak > 0 {
			peak = mr.Peak
		}
		if mr.OffPeak > 0 {
			off = mr.OffPeak
		}
		return clampRate(peak), clampRate(off)
	}
	if p.PointPeakRate > 0 {
		peak = p.PointPeakRate
	} else {
		peak = 1
	}
	if p.PointOffPeakRate > 0 {
		off = p.PointOffPeakRate
	} else {
		off = 1
	}
	return clampRate(peak), clampRate(off)
}
