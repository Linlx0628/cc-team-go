// Package config defines the CC Team configuration model and loader.
//
// The schema is intentionally compatible with the legacy Node.js project's
// config.json (camelCase keys, YAML or JSON accepted) so operators can migrate
// by pointing -config at their existing file. New deployment concerns
// (database, redis, blob storage, admin credentials) live in additional
// top-level sections and can also be supplied through environment variables.
package config

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Protocol identifies a wire protocol. The gateway serves both and keeps their
// profile groups isolated.
type Protocol string

const (
	ProtocolAnthropic Protocol = "anthropic"
	ProtocolResponses Protocol = "responses"
)

// Config is the root configuration document.
type Config struct {
	// Version is a monotonic schema version for the document itself.
	Version int `yaml:"version" json:"version"`

	// Legacy top-level keys (kept for compatibility with the old config.json).
	Port              int    `yaml:"port" json:"port"`
	DashboardPassword string `yaml:"dashboardPassword" json:"dashboardPassword,omitempty"`

	// New deployment sections.
	Server   ServerConfig   `yaml:"server" json:"server"`
	Database DatabaseConfig `yaml:"database" json:"database"`
	Redis    RedisConfig    `yaml:"redis" json:"redis"`
	State    StateConfig    `yaml:"state" json:"state"`
	Blob     BlobConfig     `yaml:"blob" json:"blob"`
	Admin    AdminConfig    `yaml:"admin" json:"admin"`
	Log      LogConfig      `yaml:"log" json:"log"`

	// Managed runtime data (compatible with legacy config.json).
	Profiles map[string]*Profile `yaml:"profiles" json:"profiles"`
	Users    map[string]*User    `yaml:"users" json:"users"`

	Proxy ProxyConfig `yaml:"proxy" json:"proxy"`

	AutoQuotaAdjust       AutoQuotaAdjustConfig `yaml:"autoQuotaAdjust" json:"autoQuotaAdjust"`
	DefaultProfileGroup   []string              `yaml:"defaultProfileGroup" json:"defaultProfileGroup"`
	RestrictGroupSuffix   bool                  `yaml:"restrictGroupSuffix" json:"restrictGroupSuffix"`
	ResponsesProfileGroup []string              `yaml:"responsesProfileGroup" json:"responsesProfileGroup"`
	Notifier              NotifierConfig        `yaml:"notifier" json:"notifier"`

	QuotaPools map[string]*QuotaPool `yaml:"quotaPools" json:"quotaPools"`

	CheckIn            CheckInConfig            `yaml:"checkIn" json:"checkIn"`
	QuotaRequest       QuotaRequestConfig       `yaml:"quotaRequest" json:"quotaRequest"`
	ProductionTracking ProductionTrackingConfig `yaml:"productionTracking" json:"productionTracking"`

	ScheduleGroups   map[string]map[string]*ScheduleGroup `yaml:"scheduleGroups" json:"scheduleGroups"`
	ScheduleRules    map[string][]ScheduleRule            `yaml:"scheduleRules" json:"scheduleRules"`
	ScheduleOverride map[string]*ScheduleOverride         `yaml:"scheduleOverride" json:"scheduleOverride"`

	CodeReview    CodeReviewConfig    `yaml:"codeReview" json:"codeReview"`
	UpstreamQuota UpstreamQuotaConfig `yaml:"upstreamQuota" json:"upstreamQuota"`
	BudgetAlerts  BudgetAlertConfig   `yaml:"budgetAlerts" json:"budgetAlerts"`
	Reports       ReportConfig        `yaml:"reports" json:"reports"`
	SmartRouting  SmartRoutingConfig  `yaml:"smartRouting" json:"smartRouting"`

	PointSettings      PointSettings                 `yaml:"pointSettings" json:"pointSettings"`
	PointBudgets       map[string]*PointBudget       `yaml:"pointBudgets" json:"pointBudgets"`
	ProfilePointLimits map[string]*ProfilePointLimit `yaml:"profilePointLimits" json:"profilePointLimits"`

	ImageBridge ImageBridgeConfig `yaml:"imageBridge" json:"imageBridge"`
}

// ServerConfig holds HTTP listener options.
type ServerConfig struct {
	Listen                   string `yaml:"listen" json:"listen"`
	BaseURL                  string `yaml:"baseURL" json:"baseURL"`
	ReadHeaderTimeoutSeconds int    `yaml:"readHeaderTimeoutSeconds" json:"readHeaderTimeoutSeconds"`
	IdleTimeoutSeconds       int    `yaml:"idleTimeoutSeconds" json:"idleTimeoutSeconds"`
	ShutdownTimeoutSeconds   int    `yaml:"shutdownTimeoutSeconds" json:"shutdownTimeoutSeconds"`
	TrustProxyHeaders        bool   `yaml:"trustProxyHeaders" json:"trustProxyHeaders"`
	// MaxRequestBodyMB caps inbound proxy request bodies (legacy default 50MB).
	MaxRequestBodyMB int `yaml:"maxRequestBodyMB" json:"maxRequestBodyMB"`
}

// DatabaseConfig selects one of the supported engines. The same binary serves
// all three; operators choose with driver+dsn.
type DatabaseConfig struct {
	Driver              string `yaml:"driver" json:"driver"` // postgres | mysql | sqlite
	DSN                 string `yaml:"dsn" json:"dsn"`
	MaxOpenConns        int    `yaml:"maxOpenConns" json:"maxOpenConns"`
	MaxIdleConns        int    `yaml:"maxIdleConns" json:"maxIdleConns"`
	ConnMaxLifetimeSecs int    `yaml:"connMaxLifetimeSeconds" json:"connMaxLifetimeSeconds"`
	// AutoMigrate runs pending migrations on boot. Nil means "enabled"
	// (legacy behaviour); set it to false explicitly for externally-managed schemas.
	AutoMigrate *bool `yaml:"autoMigrate" json:"autoMigrate"`
}

// RedisConfig configures the optional shared state backend.
type RedisConfig struct {
	URL       string `yaml:"url" json:"url"`
	Prefix    string `yaml:"prefix" json:"prefix"`
	TimeoutMS int    `yaml:"timeoutMs" json:"timeoutMs"`
}

// StateConfig selects where cross-request state is stored.
type StateConfig struct {
	Driver string `yaml:"driver" json:"driver"` // memory | redis
}

// BlobConfig configures object storage for artifacts.
type BlobConfig struct {
	Driver string   `yaml:"driver" json:"driver"` // fs | s3 | memory
	FSDir  string   `yaml:"fsDir" json:"fsDir"`
	S3     S3Config `yaml:"s3" json:"s3"`
}

