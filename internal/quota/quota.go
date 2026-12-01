// Package quota implements the legacy quota rules: peak/off-peak multipliers,
// per-model multipliers, cache-read discounting and weighted token accounting.
//
// The multiplier used for a request is frozen at completion time (the same
// instant the usage row is written), never recomputed on reads.
package quota

import (
	"math"
	"strings"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
)

// Usage is the per-request token breakdown reported by either protocol.
type Usage struct {
	Protocol      config.Protocol
	InputTokens   int64
	OutputTokens  int64
	CacheCreation int64 // cache_creation_input_tokens
	CacheRead     int64 // cache_read_input_tokens / cached_tokens
}

// Result is the frozen accounting result written to the usage tables.
type Result struct {
	StoreInput    int64 // input tokens actually stored/counted at full price
	CacheInInput  int64 // cached input tokens deducted (responses only)
	BillableInput int64 // store input after cache-read discounting
	Weighted      int64 // billable input + output, times rate
	Rate          float64
}

// IsPeak reports whether at falls in any configured peak window (Beijing time).
// Windows are [start,end) and support crossing midnight (start>end).
func IsPeak(hours []config.PeakHour, at time.Time) bool {
	if len(hours) == 0 {
		return false
	}
	minute := biztime.MinutesOfDay(at)
	for _, w := range hours {
		start, ok1 := biztime.ParseHHMM(w.Start)
		end, ok2 := biztime.ParseHHMM(w.End)
		if !ok1 || !ok2 {
			continue
		}
		if start == end {
			continue
		}
		if start < end {
			if minute >= start && minute < end {
				return true
			}
			continue
		}
		// Crosses midnight: [start, 1440) U [0, end).
		if minute >= start || minute < end {
			return true
		}
	}
	return false
}

// Rate resolves the quota multiplier frozen at request completion.
// Precedence: manual override > per-model peak/off-peak > global peak/off-peak.
func Rate(p *config.Profile, model string, at time.Time, manual *float64) (rate float64, peak bool) {
	if manual != nil {
		return Clamp(*manual), IsPeak(p.PeakHours, at)
	}
	peak = IsPeak(p.PeakHours, at)
	rate = 1
	if mr, ok := lookupModelRate(p.ModelQuotaRates, model); ok {
		// The old server treated any per-model entry as authoritative, including
		// an explicit 0 (free). Missing fields normalize to 0 there as well.
		if peak {
			rate = mr.Peak
		} else {
			rate = mr.OffPeak
		}
	} else if peak && p.PeakQuotaRate > 0 {
		rate = p.PeakQuotaRate
	} else if !peak && p.OffPeakQuotaRate > 0 {
		rate = p.OffPeakQuotaRate
	}
	return Clamp(rate), peak
}

// lookupModelRate mirrors the legacy tolerance: exact match first, then a
// case-insensitive sweep, so "GLM-5.3" still applies to an upstream "glm-5.3".
func lookupModelRate(rates map[string]config.ModelRate, model string) (config.ModelRate, bool) {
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

// Clamp constrains a multiplier to [0,10] with two decimal places, matching the
// legacy validation.
func Clamp(rate float64) float64 {
	if rate < 0 {
		rate = 0
	}
	if rate > 10 {
		rate = 10
	}
	return math.Round(rate*100) / 100
}

// Compute applies the legacy accounting formula:
//
//	cache_in_input = responses && 0<cache_read<=input ? cache_read : 0
//	store_input    = input - cache_in_input
//	billable_input = store_input + round(cache_in_input * cacheReadRate)
//	weighted       = round((billable_input + output) * rate)
func Compute(u Usage, rate, cacheReadRate float64) Result {
	input := u.InputTokens
	if input < 0 {
		input = 0
	}
	output := u.OutputTokens
	if output < 0 {
		output = 0
	}
	cacheInInput := int64(0)
	if u.Protocol == config.ProtocolResponses && u.CacheRead > 0 && u.CacheRead <= input {
		cacheInInput = u.CacheRead
	}
	storeInput := input - cacheInInput
	billable := storeInput + int64(math.Round(float64(cacheInInput)*cacheReadRate))
	weighted := int64(math.Round(float64(billable+output) * rate))
	if weighted < 0 {
		weighted = 0
	}
	return Result{
		StoreInput:    storeInput,
		CacheInInput:  cacheInInput,
		BillableInput: billable,
		Weighted:      weighted,
		Rate:          rate,
	}
}

// Used returns max(0, sum - resetBaseline).
func Used(sum, resetBaseline int64) int64 {
	used := sum - resetBaseline
	if used < 0 {
		return 0
	}
	return used
}

// Remaining returns limit-used, clamped at zero. A non-positive limit means
// unlimited and is reported as -1.
func Remaining(limit, used int64) int64 {
	if limit <= 0 {
		return -1
	}
	left := limit - used
	if left < 0 {
		return 0
	}
	return left
}

// Exceeded reports whether used >= limit for a finite limit.
func Exceeded(limit, used int64) bool {
	return limit > 0 && used >= limit
}
