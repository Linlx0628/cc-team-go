package production

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"cc-team-go/internal/config"
)

// ModelCost is one model's share of a member's equivalent cost.
type ModelCost struct {
	Model         string  `json:"model"`
	Input         int64   `json:"input"`
	Output        int64   `json:"output"`
	CacheCreation int64   `json:"cacheCreation"`
	CacheRead     int64   `json:"cacheRead"`
	Cost          float64 `json:"cost"`
	CacheCost     float64 `json:"cacheCost"`
	Priced        bool    `json:"priced"`
}

// CostRow is one member's equivalent cost (USD, reference prices).
type CostRow struct {
	UserKey       string      `json:"user_key"`
	UserName      string      `json:"user_name"`
	Profile       string      `json:"profile"`
	ModelCost     float64     `json:"model_cost"`
	CacheCost     float64     `json:"cache_cost"`
	TotalCost     float64     `json:"total_cost"`
	CacheCreation int64       `json:"cache_creation"`
	CacheRead     int64       `json:"cache_read"`
	Models        []ModelCost `json:"models"`
}

// CostsResult is the /api/production/costs payload.
type CostsResult struct {
	From     string    `json:"from"`
	To       string    `json:"to"`
	Rows     []CostRow `json:"rows"`
	Unpriced []string  `json:"unpriced"`
}

// HealthRow is one member's context-health ratio.
type HealthRow struct {
	UserKey     string  `json:"user_key"`
	UserName    string  `json:"user_name"`
	CacheRead   int64   `json:"cache_read"`
	InputTokens int64   `json:"input_tokens"`
	Ratio       float64 `json:"ratio"`
	Advice      string  `json:"advice"`
}

type costKey struct{ profile, user, model string }

type hourlyCost struct {
	in, out, cc, cr int64
	cost, cache     float64
}

// peakHoursBySuffix maps a profile suffix to its peak-hour windows.
func (s *Service) peakHoursBySuffix() (map[string][]config.PeakHour, bool) {
	out := map[string][]config.PeakHour{}
	if s.cfg == nil {
		return out, false
	}
	cfg := s.cfg.Current()
	for name, profile := range cfg.Profiles {
		if profile == nil || len(profile.PeakHours) == 0 {
			continue
		}
		suffix := profile.Suffix
		if suffix == "" {
			suffix = name
		}
		out[suffix] = profile.PeakHours
	}
	return out, len(out) > 0
}

