package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/points"
	"cc-team-go/internal/quota"
)

// usageCounts is the merged token view of an upstream usage payload. Both
// protocols' field names are accepted in the legacy precedence order.
type usageCounts struct {
	Input         int64
	Output        int64
	CacheCreation int64
	CacheRead     int64
	Model         string
	set           bool
}

func (u usageCounts) hasTokens() bool {
	return u.Input > 0 || u.Output > 0 || u.CacheCreation > 0 || u.CacheRead > 0
}

func toTokenInt(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case int:
		return int64(n), true
	case int64:
		return n, true
	default:
		return 0, false
	}
}

func nestedToken(m map[string]any, object, key string) (int64, bool) {
	raw, ok := m[object]
	if !ok {
		return 0, false
	}
	child, ok := raw.(map[string]any)
	if !ok {
		return 0, false
	}
	return toTokenInt(child[key])
}

// mergeUsage merges one usage object into dst using the legacy precedence:
// input_tokens ?? prompt_tokens, output_tokens ?? completion_tokens,
// total_tokens only when neither input nor output is present, and
// cache_read_input_tokens ?? input_tokens_details.cached_tokens ??
// prompt_tokens_details.cached_tokens.
func mergeUsage(dst *usageCounts, src any) {
	m, ok := src.(map[string]any)
	if !ok || m == nil {
		return
	}
	input, hasInput := toTokenInt(m["input_tokens"])
	if !hasInput {
		input, hasInput = toTokenInt(m["prompt_tokens"])
	}
	output, hasOutput := toTokenInt(m["output_tokens"])
	if !hasOutput {
		output, hasOutput = toTokenInt(m["completion_tokens"])
	}
	if hasInput {
		dst.Input = input
		dst.set = true
	}
	if hasOutput {
		dst.Output = output
		dst.set = true
	}
	if !hasInput && !hasOutput {
		if total, ok := toTokenInt(m["total_tokens"]); ok {
			dst.Output = total
			dst.set = true
		}
	}
	if cc, ok := toTokenInt(m["cache_creation_input_tokens"]); ok {
		dst.CacheCreation = cc
		dst.set = true
	}
	if cr, ok := toTokenInt(m["cache_read_input_tokens"]); ok {
		dst.CacheRead = cr
		dst.set = true
	} else if cr, ok := nestedToken(m, "input_tokens_details", "cached_tokens"); ok {
		dst.CacheRead = cr
		dst.set = true
	} else if cr, ok := nestedToken(m, "prompt_tokens_details", "cached_tokens"); ok {
		dst.CacheRead = cr
		dst.set = true
	}
}

func parseUsageObject(raw json.RawMessage) usageCounts {
	var counts usageCounts
	if len(raw) == 0 {
		return counts
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return counts
	}
	mergeUsage(&counts, v)
	return counts
}

// extractJSONUsage extracts model + usage from a non-streaming upstream body.
func extractJSONUsage(body []byte) (string, usageCounts) {
	var counts usageCounts
	if len(body) == 0 {
		return "", counts
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", counts
	}
	model, _ := payload["model"].(string)
	for _, key := range []string{"usage", "token_usage", "usage_info"} {
		if raw, ok := payload[key]; ok && raw != nil {
			mergeUsage(&counts, raw)
			break
		}
	}
	return model, counts
}

// recordUsage freezes the accounting values at completion time and hands the
// event to the recorder. Point-derived fields are only filled in points mode.
func requestDurationMs(start, end time.Time) int64 {
	if start.IsZero() || end.Before(start) {
		return 0
	}
	return end.Sub(start).Milliseconds()
}

