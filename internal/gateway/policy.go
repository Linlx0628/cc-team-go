package gateway

import (
	"time"

	"cc-team-go/internal/config"
)

// Reject is a preflight or per-candidate rejection produced by the Policy
// hook. Kind matches the legacy lastFailure kinds: model, breaker, quota,
// profile_points, rate-limit, budget, proxy, forbidden, no_real_key.
type Reject struct {
	Kind       string
	Status     int
	Code       string
	Message    string
	RetryAfter int
	ResumeAt   time.Time
	// PointsReset is the points-window reset boundary, surfaced as the
	// X-CC-Points-Reset header on points-limit 429 responses.
	PointsReset time.Time
	Quota       *QuotaDetail
	Points      *PointsDetail
	Failover    bool
}

// Policy is the store-layer preflight hook: quota pools, daily token limits and
// points budgets are evaluated by the store layer, not by the gateway.
type Policy interface {
	// Preflight runs once per request, before candidates are built. A non-nil
	// reject stops the request with the protocol-appropriate error body.
	Preflight(ctx *RequestContext) *Reject
	// CheckCandidate runs before each candidate attempt. A nil result allows
	// the attempt; otherwise the reject is merged into the failure chain.
	CheckCandidate(ctx *RequestContext, cand *Candidate) *Reject
}

// NopPolicy allows everything. It is the default when Deps.Policy is nil.
type NopPolicy struct{}

// Preflight implements Policy.
func (NopPolicy) Preflight(*RequestContext) *Reject { return nil }

// CheckCandidate implements Policy.
func (NopPolicy) CheckCandidate(*RequestContext, *Candidate) *Reject { return nil }

// Healer is the optional self-heal hook (tool-pattern / thinking-passback /
// empty-input repair in the legacy proxy). It is called on an upstream error
// status and returns a repaired *request* body to resend once, or nil when the
// response is not a known self-heal signal.
type Healer interface {
	Heal(ctx *RequestContext, cand *Candidate, status int, respBody []byte) []byte
}

func rejectKind(r *Reject) string {
	if r.Kind == "" {
		return "proxy"
	}
	return r.Kind
}

func rejectStatus(r *Reject) int {
	if r.Status == 0 {
		return 429
	}
	return r.Status
}

func rejectFailure(r *Reject) *candidateFailure {
	if r == nil {
		return nil
	}
	return &candidateFailure{
		kind:        rejectKind(r),
		status:      rejectStatus(r),
		code:        r.Code,
		message:     r.Message,
		retryAfter:  r.RetryAfter,
		resumeAt:    r.ResumeAt,
		pointsReset: r.PointsReset,
		quota:       r.Quota,
		points:      r.Points,
		failover:    r.Failover,
	}
}

// policyFailure converts a Reject into a failure that the candidate loop can
// account for.
func policyFailure(r *Reject) *candidateFailure {
	f := rejectFailure(r)
	if f == nil {
		return nil
	}
	if f.kind == "quota" || f.kind == "rate-limit" || f.failover {
		f.failover = true
	}
	return f
}

var _ Policy = NopPolicy{}

var _ = config.Protocol("")