// Costs estimates equivalent model costs for the range.
func (s *Service) Costs(ctx context.Context, from, to string) (CostsResult, error) {
	settings, err := s.Settings(ctx)
	if err != nil {
		return CostsResult{}, err
	}
	peaks, anyPeak := s.peakHoursBySuffix()
	out := CostsResult{From: from, To: to, Rows: []CostRow{}, Unpriced: []string{}}
	unpriced := map[string]bool{}

	// Hourly peak/base split (only when at least one profile has peak hours).
	hourly := map[costKey]*hourlyCost{}
	if anyPeak {
		q := `SELECT profile, user_key, model, hour, SUM(input_tokens), SUM(output_tokens), SUM(cache_creation), SUM(cache_read)
			FROM usage_hourly_model WHERE date >= ? AND date <= ? GROUP BY profile, user_key, model, hour`
		rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
		if err != nil {
			return out, fmt.Errorf("production: costs hourly: %w", err)
		}
		for rs.Next() {
			var profile, user, model, hour string
			var in, outT, cc, cr int64
			if err := rs.Scan(&profile, &user, &model, &hour, &in, &outT, &cc, &cr); err != nil {
				rs.Close()
				return out, fmt.Errorf("production: costs hourly scan: %w", err)
			}
			key := costKey{profile, user, model}
			agg := hourly[key]
			if agg == nil {
				agg = &hourlyCost{}
				hourly[key] = agg
			}
			agg.in += in
			agg.out += outT
			agg.cc += cc
			agg.cr += cr
			rate, priced := lookupRate(settings.CostRates, model)
			if !priced {
				unpriced[model] = true
				continue
			}
			r := rateForHour(rate, hour, peaks[profile])
			agg.cost += float64(in)*r.Input/1e6 + float64(outT)*r.Output/1e6
			agg.cache += float64(cc)*r.CacheWrite/1e6 + float64(cr)*r.CacheRead/1e6
		}
		rs.Close()
	}

	// Daily totals; peak profiles only price the gap the hourly table misses.
	type dailyRowData struct {
		key             costKey
		in, out, cc, cr int64
	}
	var daily []dailyRowData
	q := `SELECT profile, user_key, model, SUM(input_tokens), SUM(output_tokens), SUM(cache_creation), SUM(cache_read)
		FROM usage_daily_model WHERE date >= ? AND date <= ? GROUP BY profile, user_key, model`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return out, fmt.Errorf("production: costs daily: %w", err)
	}
	for rs.Next() {
		var profile, user, model string
		var in, outT, cc, cr int64
		if err := rs.Scan(&profile, &user, &model, &in, &outT, &cc, &cr); err != nil {
			rs.Close()
			return out, fmt.Errorf("production: costs daily scan: %w", err)
		}
		daily = append(daily, dailyRowData{costKey{profile, user, model}, in, outT, cc, cr})
	}
	rs.Close()

	// Blended cache rates for the gap, keyed by (profile,user).
	type blendKey struct{ profile, user string }
	type blend struct {
		gapIn, gapCC, gapCR float64
		cacheWriteSum       float64
	}
	blends := map[blendKey]*blend{}
	for _, d := range daily {
		if len(peaks[d.key.profile]) == 0 {
			continue
		}
		agg := hourly[d.key]
		gapIn := max64(0, d.in-aggHours(agg, "in"))
		gapCC := max64(0, d.cc-aggHours(agg, "cc"))
		gapCR := max64(0, d.cr-aggHours(agg, "cr"))
		if gapIn == 0 && gapCC == 0 && gapCR == 0 {
			continue
		}
		rate, _ := lookupRate(settings.CostRates, d.key.model)
		b := blends[blendKey{d.key.profile, d.key.user}]
		if b == nil {
			b = &blend{}
			blends[blendKey{d.key.profile, d.key.user}] = b
		}
		b.gapIn += float64(gapIn)
		b.gapCC += float64(gapCC)
		b.gapCR += float64(gapCR)
		b.cacheWriteSum += float64(gapIn) * rate.CacheWrite
	}

	type userAccum struct {
		row    CostRow
		models map[string]*ModelCost
		order  []string
	}
	users := map[string]*userAccum{}
	get := func(key, model string) (*ModelCost, *userAccum) {
		u := users[key]
		if u == nil {
			u = &userAccum{row: CostRow{UserKey: key}, models: map[string]*ModelCost{}}
			users[key] = u
		}
		mc := u.models[model]
		if mc == nil {
			mc = &ModelCost{Model: model}
			u.models[model] = mc
			u.order = append(u.order, model)
		}
		return mc, u
	}

	for _, d := range daily {
		rate, priced := lookupRate(settings.CostRates, d.key.model)
		if !priced {
			unpriced[d.key.model] = true
		}
		mc, ua := get(d.key.user, d.key.model)
		if prof := strings.TrimSpace(d.key.profile); prof != "" {
			if ua.row.Profile == "" {
				ua.row.Profile = prof
			} else if !strings.Contains(ua.row.Profile, prof) {
				ua.row.Profile += " / " + prof
			}
		}
		mc.Input += d.in
		mc.Output += d.out
		mc.CacheCreation += d.cc
		mc.CacheRead += d.cr
		mc.Priced = mc.Priced || priced
		if !priced {
			continue
		}
		agg := hourly[d.key]
		hasPeak := len(peaks[d.key.profile]) > 0
		if !hasPeak {
			mc.Cost += (float64(d.in)*rate.Input + float64(d.out)*rate.Output) / 1e6
			mc.CacheCost += (float64(d.cc)*rate.CacheWrite + float64(d.cr)*rate.CacheRead) / 1e6
			continue
		}
		mc.Cost += aggCost(agg)
		mc.CacheCost += aggCache(agg)
		gapIn := max64(0, d.in-aggHours(agg, "in"))
		gapOut := max64(0, d.out-aggHours(agg, "out"))
		gapCC := max64(0, d.cc-aggHours(agg, "cc"))
		gapCR := max64(0, d.cr-aggHours(agg, "cr"))
		mc.Cost += (float64(gapIn)*rate.Input + float64(gapOut)*rate.Output) / 1e6
		if b := blends[blendKey{d.key.profile, d.key.user}]; b != nil && (b.gapCC > 0 || b.gapCR > 0) {
			bw := b.cacheWriteSum / b.gapIn
			if bw <= 0 {
				bw = rate.CacheWrite
			}
			br := bw / 12.5
			mc.CacheCost += (float64(gapCC)*bw + float64(gapCR)*br) / 1e6
		} else {
			mc.CacheCost += (float64(gapCC)*rate.CacheWrite + float64(gapCR)*rate.CacheRead) / 1e6
		}
	}

	for _, u := range users {
		u.row.ModelCost = 0
		u.row.CacheCost = 0
		for _, model := range u.order {
			mc := u.models[model]
			u.row.ModelCost += mc.Cost
			u.row.CacheCost += mc.CacheCost
			u.row.CacheCreation += mc.CacheCreation
			u.row.CacheRead += mc.CacheRead
			u.row.Models = append(u.row.Models, *mc)
		}
		sort.Slice(u.row.Models, func(i, j int) bool {
			return u.row.Models[i].Cost+u.row.Models[i].CacheCost > u.row.Models[j].Cost+u.row.Models[j].CacheCost
		})
		u.row.TotalCost = round4(u.row.ModelCost + u.row.CacheCost)
		u.row.ModelCost = round4(u.row.ModelCost)
		u.row.CacheCost = round4(u.row.CacheCost)
		out.Rows = append(out.Rows, u.row)
	}
	sort.Slice(out.Rows, func(i, j int) bool { return out.Rows[i].TotalCost > out.Rows[j].TotalCost })
	for model := range unpriced {
		out.Unpriced = append(out.Unpriced, model)
	}
	sort.Strings(out.Unpriced)
	return out, nil
}