func (g *Gateway) recordUsage(rc *proxyRequest, cand Candidate, counts usageCounts) {
	rec := g.deps.Recorder
	if rec == nil || cand.Profile == nil {
		return
	}
	now := g.now()
	cfg := g.config()
	p := cand.Profile
	model := counts.Model
	if model == "" {
		model = rc.ResolvedModel
	}
	if model == "" {
		model = rc.Model
	}
	if model == "" {
		model = "unknown"
	}

	sel := g.deps.RateSelector
	usage := quota.Usage{
		Protocol:      rc.Protocol,
		InputTokens:   counts.Input,
		OutputTokens:  counts.Output,
		CacheCreation: counts.CacheCreation,
		CacheRead:     counts.CacheRead,
	}
	res := quota.Compute(usage, sel.QuotaRate(p, model, now), sel.CacheReadQuotaRate(p))

	slot := biztime.QuarterHourSlot(now)
	ev := UsageEvent{
		Profile:   p.Name,
		Suffix:    cand.Suffix,
		Protocol:  string(rc.Protocol),
		UserKey:   rc.UserKey,
		UserName:  rc.UserName,
		Model:     model,
		Client:    rc.Client,
		Project:   rc.Project,
		Session:   rc.Session,
		TurnKind:  rc.TurnKind,
		Date:      biztime.Date(now),
		Hour:      fmt.Sprintf("%02d:%02d", slot/4, (slot%4)*15),
		CreatedAt: now,
		// Align storage with the old Node accounting: input_tokens is fresh
		// input only (responses cache reads are split into CacheReadTokens).
		InputTokens:         res.StoreInput,
		OutputTokens:        counts.Output,
		CacheCreationTokens: counts.CacheCreation,
		CacheReadTokens:     counts.CacheRead,
		StoreInputTokens:    res.StoreInput,
		BillableInputTokens: res.BillableInput,
		WeightedTokens:      res.Weighted,
		PointsMode:          sel.PointsMode(rc.UserKey),
		DurationMs:          requestDurationMs(rc.Start, now),
		ReasoningEffort:     rc.meta.ReasoningEffort,
	}
	if ev.Session == "" {
		ev.Session = "nosession"
	}
	if ev.Client == "" {
		ev.Client = "unknown"
	}
	if ev.PointsMode {
		var settings config.PointSettings
		if cfg != nil {
			settings = cfg.PointSettings
		}
		pres := points.Compute(points.Usage{
			Protocol:      rc.Protocol,
			InputTokens:   counts.Input,
			OutputTokens:  counts.Output,
			CacheCreation: counts.CacheCreation,
			CacheRead:     counts.CacheRead,
		}, sel.PointRate(p, model, now), sel.Factor(rc.UserKey, p), settings)
		ev.BillingWeightedTokens = pres.BillingWeighted
		ev.PointRate = pres.PointRate
	}
	_ = rec.RecordUsage(context.Background(), ev)
}

// defaultRateSelector derives every multiplier from config. Points mode and
// manual overrides are store-layer concerns; the store wires a custom
// RateSelector when they are enabled.
type defaultRateSelector struct{ g *Gateway }

// PointsMode implements RateSelector.
func (defaultRateSelector) PointsMode(string) bool { return false }

// QuotaRate implements RateSelector.
func (defaultRateSelector) QuotaRate(p *config.Profile, model string, at time.Time) float64 {
	if p == nil {
		return 1
	}
	rate, _ := quota.Rate(p, model, at, nil)
	return rate
}

// CacheReadQuotaRate implements RateSelector.
func (defaultRateSelector) CacheReadQuotaRate(p *config.Profile) float64 {
	if p == nil {
		return 0
	}
	return p.CacheReadQuotaRate
}

// PointRate implements RateSelector.
func (defaultRateSelector) PointRate(p *config.Profile, model string, at time.Time) float64 {
	if p == nil {
		return 1
	}
	rate, _ := points.Rate(p, model, at, nil)
	return rate
}

// Factor implements RateSelector.
func (defaultRateSelector) Factor(_ string, p *config.Profile) float64 {
	profileFactor := 1.0
	if p != nil {
		profileFactor = p.PointsBillingFactor
	}
	return points.Factors(1, profileFactor)
}

// ReadFactor implements RateSelector.
func (s defaultRateSelector) ReadFactor() float64 {
	if cfg := s.g.config(); cfg != nil && cfg.PointSettings.CacheReadFactor > 0 {
		return cfg.PointSettings.CacheReadFactor
	}
	return points.DefaultReadFactor
}

// WriteFactor implements RateSelector.
func (s defaultRateSelector) WriteFactor() float64 {
	if cfg := s.g.config(); cfg != nil && cfg.PointSettings.CacheWriteFactor > 0 {
		return cfg.PointSettings.CacheWriteFactor
	}
	return points.DefaultWriteFactor
}