// S3Config works with any S3-compatible endpoint.
type S3Config struct {
	Endpoint        string `yaml:"endpoint" json:"endpoint"`
	Region          string `yaml:"region" json:"region"`
	Bucket          string `yaml:"bucket" json:"bucket"`
	AccessKeyID     string `yaml:"accessKeyId" json:"accessKeyId"`
	SecretAccessKey string `yaml:"secretAccessKey" json:"secretAccessKey"`
	ForcePathStyle  bool   `yaml:"forcePathStyle" json:"forcePathStyle"`
}

// AdminConfig holds the single administrator account (no RBAC by design).
type AdminConfig struct {
	Username        string `yaml:"username" json:"username"`
	PasswordHash    string `yaml:"passwordHash" json:"passwordHash"`
	SessionTTLHours int    `yaml:"sessionTTLHours" json:"sessionTTLHours"`
	CookieSecure    string `yaml:"cookieSecure" json:"cookieSecure"` // auto | always | never
}

// LogConfig configures structured logging.
type LogConfig struct {
	Level  string `yaml:"level" json:"level"`
	Format string `yaml:"format" json:"format"` // json | text
	// RequestSampleRate 控制访问日志采样率（0–1，0 表示关闭）。默认关闭以免高频写放大。
	RequestSampleRate float64 `yaml:"requestSampleRate" json:"requestSampleRate"`
}

