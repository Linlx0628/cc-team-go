package gateway

import (
	"context"
	"strings"

	"cc-team-go/internal/config"
)

// VisionBridge converts images to text for models whose profile explicitly
// disables multimodal input (legacy modelMultimodal[model]=false).
//
// The gateway only owns the hook: the real implementation (helper-model calls,
// image cache, per-request time budget, failure fallback) lives in the vision
// package and is injected through Deps. A nil bridge is a no-op.
type VisionBridge interface {
	// Bridge returns a request body with images replaced by text descriptions.
	// A nil body means "unchanged". A non-nil error fails the candidate with a
	// 400 so the client does not retry a paid upstream call.
	Bridge(ctx context.Context, cand *Candidate, model string, body []byte) ([]byte, error)
}

// multimodalDisabled reports whether the profile explicitly disables
// multimodal input for the resolved model.
func multimodalDisabled(p *config.Profile, model string) bool {
	if p == nil || model == "" || len(p.ModelMultimodal) == 0 {
		return false
	}
	if v, ok := p.ModelMultimodal[model]; ok {
		return !v
	}
	for name, v := range p.ModelMultimodal {
		if strings.EqualFold(name, model) {
			return !v
		}
	}
	return false
}
