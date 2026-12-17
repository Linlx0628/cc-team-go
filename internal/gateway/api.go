package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/state"
)

// Recorder receives one usage event per successfully proxied request. The
// implementation is owned by the store layer; it is called after the response
// is committed and must not block the response path.
type Recorder interface {
	RecordUsage(ctx context.Context, ev UsageEvent) error
}

// NopRecorder drops usage events. It is the default when Deps.Recorder is nil.
type NopRecorder struct{}

// RecordUsage implements Recorder.
func (NopRecorder) RecordUsage(context.Context, UsageEvent) error { return nil }

// ErrorRecorder optionally persists upstream/proxy errors. Errors are best
// effort: a failing recorder never fails the proxied request.
type ErrorRecorder interface {
	RecordError(profile, userKey, userName, model, path string, status int, message string, at time.Time)
}

// UsageEvent is the accounting snapshot for one proxied request, aligned with
// the usage_* / point_* tables of the core schema. All derived values are
// frozen at completion time.
type UsageEvent struct {
	Profile   string
	Suffix    string
	Protocol  string
	UserKey   string
	UserName  string
	Model     string
	Client    string
	Project   string
	Session   string
	TurnKind  string
	Date      string // Beijing business day, 2006-01-02
	Hour      string // Beijing quarter-hour slot, "14:00" / "14:15"
	CreatedAt time.Time

	InputTokens         int64
	OutputTokens        int64
	CacheCreationTokens int64
	CacheReadTokens     int64
	StoreInputTokens    int64
	BillableInputTokens int64
	WeightedTokens      int64

	BillingWeightedTokens int64
	PointRate             float64
	PointsMode            bool
	DurationMs            int64
	ReasoningEffort       string
}

// Candidate is one eligible upstream profile for the current request.
type Candidate struct {
	Profile *config.Profile
	Suffix  string
}

// Name returns the stable profile name used for sticky and breaker bookkeeping.
func (c Candidate) Name() string {
	if c.Profile == nil {
		return ""
	}
	if c.Profile.Name != "" {
		return c.Profile.Name
	}
	return c.Suffix
}

// RequestContext is the plain-data view handed to policy and healer hooks.
type RequestContext struct {
	Protocol       config.Protocol
	Suffix         string
	IsDefaultEntry bool
	Path           string
	Query          string
	APIKey         string
	UserKey        string
	UserName       string
	SuperUser      bool
	Profile        *config.Profile
	Body           []byte
	Model          string
	ResolvedModel  string
	IsStream       bool
	Session        string
	Client         string
	Project        string
	TurnKind       string
	Group          string
	GroupSource    string
	ClientIP       string
	Header         http.Header
	Start          time.Time
}

// QuotaDetail mirrors the legacy Anthropic quota error payload.
type QuotaDetail struct {
	Used       int64   `json:"used"`
	Limit      int64   `json:"limit"`
	Remaining  int64   `json:"remaining"`
	Source     string  `json:"source"`
	RawUsed    int64   `json:"rawUsed"`
	Discounted int64   `json:"discounted"`
	Rate       float64 `json:"rate"`
}

// PointsDetail mirrors the legacy Anthropic profile-points error payload.
type PointsDetail struct {
	Profile     string `json:"profile"`
	Scope       string `json:"scope"`
	Used        int64  `json:"used"`
	Limit       int64  `json:"limit"`
	Remaining   int64  `json:"remaining"`
	Period      string `json:"period"`
	PeriodStart string `json:"periodStart"`
	PeriodEnd   string `json:"periodEnd"`
}

// Deps is the explicit dependency set of the gateway. Every field is optional:
// New fills in production defaults (memory state store, discard logger,
// system clock, no-op recorder, default rate selector, default transport).
type Deps struct {
	Recorder      Recorder
	ErrorRecorder ErrorRecorder
	Logger        *slog.Logger
	Clock         func() time.Time
	State         state.Store
	Policy        Policy
	Healer        Healer
	VisionBridge  VisionBridge
	RateSelector  RateSelector
	Transport     http.RoundTripper
	// Concurrency optionally observes in-flight requests for the admin
	// concurrency workspace (nil disables sampling).
	Concurrency ConcurrencyCounter
	// Production optionally records tool events for the production quality
	// workspace (nil disables tracking).
	Production ProductionObserver
	// Retry429Mode is "retry-after" to reproduce the legacy behaviour of
	// passing a 429 through instead of retrying when Retry-After > 20s.
	Retry429Mode string
	// OnUpstream, when set, is called once for every upstream dispatch attempt
	// (including failover retries). Used by /metrics cc_team_upstream_requests_total.
	OnUpstream func()
	// Preferred resolves a member's manually selected profile for a protocol
	// (the "请求方案" picker). It must be cheap; implementations are expected
	// to cache DB lookups.
	Preferred PreferredProvider
}

// PreferredProvider returns the member's preferred profile suffix for a
// protocol, or "" when the member follows automatic group scheduling.
type PreferredProvider interface {
	PreferredSuffix(ctx context.Context, userKey string, protocol config.Protocol) string
}

// ProductionObserver receives request bodies for production tool-event
// tracking. Enabled is cheap and is consulted before the body is parsed.
type ProductionObserver interface {
	Enabled(ctx context.Context) bool
	ObserveBody(ctx context.Context, meta ProductionMeta, protocol string, body []byte) (int, error)
}

// ProductionMeta carries request attribution for production tracking.
type ProductionMeta struct {
	UserKey  string
	UserName string
	Profile  string
	Session  string
	Model    string
}

// ConcurrencyCounter receives Enter/Exit around each proxied request.
type ConcurrencyCounter interface {
	Enter()
	Exit()
}

// RateSelector supplies accounting multipliers owned by the store layer
// (points mode, manual rate overrides, peak windows). The default
// implementation derives everything from config.
type RateSelector interface {
	PointsMode(userKey string) bool
	QuotaRate(p *config.Profile, model string, at time.Time) float64
	CacheReadQuotaRate(p *config.Profile) float64
	PointRate(p *config.Profile, model string, at time.Time) float64
	Factor(userKey string, p *config.Profile) float64
	ReadFactor() float64
	WriteFactor() float64
}