// SlogLevel maps the configured level to slog.Level.
func (l LogConfig) SlogLevel() slog.Level {
	switch strings.ToLower(strings.TrimSpace(l.Level)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// ProxyConfig mirrors legacy proxy defaults.
type ProxyConfig struct {
	Timeout                  int   `yaml:"timeout" json:"timeout"`             // ms
	StreamTimeout            int   `yaml:"streamTimeout" json:"streamTimeout"` // ms
	MaxRetries               int   `yaml:"maxRetries" json:"maxRetries"`
	RetryDelay               int   `yaml:"retryDelay" json:"retryDelay"` // ms
	RetryableStatusCodes     []int `yaml:"retryableStatusCodes" json:"retryableStatusCodes"`
	MaxConcurrentPerUser     int   `yaml:"maxConcurrentPerUser" json:"maxConcurrentPerUser"`
	RateLimitPerMinute       int   `yaml:"rateLimitPerMinute" json:"rateLimitPerMinute"`
	CircuitBreakerFailures   int   `yaml:"circuitBreakerFailures" json:"circuitBreakerFailures"`
	CircuitBreakerCooldown   int   `yaml:"circuitBreakerCooldown" json:"circuitBreakerCooldown"` // ms
	RateLimitFallbackSeconds int   `yaml:"rateLimitFallbackSeconds" json:"rateLimitFallbackSeconds"`
	StreamIdleTimeout        int   `yaml:"streamIdleTimeout" json:"streamIdleTimeout"` // ms
	StickySessionTTLSeconds  int   `yaml:"stickySessionTtlSeconds" json:"stickySessionTtlSeconds"`
	IPRateLimitPerMinute     int   `yaml:"ipRateLimitPerMinute" json:"ipRateLimitPerMinute"`
	MaxRequestBodyBytes      int64 `yaml:"maxRequestBodyBytes" json:"maxRequestBodyBytes"`
	UploadBudgetAttempts     int   `yaml:"uploadBudgetAttempts" json:"uploadBudgetAttempts"`
	UploadBudgetBytesMult    int   `yaml:"uploadBudgetBytesMult" json:"uploadBudgetBytesMult"`
	UploadBudgetMinBytes     int64 `yaml:"uploadBudgetMinBytes" json:"uploadBudgetMinBytes"`
	// ResponseGzip enables gzip compression of client-facing proxy responses
	// (non-streaming JSON and SSE). Enabled by default; the legacy Node
	// gateway always sent identity, which inflated egress substantially.
	ResponseGzip *bool `yaml:"responseGzip" json:"responseGzip"`
	// UpstreamRequestGzip controls gzip compression of request bodies sent to
	// upstreams: "auto" (default) probes first, "on" always compresses,
	// "off" never compresses. Per-profile requestGzip wins over this value.
	UpstreamRequestGzip string `yaml:"upstreamRequestGzip" json:"upstreamRequestGzip"`
}

// UpstreamGzipMode normalises UpstreamRequestGzip to auto/on/off.
func (p *ProxyConfig) UpstreamGzipMode() string {
	if p == nil {
		return "auto"
	}
	switch strings.ToLower(strings.TrimSpace(p.UpstreamRequestGzip)) {
	case "on":
		return "on"
	case "off":
		return "off"
	default:
		return "auto"
	}
}

// ResponseGzipEnabled reports whether proxy responses may be gzipped.
func (p *ProxyConfig) ResponseGzipEnabled() bool {
	return p.ResponseGzip == nil || *p.ResponseGzip
}

// Profile is one upstream provider plan. Profiles are grouped by protocol.
type Profile struct {
	Name      string   `yaml:"-" json:"name"`
	Suffix    string   `yaml:"suffix" json:"suffix"`
	IsDefault bool     `yaml:"isDefault" json:"isDefault"`
	Protocol  Protocol `yaml:"protocol" json:"protocol"`

	Upstream      string `yaml:"upstream" json:"upstream"`
	ResponsesPath string `yaml:"responsesPath" json:"responsesPath"`

	AllowedModels     []string          `yaml:"allowedModels" json:"allowedModels"`
	ModelAliases      map[string]string `yaml:"modelAliases" json:"modelAliases"`
	PeakModelAliases  map[string]string `yaml:"peakModelAliases" json:"peakModelAliases"`
	BillingType       string            `yaml:"billingType" json:"billingType"`
	ToolPatternCompat string            `yaml:"toolPatternCompat" json:"toolPatternCompat"`
	DailyTokenLimit   int64             `yaml:"dailyTokenLimit" json:"dailyTokenLimit"`

	Users map[string]*ProfileUser `yaml:"users" json:"users"`

	PeakHours []PeakHour `yaml:"peakHours" json:"peakHours"`

	ModelContextWindows map[string]int       `yaml:"modelContextWindows" json:"modelContextWindows"`
	ModelMultimodal     map[string]bool      `yaml:"modelMultimodal" json:"modelMultimodal"`
	ModelQuotaRates     map[string]ModelRate `yaml:"modelQuotaRates" json:"modelQuotaRates"`

	PeakQuotaRate      float64 `yaml:"peakQuotaRate" json:"peakQuotaRate"`
	OffPeakQuotaRate   float64 `yaml:"offPeakQuotaRate" json:"offPeakQuotaRate"`
	CacheReadQuotaRate float64 `yaml:"cacheReadQuotaRate" json:"cacheReadQuotaRate"`
	QuotaPool          string  `yaml:"quotaPool" json:"quotaPool"`

	PointsEligible bool `yaml:"pointsEligible" json:"pointsEligible"`
	// AllowDirectConnect lets a points-billing member with an assigned real key
	// reach this group plan through the /<suffix>/ direct entry (a shortcut that
	// bypasses group scheduling/failover). It has no effect for quota-pool
	// members: they always go through the group entry.
	AllowDirectConnect  bool                 `yaml:"allowDirectConnect" json:"allowDirectConnect"`
	PointPeakRate       float64              `yaml:"pointPeakRate" json:"pointPeakRate"`
	PointOffPeakRate    float64              `yaml:"pointOffPeakRate" json:"pointOffPeakRate"`
	PointsBillingFactor float64              `yaml:"pointsBillingFactor" json:"pointsBillingFactor"`
	PointModelRates     map[string]ModelRate `yaml:"pointModelRates" json:"pointModelRates"`
	PointTags           []string             `yaml:"pointTags" json:"pointTags"`

	ImageBridge ImageBridgeConfig `yaml:"imageBridge" json:"imageBridge"`

	// RequestGzip overrides proxy.upstreamRequestGzip for this profile
	// (auto/on/off). Empty inherits the global setting.
	RequestGzip string `yaml:"requestGzip" json:"requestGzip"`
}

// PeakHour is a [start,end) window in Beijing time. start>end crosses midnight.
type PeakHour struct {
	Start string `yaml:"start" json:"start"`
	End   string `yaml:"end" json:"end"`
}

// ModelRate is a per-model peak/off-peak multiplier.
type ModelRate struct {
	Peak    float64 `yaml:"peak" json:"peak"`
	OffPeak float64 `yaml:"offPeak" json:"offPeak"`
}

// ProfileUser is a member's credential inside one profile.
type ProfileUser struct {
	Key             string `yaml:"key" json:"key"`
	Disabled        bool   `yaml:"disabled" json:"disabled"`
	DailyTokenLimit int64  `yaml:"dailyTokenLimit" json:"dailyTokenLimit"`
}

// User is a global member record.
type User struct {
	Username  string  `yaml:"username" json:"username"`
	ExpiresAt *string `yaml:"expiresAt" json:"expiresAt"`
	Disabled  bool    `yaml:"disabled" json:"disabled"`
	SuperUser bool    `yaml:"superUser" json:"superUser"`
}

// AutoQuotaAdjustConfig configures daily quota auto-tuning.
type AutoQuotaAdjustConfig struct {
	Enabled              bool    `yaml:"enabled" json:"enabled"`
	EvaluationPeriodDays int     `yaml:"evaluationPeriodDays" json:"evaluationPeriodDays"`
	HitThreshold         float64 `yaml:"hitThreshold" json:"hitThreshold"`
	TriggerRate          float64 `yaml:"triggerRate" json:"triggerRate"`
	IncreaseFactor       float64 `yaml:"increaseFactor" json:"increaseFactor"`
	SafetyFactor         float64 `yaml:"safetyFactor" json:"safetyFactor"`
	MaxIncreaseFactor    float64 `yaml:"maxIncreaseFactor" json:"maxIncreaseFactor"`
	MaxAutoQuota         int64   `yaml:"maxAutoQuota" json:"maxAutoQuota"`
	CooldownDays         int     `yaml:"cooldownDays" json:"cooldownDays"`
}

// NotifierConfig holds the six notification channels.
type NotifierConfig struct {
	Enabled            bool   `yaml:"enabled" json:"enabled"`
	MinIntervalSeconds int    `yaml:"minIntervalSeconds" json:"minIntervalSeconds"`
	NotifyRecovery     bool   `yaml:"notifyRecovery" json:"notifyRecovery"`
	FeishuWebhook      string `yaml:"feishuWebhook" json:"feishuWebhook"`
	DingtalkWebhook    string `yaml:"dingtalkWebhook" json:"dingtalkWebhook"`
	WecomWebhook       string `yaml:"wecomWebhook" json:"wecomWebhook"`
	ServerchanSendKey  string `yaml:"serverchanSendKey" json:"serverchanSendKey"`
	BarkServer         string `yaml:"barkServer" json:"barkServer"`
	BarkDeviceKey      string `yaml:"barkDeviceKey" json:"barkDeviceKey"`
	SMTPHost           string `yaml:"smtpHost" json:"smtpHost"`
	SMTPPort           int    `yaml:"smtpPort" json:"smtpPort"`
	SMTPSecure         bool   `yaml:"smtpSecure" json:"smtpSecure"`
	SMTPUser           string `yaml:"smtpUser" json:"smtpUser"`
	SMTPPass           string `yaml:"smtpPass" json:"smtpPass"`
	SMTPFrom           string `yaml:"smtpFrom" json:"smtpFrom"`
	SMTPFromName       string `yaml:"smtpFromName" json:"smtpFromName"`
	SMTPTo             string `yaml:"smtpTo" json:"smtpTo"`
	SMTPInsecure       bool   `yaml:"smtpInsecure" json:"smtpInsecure"`
}

// BudgetAlertConfig configures offline budget/anomaly evaluation. The
// evaluator runs in the leader-elected worker; it never touches the request
// path. Rules are matched against usage_daily aggregates only.
type BudgetAlertConfig struct {
	Enabled              bool         `yaml:"enabled" json:"enabled"`
	CheckIntervalMinutes int          `yaml:"checkIntervalMinutes" json:"checkIntervalMinutes"`
	Thresholds           []int        `yaml:"thresholds" json:"thresholds"` // percent of monthly limit, e.g. [80,100,120]
	AnomalyEnabled       bool         `yaml:"anomalyEnabled" json:"anomalyEnabled"`
	AnomalyMultiplier    float64      `yaml:"anomalyMultiplier" json:"anomalyMultiplier"`
	AnomalyMinTokens     int64        `yaml:"anomalyMinTokens" json:"anomalyMinTokens"`
	Rules                []BudgetRule `yaml:"rules" json:"rules"`
}

// BudgetRule caps one member or profile over a calendar month (Beijing time).
// Scope is "member" or "profile"; Target is a virtual key / profile suffix and
// "*" means every member/profile.
type BudgetRule struct {
	ID          string `yaml:"id" json:"id"`
	Scope       string `yaml:"scope" json:"scope"`
	Target      string `yaml:"target" json:"target"`
	Label       string `yaml:"label" json:"label"`
	LimitTokens int64  `yaml:"limitTokens" json:"limitTokens"`
	Period      string `yaml:"period" json:"period"`
}

// QuotaPool groups profiles and defines pool-level daily limits.
type QuotaPool struct {
	Label           string                    `yaml:"label" json:"label"`
	DailyTokenLimit *int64                    `yaml:"dailyTokenLimit" json:"dailyTokenLimit"`
	Users           map[string]*QuotaPoolUser `yaml:"users" json:"users"`
}

// QuotaPoolUser overrides a member limit inside one pool.
type QuotaPoolUser struct {
	DailyTokenLimit *int64 `yaml:"dailyTokenLimit" json:"dailyTokenLimit"`
}

// CheckInConfig configures daily check-in rewards.
type CheckInConfig struct {
	Enabled        bool  `yaml:"enabled" json:"enabled"`
	MinTokens      int64 `yaml:"minTokens" json:"minTokens"`
	MaxTokens      int64 `yaml:"maxTokens" json:"maxTokens"`
	PointMinPoints int64 `yaml:"pointMinPoints" json:"pointMinPoints"`
	PointMaxPoints int64 `yaml:"pointMaxPoints" json:"pointMaxPoints"`
}

// QuotaRequestConfig configures member quota-increase requests.
type QuotaRequestConfig struct {
	Enabled     bool `yaml:"enabled" json:"enabled"`
	WeeklyLimit int  `yaml:"weeklyLimit" json:"weeklyLimit"`
}

// ProductionTrackingConfig toggles production-quality tracking.
type ProductionTrackingConfig struct {
	Enabled        bool `yaml:"enabled" json:"enabled"`
	StoreFilePaths bool `yaml:"storeFilePaths" json:"storeFilePaths"`
}

// ScheduleGroup is a named set of profile suffixes used by schedule rules.
type ScheduleGroup struct {
	Protocol Protocol `yaml:"protocol" json:"protocol"`
	Members  []string `yaml:"members" json:"members"`
}

// ScheduleRule maps Beijing-time windows to schedule groups.
type ScheduleRule struct {
	Days  []int  `yaml:"days" json:"days"` // ISO weekdays 1=Mon..7=Sun
	Start string `yaml:"start" json:"start"`
	End   string `yaml:"end" json:"end"`
	Group string `yaml:"group" json:"group"`
}

// ScheduleOverride is a manual override of the active group for one protocol.
type ScheduleOverride struct {
	Protocol string `yaml:"protocol" json:"protocol"`
	Group    string `yaml:"group" json:"group"`
	Until    string `yaml:"until" json:"until"`
}

// CodeReviewConfig configures the review subsystem.
type CodeReviewConfig struct {
	Enabled                   bool          `yaml:"enabled" json:"enabled"`
	OCRPath                   string        `yaml:"ocrPath" json:"ocrPath"`
	OCRConfigMode             string        `yaml:"ocrConfigMode" json:"ocrConfigMode"`
	WorkspaceDir              string        `yaml:"workspaceDir" json:"workspaceDir"`
	PerRepoDiskLimitMB        int           `yaml:"perRepoDiskLimitMB" json:"perRepoDiskLimitMB"`
	MaxParallelJobs           int           `yaml:"maxParallelJobs" json:"maxParallelJobs"`
	DefaultTimeoutMinutes     int           `yaml:"defaultTimeoutMinutes" json:"defaultTimeoutMinutes"`
	DefaultConcurrency        int           `yaml:"defaultConcurrency" json:"defaultConcurrency"`
	DefaultEffort             string        `yaml:"defaultEffort" json:"defaultEffort"`
	DefaultMaxTokensBudget    int64         `yaml:"defaultMaxTokensBudget" json:"defaultMaxTokensBudget"`
	AutoResumeRounds          int           `yaml:"autoResumeRounds" json:"autoResumeRounds"`
	LLMRequestTimeoutSeconds  int           `yaml:"llmRequestTimeoutSeconds" json:"llmRequestTimeoutSeconds"`
	ColdStartCommits          int           `yaml:"coldStartCommits" json:"coldStartCommits"`
	DailyTokenBudget          int64         `yaml:"dailyTokenBudget" json:"dailyTokenBudget"`
	RunRetentionDays          int           `yaml:"runRetentionDays" json:"runRetentionDays"`
	KeepRunsPerRepo           int           `yaml:"keepRunsPerRepo" json:"keepRunsPerRepo"`
	StoreComments             bool          `yaml:"storeComments" json:"storeComments"`
	NotifyOn                  string        `yaml:"notifyOn" json:"notifyOn"`
	WebhookSecret             string        `yaml:"webhookSecret" json:"webhookSecret"`
	WebhookDebounceSeconds    int           `yaml:"webhookDebounceSeconds" json:"webhookDebounceSeconds"`
	NotifyCommitAuthor        bool          `yaml:"notifyCommitAuthor" json:"notifyCommitAuthor"`
	NotifyMembers             bool          `yaml:"notifyMembers" json:"notifyMembers"`
	ProviderKey               string        `yaml:"providerKey" json:"providerKey"`
	ProviderProfile           string        `yaml:"providerProfile" json:"providerProfile"`
	ProviderName              string        `yaml:"providerName" json:"providerName"`
	ProviderURL               string        `yaml:"providerUrl" json:"providerUrl"`
	ProviderProtocol          string        `yaml:"providerProtocol" json:"providerProtocol"`
	ProviderModel             string        `yaml:"providerModel" json:"providerModel"`
	Background                string        `yaml:"background" json:"background"`
	Language                  string        `yaml:"language" json:"language"`
	Exclude                   []string      `yaml:"exclude" json:"exclude"`
	APIKeys                   []string      `yaml:"apiKeys" json:"apiKeys"`
	GateEnabled               bool          `yaml:"gateEnabled" json:"gateEnabled"`
	GateMaxUnresolvedRuns     int           `yaml:"gateMaxUnresolvedRuns" json:"gateMaxUnresolvedRuns"`
	GateMaxUnresolvedComments int           `yaml:"gateMaxUnresolvedComments" json:"gateMaxUnresolvedComments"`
	GateToken                 string        `yaml:"gateToken" json:"-"`
	Repos                     []*ReviewRepo `yaml:"repos" json:"repos"`
}

// ReviewRepo is one monitored git repository.
type ReviewRepo struct {
	ID          string          `yaml:"id" json:"id"`
	Name        string          `yaml:"name" json:"name"`
	Source      string          `yaml:"source" json:"source"`
	URL         string          `yaml:"url" json:"url"`
	LocalPath   string          `yaml:"localPath" json:"localPath"`
	Branch      string          `yaml:"branch" json:"branch"`
	AuthType    string          `yaml:"authType" json:"authType"`
	Username    string          `yaml:"username" json:"username"`
	Credential  string          `yaml:"credential" json:"credential"`
	Enabled     bool            `yaml:"enabled" json:"enabled"`
	APITrigger  bool            `yaml:"apiTrigger" json:"apiTrigger"`
	PushTrigger bool            `yaml:"pushTrigger" json:"pushTrigger"`
	Members     []string        `yaml:"members" json:"members"`
	Schedule    ReviewSchedule  `yaml:"schedule" json:"schedule"`
	Overrides   ReviewOverrides `yaml:"overrides" json:"overrides"`
	CreatedAt   string          `yaml:"createdAt" json:"createdAt"`
	UpdatedAt   string          `yaml:"updatedAt" json:"updatedAt"`
}

// ReviewSchedule is a per-repo scheduling rule.
type ReviewSchedule struct {
	Mode          string `yaml:"mode" json:"mode"`
	IntervalHours int    `yaml:"intervalHours" json:"intervalHours"`
	At            string `yaml:"at" json:"at"`
	Weekdays      []int  `yaml:"weekdays" json:"weekdays"`
}

// ReviewOverrides overrides global review settings per repo.
type ReviewOverrides struct {
	Exclude          []string `yaml:"exclude" json:"exclude"`
	Background       *string  `yaml:"background" json:"background"`
	TimeoutMinutes   *int     `yaml:"timeoutMinutes" json:"timeoutMinutes"`
	ColdStartCommits *int     `yaml:"coldStartCommits" json:"coldStartCommits"`
}

// UpstreamQuotaConfig configures third-party balance/quota polling.
type UpstreamQuotaConfig struct {
	Enabled            bool                         `yaml:"enabled" json:"enabled"`
	AutoRefreshMinutes int                          `yaml:"autoRefreshMinutes" json:"autoRefreshMinutes"`
	CacheSeconds       int                          `yaml:"cacheSeconds" json:"cacheSeconds"`
	TimeoutMS          int                          `yaml:"timeoutMs" json:"timeoutMs"`
	AlertPercent       int                          `yaml:"alertPercent" json:"alertPercent"`
	Providers          map[string]*UpstreamProvider `yaml:"providers" json:"providers"`
	Sites              []*UpstreamSite              `yaml:"sites" json:"sites"`
}

// UpstreamProvider is one third-party quota provider configuration.
type UpstreamProvider struct {
	Enabled       bool              `yaml:"enabled" json:"enabled"`
	KeySource     string            `yaml:"keySource" json:"keySource"`
	APIKey        string            `yaml:"apiKey" json:"apiKey"`
	ProfileSuffix string            `yaml:"profileSuffix" json:"profileSuffix"`
	MemberKey     string            `yaml:"memberKey" json:"memberKey"`
	BaseURL       string            `yaml:"baseUrl" json:"baseUrl"`
	Label         string            `yaml:"label" json:"label"`
	Extra         map[string]string `yaml:"extra" json:"extra"`
}

// UpstreamSite is a quota page source.
type UpstreamSite struct {
	Key           string            `yaml:"key" json:"key"`
	Type          string            `yaml:"type" json:"type"`
	Label         string            `yaml:"label" json:"label"`
	Enabled       bool              `yaml:"enabled" json:"enabled"`
	KeySource     string            `yaml:"keySource" json:"keySource"`
	APIKey        string            `yaml:"apiKey" json:"apiKey"`
	ProfileSuffix string            `yaml:"profileSuffix" json:"profileSuffix"`
	MemberKey     string            `yaml:"memberKey" json:"memberKey"`
	BaseURL       string            `yaml:"baseUrl" json:"baseUrl"`
	Extra         map[string]string `yaml:"extra" json:"extra"`
}

// PointSettings configures the points billing system.
type PointSettings struct {
	DefaultPeriod    string  `yaml:"defaultPeriod" json:"defaultPeriod"`
	AllowSelfSelect  bool    `yaml:"allowSelfSelect" json:"allowSelfSelect"`
	CacheReadFactor  float64 `yaml:"cacheReadFactor" json:"cacheReadFactor"`
	CacheWriteFactor float64 `yaml:"cacheWriteFactor" json:"cacheWriteFactor"`
}

// PointBudget is a member's points budget.
type PointBudget struct {
	Enabled       bool    `yaml:"enabled" json:"enabled"`
	BudgetPoints  int64   `yaml:"budgetPoints" json:"budgetPoints"`
	Period        string  `yaml:"period" json:"period"`
	StartsAt      string  `yaml:"startsAt" json:"startsAt"`
	Note          string  `yaml:"note" json:"note"`
	BillingFactor float64 `yaml:"billingFactor" json:"billingFactor"`
}

// ProfilePointLimit limits points spend inside one profile.
type ProfilePointLimit struct {
	Total *PointCap            `yaml:"total" json:"total"`
	Users map[string]*PointCap `yaml:"users" json:"users"`
}

// PointCap is a points cap for a period.
type PointCap struct {
	Enabled  bool    `yaml:"enabled" json:"enabled"`
	Points   float64 `yaml:"points" json:"points"`
	Period   string  `yaml:"period" json:"period"`
	StartsAt string  `yaml:"startsAt" json:"startsAt"`
}

// AutoMigrateEnabled reports whether startup migrations should run (default yes).
func (c *Config) AutoMigrateEnabled() bool {
	return c.Database.AutoMigrate == nil || *c.Database.AutoMigrate
}

// ImageBridgeConfig maps unsupported images to a vision model.
type ImageBridgeConfig struct {
	Profile string `yaml:"profile" json:"profile"`
	Model   string `yaml:"model" json:"model"`
}

// Default returns a configuration with all defaults applied and no profiles.
func Default() *Config {
	c := &Config{Version: 1, Port: 6789}
	c.applyDefaults()
	return c
}

func (c *Config) applyDefaults() {
	if c.Server.Listen == "" {
		if c.Port > 0 {
			c.Server.Listen = fmt.Sprintf(":%d", c.Port)
		} else {
			c.Server.Listen = ":6789"
		}
	}
	if c.Port == 0 {
		if p, err := parseListenPort(c.Server.Listen); err == nil {
			c.Port = p
		}
	}
	if c.Server.ReadHeaderTimeoutSeconds <= 0 {
		c.Server.ReadHeaderTimeoutSeconds = 10
	}
	if c.Server.IdleTimeoutSeconds <= 0 {
		c.Server.IdleTimeoutSeconds = 120
	}
	if c.Server.ShutdownTimeoutSeconds <= 0 {
		c.Server.ShutdownTimeoutSeconds = 15
	}
	if c.Server.MaxRequestBodyMB <= 0 {
		c.Server.MaxRequestBodyMB = 50
	}

	if c.Database.Driver == "" {
		c.Database.Driver = "sqlite"
	}
	if c.Database.Driver == "sqlite" && c.Database.DSN == "" {
		c.Database.DSN = "cc-team.db"
	}
	if c.Database.MaxOpenConns <= 0 {
		if c.Database.Driver == "sqlite" {
			c.Database.MaxOpenConns = 4
		} else {
			c.Database.MaxOpenConns = 20
		}
	}
	if c.Database.MaxIdleConns <= 0 {
		c.Database.MaxIdleConns = c.Database.MaxOpenConns / 2
	}
	if c.Database.ConnMaxLifetimeSecs <= 0 {
		c.Database.ConnMaxLifetimeSecs = 1800
	}

	if c.State.Driver == "" {
		if c.Redis.URL != "" {
			c.State.Driver = "redis"
		} else {
			c.State.Driver = "memory"
		}
	}
	if c.Redis.Prefix == "" {
		c.Redis.Prefix = "cc-team"
	}
	if c.Redis.TimeoutMS <= 0 {
		c.Redis.TimeoutMS = 1000
	}

	if c.Blob.Driver == "" {
		if c.Blob.S3.Bucket != "" {
			c.Blob.Driver = "s3"
		} else {
			c.Blob.Driver = "fs"
		}
	}
	if c.Blob.FSDir == "" {
		c.Blob.FSDir = "blobs"
	}

	if c.Admin.Username == "" {
		c.Admin.Username = "admin"
	}
	if c.Admin.SessionTTLHours <= 0 {
		c.Admin.SessionTTLHours = 168
	}
	if c.Admin.CookieSecure == "" {
		c.Admin.CookieSecure = "auto"
	}

	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "json"
	}
	if c.Log.RequestSampleRate < 0 {
		c.Log.RequestSampleRate = 0
	}
	if c.Log.RequestSampleRate > 1 {
		c.Log.RequestSampleRate = 1
	}

	if c.Proxy.Timeout <= 0 {
		c.Proxy.Timeout = 180000
	}
	if c.Proxy.StreamTimeout <= 0 {
		c.Proxy.StreamTimeout = 600000
	}
	if c.Proxy.MaxRetries <= 0 {
		c.Proxy.MaxRetries = 3
	}
	if c.Proxy.RetryDelay <= 0 {
		c.Proxy.RetryDelay = 1000
	}
	if len(c.Proxy.RetryableStatusCodes) == 0 {
		c.Proxy.RetryableStatusCodes = []int{429, 502, 503, 504}
	}
	if c.Proxy.MaxConcurrentPerUser <= 0 {
		c.Proxy.MaxConcurrentPerUser = 5
	}
	if c.Proxy.RateLimitPerMinute <= 0 {
		c.Proxy.RateLimitPerMinute = 60
	}
	if c.Proxy.IPRateLimitPerMinute <= 0 {
		c.Proxy.IPRateLimitPerMinute = 120
	}
	if c.Proxy.CircuitBreakerFailures <= 0 {
		c.Proxy.CircuitBreakerFailures = 5
	}
	if c.Proxy.CircuitBreakerCooldown <= 0 {
		c.Proxy.CircuitBreakerCooldown = 30000
	}
	if c.Proxy.RateLimitFallbackSeconds <= 0 {
		c.Proxy.RateLimitFallbackSeconds = 120
	}
	if c.Proxy.StreamIdleTimeout <= 0 {
		c.Proxy.StreamIdleTimeout = 120000
	}
	if c.Proxy.StickySessionTTLSeconds <= 0 {
		c.Proxy.StickySessionTTLSeconds = 300
	}
	if c.Proxy.UploadBudgetAttempts <= 0 {
		c.Proxy.UploadBudgetAttempts = 8
	}
	if c.Proxy.UploadBudgetBytesMult <= 0 {
		c.Proxy.UploadBudgetBytesMult = 4
	}
	if c.Proxy.UploadBudgetMinBytes <= 0 {
		c.Proxy.UploadBudgetMinBytes = 8 << 20
	}

	if c.PointSettings.DefaultPeriod == "" {
		c.PointSettings.DefaultPeriod = "month"
	}
	if c.PointSettings.CacheReadFactor == 0 {
		c.PointSettings.CacheReadFactor = 0.1
	}
	if c.PointSettings.CacheWriteFactor == 0 {
		c.PointSettings.CacheWriteFactor = 0.01
	}
	if c.CheckIn.MinTokens == 0 && c.CheckIn.MaxTokens == 0 {
		c.CheckIn.MinTokens, c.CheckIn.MaxTokens = 10000, 100000
	}
	if c.CheckIn.PointMinPoints == 0 && c.CheckIn.PointMaxPoints == 0 {
		c.CheckIn.PointMinPoints, c.CheckIn.PointMaxPoints = 10, 50
	}
	if c.QuotaRequest.WeeklyLimit <= 0 {
		c.QuotaRequest.WeeklyLimit = 3
	}

	if c.CodeReview.MaxParallelJobs <= 0 {
		c.CodeReview.MaxParallelJobs = 2
	}
	if c.CodeReview.MaxParallelJobs > 8 {
		c.CodeReview.MaxParallelJobs = 8
	}
	if c.CodeReview.DefaultTimeoutMinutes <= 0 {
		c.CodeReview.DefaultTimeoutMinutes = 30
	}
	if c.CodeReview.DefaultConcurrency <= 0 {
		c.CodeReview.DefaultConcurrency = 4
	}
	if c.CodeReview.DefaultEffort == "" {
		c.CodeReview.DefaultEffort = "medium"
	}
	if c.CodeReview.DefaultMaxTokensBudget <= 0 {
		c.CodeReview.DefaultMaxTokensBudget = 8000000
	}
	if c.CodeReview.ColdStartCommits <= 0 {
		c.CodeReview.ColdStartCommits = 10
	}
	if c.CodeReview.RunRetentionDays <= 0 {
		c.CodeReview.RunRetentionDays = 90
	}
	if c.CodeReview.KeepRunsPerRepo <= 0 {
		c.CodeReview.KeepRunsPerRepo = 50
	}
	if c.CodeReview.NotifyOn == "" {
		c.CodeReview.NotifyOn = "always"
	}
	if c.CodeReview.PerRepoDiskLimitMB <= 0 {
		c.CodeReview.PerRepoDiskLimitMB = 2048
	}

	if c.UpstreamQuota.AutoRefreshMinutes <= 0 {
		c.UpstreamQuota.AutoRefreshMinutes = 5
	}
	if c.UpstreamQuota.CacheSeconds <= 0 {
		c.UpstreamQuota.CacheSeconds = 60
	}
	if c.UpstreamQuota.TimeoutMS <= 0 {
		c.UpstreamQuota.TimeoutMS = 10000
	}

	for name, p := range c.Profiles {
		if p == nil {
			continue
		}
		p.Name = name
		if p.Suffix == "" {
			p.Suffix = name
		}
		if p.Protocol == "" {
			p.Protocol = ProtocolAnthropic
		}
		if p.ResponsesPath == "" {
			p.ResponsesPath = "/v1/responses"
		}
		if p.PeakQuotaRate == 0 {
			p.PeakQuotaRate = 1
		}
		if p.OffPeakQuotaRate == 0 {
			p.OffPeakQuotaRate = 1
		}
		if p.PointsBillingFactor == 0 {
			p.PointsBillingFactor = 1
		}
		for k, u := range p.Users {
			if u == nil {
				continue
			}
			// 空白真实 Key 表示该成员不能调用此方案；绝不能用虚拟 Key 冒充
			// 上游真实 Key（旧版 Node 的明确语义）。
			if strings.TrimSpace(u.Key) == "" || strings.TrimSpace(u.Key) == k {
				u.Key = ""
			}
		}
	}
	c.ReportDefaults()
	c.SmartRoutingDefaults()
	if c.BudgetAlerts.CheckIntervalMinutes <= 0 {
		c.BudgetAlerts.CheckIntervalMinutes = 15
	}
	if len(c.BudgetAlerts.Thresholds) == 0 {
		c.BudgetAlerts.Thresholds = []int{80, 100, 120}
	}
	if c.BudgetAlerts.AnomalyMultiplier <= 0 {
		c.BudgetAlerts.AnomalyMultiplier = 3
	}
	if c.BudgetAlerts.AnomalyMinTokens <= 0 {
		c.BudgetAlerts.AnomalyMinTokens = 500000
	}
	for i := range c.BudgetAlerts.Rules {
		r := &c.BudgetAlerts.Rules[i]
		if r.Period == "" {
			r.Period = "month"
		}
		if r.Scope == "" {
			r.Scope = "member"
		}
	}

}

func parseListenPort(listen string) (int, error) {
	idx := strings.LastIndex(listen, ":")
	if idx < 0 || idx == len(listen)-1 {
		return 0, fmt.Errorf("invalid listen %q", listen)
	}
	return strconv.Atoi(listen[idx+1:])
}

// Load reads a YAML or JSON configuration file, applies defaults, environment
// overrides and validation. An empty path returns validated defaults; a missing
// explicit path is an error.
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config %s: %w", path, err)
		}
		c = &Config{}
		if err := yaml.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	c.applyDefaults()
	c.applyEnv()
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) applyEnv() {
	if v := os.Getenv("CC_LISTEN"); v != "" {
		c.Server.Listen = v
		if p, err := parseListenPort(v); err == nil {
			c.Port = p
		}
	}
	if v := os.Getenv("CC_PORT"); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			c.Port = p
			c.Server.Listen = fmt.Sprintf(":%d", p)
		}
	}
	if v := os.Getenv("CC_ADMIN_PASSWORD"); v != "" {
		c.DashboardPassword = v
	}
	if v := os.Getenv("CC_DB_DRIVER"); v != "" {
		c.Database.Driver = v
	}
	if v := os.Getenv("CC_DB_DSN"); v != "" {
		c.Database.DSN = v
	}
	if v := os.Getenv("CC_REDIS_URL"); v != "" {
		c.Redis.URL = v
	}
	if v := os.Getenv("CC_STATE_DRIVER"); v != "" {
		c.State.Driver = v
	}
	if v := os.Getenv("CC_BLOB_DRIVER"); v != "" {
		c.Blob.Driver = v
	}
	if v := os.Getenv("CC_BLOB_FS_DIR"); v != "" {
		c.Blob.FSDir = v
	}
	if v := os.Getenv("CC_BLOB_S3_ENDPOINT"); v != "" {
		c.Blob.S3.Endpoint = v
	}
	if v := os.Getenv("CC_BLOB_S3_BUCKET"); v != "" {
		c.Blob.S3.Bucket = v
	}
	if v := os.Getenv("CC_BLOB_S3_ACCESS_KEY"); v != "" {
		c.Blob.S3.AccessKeyID = v
	}
	if v := os.Getenv("CC_BLOB_S3_SECRET_KEY"); v != "" {
		c.Blob.S3.SecretAccessKey = v
	}
	if v := os.Getenv("CC_BLOB_S3_REGION"); v != "" {
		c.Blob.S3.Region = v
	}
	if v := os.Getenv("CC_BLOB_S3_FORCE_PATH_STYLE"); v == "1" || strings.EqualFold(v, "true") {
		c.Blob.S3.ForcePathStyle = true
	}
	if v := os.Getenv("CC_ADMIN_USERNAME"); v != "" {
		c.Admin.Username = v
	}
	if v := os.Getenv("CC_PROXY_RESPONSE_GZIP"); v != "" {
		on := v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
		c.Proxy.ResponseGzip = &on
	}
	if v := os.Getenv("CC_LOG_LEVEL"); v != "" {
		c.Log.Level = v
	}
	if v := os.Getenv("CC_LOG_FORMAT"); v != "" {
		c.Log.Format = v
	}
	if v := os.Getenv("CC_LOG_REQUEST_SAMPLE_RATE"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			c.Log.RequestSampleRate = f
		}
	}
}

