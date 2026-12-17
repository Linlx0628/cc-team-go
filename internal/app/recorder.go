package app

import (
	"context"
	"time"

	"cc-team-go/internal/gateway"
	"cc-team-go/internal/store"
)

// usageRecorder adapts the gateway's usage event to the accounting store. The
// write is asynchronous: RecordUsage must never block the response path.
type usageRecorder struct {
	st *store.Store
}

func (r usageRecorder) RecordUsage(ctx context.Context, ev gateway.UsageEvent) error {
	profile := ev.Suffix
	if profile == "" {
		profile = ev.Profile
	}
	use := store.UsageEvent{
		Profile:               profile,
		UserKey:               ev.UserKey,
		UserName:              ev.UserName,
		Date:                  ev.Date,
		Hour:                  ev.Hour,
		Model:                 ev.Model,
		Client:                ev.Client,
		Project:               ev.Project,
		Session:               ev.Session,
		At:                    ev.CreatedAt,
		InputTokens:           ev.InputTokens,
		OutputTokens:          ev.OutputTokens,
		Requests:              1,
		CacheCreation:         ev.CacheCreationTokens,
		CacheRead:             ev.CacheReadTokens,
		WeightedTokens:        ev.WeightedTokens,
		BillingWeightedTokens: ev.BillingWeightedTokens,
		Protocol:              ev.Protocol,
		TurnKind:              ev.TurnKind,
		PointsMode:            ev.PointsMode,
		PointRate:             ev.PointRate,
		DurationMs:            ev.DurationMs,
		ReasoningEffort:       ev.ReasoningEffort,
		LogRequest:            true,
	}
	r.st.RecordAsync(ctx, use)

	if ev.PointsMode {
		rec := store.PointRecord{
			UserKey:               ev.UserKey,
			At:                    ev.CreatedAt,
			Day:                   ev.Date,
			Profile:               profile,
			Model:                 ev.Model,
			Protocol:              ev.Protocol,
			Client:                ev.Client,
			InputTokens:           ev.InputTokens,
			OutputTokens:          ev.OutputTokens,
			CacheReadTokens:       ev.CacheReadTokens,
			CacheCreationTokens:   ev.CacheCreationTokens,
			WeightedTokens:        ev.WeightedTokens,
			BillingWeightedTokens: ev.BillingWeightedTokens,
			PointRate:             ev.PointRate,
			TurnKind:              ev.TurnKind,
			DurationMs:            ev.DurationMs,
			ReasoningEffort:       ev.ReasoningEffort,
		}
		r.st.RecordPointAsync(ctx, rec)
	}
	return nil
}

// errorRecorder persists proxy/upstream failures; best effort only.
type errorRecorder struct {
	st *store.Store
}

func (r errorRecorder) RecordError(profile, userKey, userName, model, path string, status int, message string, at time.Time) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = r.st.InsertError(ctx, store.ErrorEvent{
		Profile:    profile,
		Time:       isoMillis(at),
		UserName:   userName,
		UserKey:    userKey,
		StatusCode: int64(status),
		Error:      message,
		Path:       path,
		Model:      model,
	})
}

// isoMillis renders the JavaScript toISOString() shape, which is the format the
// legacy server stored in errors.time and related columns.
func isoMillis(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}