// Health returns the per-member context-health ratio for the range.
func (s *Service) Health(ctx context.Context, from, to string) ([]HealthRow, error) {
	q := `SELECT d.user_key, COALESCE(MAX(u.name), ''), SUM(d.cache_read), SUM(d.input_tokens)
		FROM usage_daily d LEFT JOIN users u ON u.profile = d.profile AND u.user_key = d.user_key
		WHERE d.date >= ? AND d.date <= ? GROUP BY d.user_key`
	rs, err := s.db.QueryContext(ctx, s.d.Rebind(q), from, to)
	if err != nil {
		return nil, fmt.Errorf("production: health query: %w", err)
	}
	defer rs.Close()
	rows := []HealthRow{}
	for rs.Next() {
		var row HealthRow
		if err := rs.Scan(&row.UserKey, &row.UserName, &row.CacheRead, &row.InputTokens); err != nil {
			return nil, fmt.Errorf("production: health scan: %w", err)
		}
		denom := row.CacheRead + row.InputTokens
		if denom > 0 {
			row.Ratio = float64(row.CacheRead) / float64(denom)
		}
		switch {
		case row.Ratio >= 0.9:
			row.Advice = "优秀"
		case row.Ratio >= 0.8:
			row.Advice = "良好"
		default:
			row.Advice = "偏低"
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Ratio < rows[j].Ratio })
	return rows, nil
}

// lookupRate resolves a model price by exact match, then longest prefix, then "*".
func lookupRate(rates map[string]Rate, model string) (Rate, bool) {
	if len(rates) == 0 {
		return Rate{}, false
	}
	lower := strings.ToLower(model)
	if r, ok := rates[model]; ok {
		return r, true
	}
	for key, r := range rates {
		if strings.EqualFold(key, model) {
			return r, true
		}
	}
	bestKey := ""
	for key := range rates {
		if key == "*" {
			continue
		}
		if strings.HasPrefix(lower, strings.ToLower(key)) && len(key) > len(bestKey) {
			bestKey = key
		}
	}
	if bestKey != "" {
		return rates[bestKey], true
	}
	if r, ok := rates["*"]; ok {
		return r, true
	}
	return Rate{}, false
}

// rateForHour applies a profile's peak price when the hour is in the peak window.
func rateForHour(rate Rate, hour string, hours []config.PeakHour) Rate {
	if !hourIsPeak(hour, hours) {
		return rate
	}
	if rate.PeakInput != nil {
		rate.Input = *rate.PeakInput
	}
	if rate.PeakOutput != nil {
		rate.Output = *rate.PeakOutput
	}
	if rate.PeakCacheWrite != nil {
		rate.CacheWrite = *rate.PeakCacheWrite
	}
	if rate.PeakCacheRead != nil {
		rate.CacheRead = *rate.PeakCacheRead
	}
	return rate
}

// HourIsPeak reports whether an "HH:MM" hourly key falls in a peak window.
func HourIsPeak(hour string, hours []config.PeakHour) bool { return hourIsPeak(hour, hours) }

// hourIsPeak reports whether an "HH:MM" hourly key falls in a peak window.
func hourIsPeak(hour string, hours []config.PeakHour) bool {
	if len(hours) == 0 {
		return false
	}
	minutes, ok := clockMinutes(hour)
	if !ok {
		return false
	}
	for _, window := range hours {
		start, ok1 := clockMinutes(window.Start)
		end, ok2 := clockMinutes(window.End)
		if !ok1 || !ok2 || start == end {
			continue
		}
		if start < end {
			if minutes >= start && minutes < end {
				return true
			}
		} else if minutes >= start || minutes < end {
			return true
		}
	}
	return false
}

// clockMinutes parses "HH", "HH:MM" or "HH:MM:SS" into minutes of day.
func clockMinutes(value string) (int, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	parts := strings.Split(value, ":")
	hour, err := strconv.Atoi(parts[0])
	if err != nil || hour < 0 || hour > 23 {
		return 0, false
	}
	minute := 0
	if len(parts) > 1 {
		minute, err = strconv.Atoi(parts[1])
		if err != nil || minute < 0 || minute > 59 {
			return 0, false
		}
	}
	return hour*60 + minute, true
}

func aggHours(agg *hourlyCost, field string) int64 {
	if agg == nil {
		return 0
	}
	switch field {
	case "in":
		return agg.in
	case "out":
		return agg.out
	case "cc":
		return agg.cc
	case "cr":
		return agg.cr
	}
	return 0
}

func aggCost(agg *hourlyCost) float64 {
	if agg == nil {
		return 0
	}
	return agg.cost
}

func aggCache(agg *hourlyCost) float64 {
	if agg == nil {
		return 0
	}
	return agg.cache
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func round4(v float64) float64 {
	return float64(int64(v*10000+0.5)) / 10000
}