// Validate checks the invariant parts of the configuration.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.Server.Listen) == "" {
		return fmt.Errorf("server.listen must not be empty")
	}
	switch c.Database.Driver {
	case "postgres", "mysql", "sqlite":
	default:
		return fmt.Errorf("database.driver must be postgres|mysql|sqlite, got %q", c.Database.Driver)
	}
	if c.Database.DSN == "" {
		return fmt.Errorf("database.dsn is required for driver %q", c.Database.Driver)
	}
	switch c.State.Driver {
	case "", "memory", "redis":
	default:
		return fmt.Errorf("state.driver must be memory|redis, got %q", c.State.Driver)
	}
	if c.State.Driver == "redis" && c.Redis.URL == "" {
		return fmt.Errorf("state.driver=redis requires redis.url")
	}
	switch c.Blob.Driver {
	case "", "fs", "s3", "memory":
	default:
		return fmt.Errorf("blob.driver must be fs|s3|memory, got %q", c.Blob.Driver)
	}
	seenSuffixes := map[string]string{}
	for name, p := range c.Profiles {
		if p == nil {
			return fmt.Errorf("profile %q is null", name)
		}
		if p.Protocol != ProtocolAnthropic && p.Protocol != ProtocolResponses {
			return fmt.Errorf("profile %q: protocol must be anthropic|responses, got %q", name, p.Protocol)
		}
		if p.Suffix == "" {
			return fmt.Errorf("profile %q: suffix is required", name)
		}
		if other, ok := seenSuffixes[p.Suffix]; ok {
			return fmt.Errorf("profile suffix %q used by both %q and %q", p.Suffix, other, name)
		}
		seenSuffixes[p.Suffix] = name
		if p.Upstream == "" {
			return fmt.Errorf("profile %q: upstream is required", name)
		}
	}
	return nil
}

// Save writes the configuration atomically as YAML.
func Save(path string, c *Config) error {
	if path == "" {
		return fmt.Errorf("config path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	if err := os.WriteFile(tmp, raw, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		// Fall back to in-place write for mounts that deny rename (matches the
		// legacy EBUSY/EXDEV behaviour).
		if werr := os.WriteFile(path, raw, mode); werr != nil {
			return fmt.Errorf("rename failed: %v; in-place write failed: %w", err, werr)
		}
		_ = os.Remove(tmp)
	}
	return nil
}

// Clone returns a deep copy usable for immutable snapshots.
func (c *Config) Clone() *Config {
	raw, err := yaml.Marshal(c)
	if err != nil {
		return c
	}
	out := &Config{}
	if err := yaml.Unmarshal(raw, out); err != nil {
		return c
	}
	out.applyDefaults()
	return out
}

// ProfileBySuffix returns a profile by its URL suffix.
func (c *Config) ProfileBySuffix(suffix string) (*Profile, bool) {
	for _, p := range c.Profiles {
		if p != nil && p.Suffix == suffix {
			return p, true
		}
	}
	return nil, false
}

// ProfilesByProtocol returns profiles of one protocol in deterministic name order.
func (c *Config) ProfilesByProtocol(proto Protocol) []*Profile {
	out := make([]*Profile, 0, len(c.Profiles))
	for _, p := range c.Profiles {
		if p != nil && p.Protocol == proto {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// DefaultProfile returns the default profile for a protocol (isDefault=true),
// falling back to the configured default group's first member, then the first
// profile of the protocol.
func (c *Config) DefaultProfile(proto Protocol) (*Profile, bool) {
	var first *Profile
	for _, p := range c.ProfilesByProtocol(proto) {
		if p.IsDefault {
			return p, true
		}
		if first == nil {
			first = p
		}
	}
	group := c.DefaultProfileGroup
	if proto == ProtocolResponses && len(c.ResponsesProfileGroup) > 0 {
		group = c.ResponsesProfileGroup
	}
	for _, name := range group {
		if p := c.Profiles[name]; p != nil && p.Protocol == proto {
			return p, true
		}
	}
	if first != nil {
		return first, true
	}
	return nil, false
}

// IsSuperUser reports whether the virtual key belongs to a super user.
func (c *Config) IsSuperUser(virtualKey string) bool {
	u := c.Users[virtualKey]
	return u != nil && u.SuperUser && !u.Disabled
}

// ProfileUserFor returns the per-profile credential for a member.
func (p *Profile) ProfileUserFor(key string) (*ProfileUser, bool) {
	u, ok := p.Users[key]
	return u, ok
}

// AccessibleProfiles returns profiles whose per-profile user map contains the
// key; super users can access every profile of the protocol group.
func (c *Config) AccessibleProfiles(key string, super bool, proto Protocol) []*Profile {
	var out []*Profile
	for _, p := range c.ProfilesByProtocol(proto) {
		if p.Users != nil {
			if u, ok := p.Users[key]; ok && u != nil && !u.Disabled && profileRealKey(key, u.Key) != "" {
				out = append(out, p)
				continue
			}
		}
		if super {
			out = append(out, p)
		}
	}
	return out
}

// profileRealKey returns a usable upstream credential; empty or virtual-KEY
// placeholders mean the member cannot call the profile.
func profileRealKey(userKey, key string) string {
	k := strings.TrimSpace(key)
	if k == "" || k == strings.TrimSpace(userKey) {
		return ""
	}
	return k
}

// MemberKeys returns all virtual keys known globally, sorted.
func (c *Config) MemberKeys() []string {
	keys := make([]string, 0, len(c.Users))
	for k := range c.Users {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ProfileNames returns profile names sorted.
func (c *Config) ProfileNames() []string {
	names := make([]string, 0, len(c.Profiles))
	for n := range c.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ReportConfig controls the scheduled weekly/monthly digest. Reports are built
// offline from pre-aggregated tables and pushed through the notifier.
type ReportConfig struct {
	Enabled    bool `yaml:"enabled" json:"enabled"`
	WeeklyDay  int  `yaml:"weeklyDay" json:"weeklyDay"`   // 1=Monday .. 7=Sunday
	WeeklyHour int  `yaml:"weeklyHour" json:"weeklyHour"` // Beijing hour 0-23
	MonthlyDay int  `yaml:"monthlyDay" json:"monthlyDay"`
}

// ReportDefaults normalises the scheduled report settings.
func (c *Config) ReportDefaults() bool {
	// A completely absent reports section gets sensible defaults, but an
	// operator-saved 00:00 must stay 00:00 (weeklyDay is always set on save).
	if !c.Reports.Enabled && c.Reports.WeeklyDay == 0 && c.Reports.MonthlyDay == 0 {
		c.Reports.WeeklyDay = 1
		c.Reports.WeeklyHour = 9
		c.Reports.MonthlyDay = 1
	}
	if c.Reports.WeeklyDay < 1 || c.Reports.WeeklyDay > 7 {
		c.Reports.WeeklyDay = 1
	}
	if c.Reports.WeeklyHour < 0 || c.Reports.WeeklyHour > 23 {
		c.Reports.WeeklyHour = 9
	}
	if c.Reports.MonthlyDay < 1 || c.Reports.MonthlyDay > 28 {
		c.Reports.MonthlyDay = 1
	}
	return true
}

// SmartRoutingConfig controls least-latency routing v2. Scores are computed by
// the leader worker from in-process health counters; the gateway only reads a
// snapshot, so the request path stays allocation-free.
type SmartRoutingConfig struct {
	Mode          string  `yaml:"mode" json:"mode"` // off|observe|active
	WindowSeconds int     `yaml:"windowSeconds" json:"windowSeconds"`
	WeightLatency float64 `yaml:"weightLatency" json:"weightLatency"`
	WeightErrors  float64 `yaml:"weightErrors" json:"weightErrors"`
}

// SmartRoutingDefaults normalises smart routing settings.
func (c *Config) SmartRoutingDefaults() {
	if c.SmartRouting.Mode == "" {
		c.SmartRouting.Mode = "observe"
	}
	if c.SmartRouting.WindowSeconds < 10 || c.SmartRouting.WindowSeconds > 3600 {
		c.SmartRouting.WindowSeconds = 30
	}
	if c.SmartRouting.WeightLatency <= 0 {
		c.SmartRouting.WeightLatency = 1
	}
	if c.SmartRouting.WeightErrors <= 0 {
		c.SmartRouting.WeightErrors = 300
	}
}
