package review

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
)

// Config is the runtime view of the old config.json `codeReview` section.
// It intentionally keeps the old camelCase JSON keys: the admin SPA and the
// existing config file are the source of truth until the Lead's
// config.CodeReviewConfig lands, at which point a JSON round-trip is enough.
type Config struct {
	Enabled         bool   `json:"enabled"`
	ReviewWorkerURL string `json:"reviewWorkerUrl,omitempty"` // new: address of the review worker pool
	OCRPath         string `json:"ocrPath"`
	OCRConfigMode   string `json:"ocrConfigMode"` // isolated | host
	WorkspaceDir    string `json:"workspaceDir"`

	PerRepoDiskLimitMB int `json:"perRepoDiskLimitMB"`
	MaxParallelJobs    int `json:"maxParallelJobs"`

	DefaultTimeoutMinutes    int    `json:"defaultTimeoutMinutes"`
	DefaultConcurrency       int    `json:"defaultConcurrency"`
	DefaultEffort            string `json:"defaultEffort"`
	DefaultMaxTokensBudget   int64  `json:"defaultMaxTokensBudget"`
	AutoResumeRounds         int    `json:"autoResumeRounds"`
	LLMRequestTimeoutSeconds int    `json:"llmRequestTimeoutSeconds"`
	ColdStartCommits         int    `json:"coldStartCommits"`
	DailyTokenBudget         int64  `json:"dailyTokenBudget"`

	RunRetentionDays int   `json:"runRetentionDays"`
	KeepRunsPerRepo  int   `json:"keepRunsPerRepo"`
	StoreComments    *bool `json:"storeComments"`

	NotifyOn               string `json:"notifyOn"` // always | failure | never
	WebhookSecret          string `json:"webhookSecret"`
	WebhookDebounceSeconds int    `json:"webhookDebounceSeconds"`
	NotifyCommitAuthor     *bool  `json:"notifyCommitAuthor"`
	NotifyMembers          *bool  `json:"notifyMembers"`

	ProviderKey      string `json:"providerKey"`
	ProviderProfile  string `json:"providerProfile"`
	ProviderName     string `json:"providerName"`
	ProviderURL      string `json:"providerUrl"`
	ProviderProtocol string `json:"providerProtocol"` // anthropic | openai-responses
	ProviderModel    string `json:"providerModel"`

	Background string   `json:"background"`
	Language   string   `json:"language"`
	Exclude    []string `json:"exclude"`

	APIKeys []string `json:"apiKeys"`
	Repos   []Repo   `json:"repos"`
}

// Repo is one configured repository (old sanitizeRepo output shape).
type Repo struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Source     string   `json:"source"` // local | remote
	URL        string   `json:"url"`
	LocalPath  string   `json:"localPath"`
	Branch     string   `json:"branch"`
	AuthType   string   `json:"authType"` // none | token | sshKey
	Credential string   `json:"credential"`
	Username   string   `json:"username"`
	Members    []string `json:"members"`

	Schedule  Schedule  `json:"schedule"`
	Overrides Overrides `json:"overrides"`

	Enabled     *bool `json:"enabled"`
	APITrigger  bool  `json:"apiTrigger"`
	PushTrigger bool  `json:"pushTrigger"`

	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// Schedule is the per-repo periodic review schedule.
type Schedule struct {
	Mode          string `json:"mode"` // off | interval | daily
	IntervalHours int    `json:"intervalHours"`
	At            string `json:"at"` // HH:MM Beijing time
	Weekdays      []int  `json:"weekdays"`
}

// Overrides are per-repo overrides; zero value means "inherit global".
type Overrides struct {
	Exclude          []string `json:"exclude"`
	Background       string   `json:"background"`
	TimeoutMinutes   int      `json:"timeoutMinutes"`
	ColdStartCommits int      `json:"coldStartCommits"`
}

// RepoEnabled reports whether a repo participates in scheduling/triggering.
func (r Repo) RepoEnabled() bool { return r.Enabled == nil || *r.Enabled }

// StoreCommentsOn mirrors old `cfg.storeComments !== false`.
func (c Config) StoreCommentsOn() bool { return c.StoreComments == nil || *c.StoreComments }

// NotifyCommitAuthorOn mirrors old `cfg.notifyCommitAuthor !== false`.
func (c Config) NotifyCommitAuthorOn() bool {
	return c.NotifyCommitAuthor == nil || *c.NotifyCommitAuthor
}

// NotifyMembersOn mirrors old `cfg.notifyMembers !== false`.
func (c Config) NotifyMembersOn() bool { return c.NotifyMembers == nil || *c.NotifyMembers }

// FindRepo finds a repo by id or name (old findRepo).
func (c Config) FindRepo(idOrName string) *Repo {
	for i := range c.Repos {
		if c.Repos[i].ID == idOrName || c.Repos[i].Name == idOrName {
			return &c.Repos[i]
		}
	}
	return nil
}

// RepoEffectiveBranch returns the branch to review for a run.
func (r Repo) RepoEffectiveBranch() string {
	if r.Branch != "" {
		return r.Branch
	}
	return "main"
}

// ---- raw (pointer) shapes: distinguish "absent" from "explicit zero" ----

type rawConfig struct {
	Enabled *bool `json:"enabled"`

	OCRPath       *string `json:"ocrPath"`
	OCRConfigMode *string `json:"ocrConfigMode"`
	WorkspaceDir  *string `json:"workspaceDir"`

	PerRepoDiskLimitMB *int `json:"perRepoDiskLimitMB"`
	MaxParallelJobs    *int `json:"maxParallelJobs"`

	DefaultTimeoutMinutes    *int    `json:"defaultTimeoutMinutes"`
	DefaultConcurrency       *int    `json:"defaultConcurrency"`
	DefaultEffort            *string `json:"defaultEffort"`
	DefaultMaxTokensBudget   *int64  `json:"defaultMaxTokensBudget"`
	AutoResumeRounds         *int    `json:"autoResumeRounds"`
	LLMRequestTimeoutSeconds *int    `json:"llmRequestTimeoutSeconds"`
	ColdStartCommits         *int    `json:"coldStartCommits"`
	DailyTokenBudget         *int64  `json:"dailyTokenBudget"`

	RunRetentionDays *int  `json:"runRetentionDays"`
	KeepRunsPerRepo  *int  `json:"keepRunsPerRepo"`
	StoreComments    *bool `json:"storeComments"`

	NotifyOn               *string `json:"notifyOn"`
	WebhookSecret          *string `json:"webhookSecret"`
	WebhookDebounceSeconds *int    `json:"webhookDebounceSeconds"`
	NotifyCommitAuthor     *bool   `json:"notifyCommitAuthor"`
	NotifyMembers          *bool   `json:"notifyMembers"`

	ProviderKey      *string `json:"providerKey"`
	ProviderProfile  *string `json:"providerProfile"`
	ProviderName     *string `json:"providerName"`
	ProviderURL      *string `json:"providerUrl"`
	ProviderProtocol *string `json:"providerProtocol"`
	ProviderModel    *string `json:"providerModel"`

	Background *string  `json:"background"`
	Language   *string  `json:"language"`
	Exclude    []string `json:"exclude"`

	APIKeys []string  `json:"apiKeys"`
	Repos   []rawRepo `json:"repos"`
}

type rawRepo struct {
	ID         *string  `json:"id"`
	Name       *string  `json:"name"`
	Source     *string  `json:"source"`
	URL        *string  `json:"url"`
	LocalPath  *string  `json:"localPath"`
	Branch     *string  `json:"branch"`
	AuthType   *string  `json:"authType"`
	Credential *string  `json:"credential"`
	Username   *string  `json:"username"`
	Members    []string `json:"members"`

	Schedule  *rawSchedule  `json:"schedule"`
	Overrides *rawOverrides `json:"overrides"`

	Enabled     *bool `json:"enabled"`
	APITrigger  *bool `json:"apiTrigger"`
	PushTrigger *bool `json:"pushTrigger"`

	CreatedAt *string `json:"createdAt"`
	UpdatedAt *string `json:"updatedAt"`
}

type rawSchedule struct {
	Mode          *string `json:"mode"`
	IntervalHours *int    `json:"intervalHours"`
	At            *string `json:"at"`
	Weekdays      []int   `json:"weekdays"`
}

type rawOverrides struct {
	Exclude          []string `json:"exclude"`
	Background       *string  `json:"background"`
	TimeoutMinutes   *int     `json:"timeoutMinutes"`
	ColdStartCommits *int     `json:"coldStartCommits"`
}

// ParseConfig parses a config.json document (full server config or the bare
// codeReview section) and applies the old sanitizer defaults/clamps.
// serverPort is used for the local provider URL fallback (old serverPort 6789).
func ParseConfig(data []byte, serverPort int) (Config, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return Config{}, fmt.Errorf("review: 解析评审配置失败: %w", err)
	}
	if raw, ok := top["codeReview"]; ok && len(raw) > 0 && string(raw) != "null" {
		data = raw
	}
	var rc rawConfig
	if err := json.Unmarshal(data, &rc); err != nil {
		return Config{}, fmt.Errorf("review: 解析评审配置失败: %w", err)
	}
	return rc.normalize(serverPort), nil
}

// NormalizeConfig fills defaults and clamps a programmatic Config. Fields whose
// zero value is meaningful (budgets, autoResumeRounds, llmRequestTimeoutSeconds)
// keep their zero; all others are defaulted. Prefer ParseConfig when reading JSON.
func NormalizeConfig(c Config, serverPort int) Config {
	rc := rawConfig{
		Enabled: &c.Enabled,
		OCRPath: &c.OCRPath, OCRConfigMode: &c.OCRConfigMode, WorkspaceDir: &c.WorkspaceDir,
		PerRepoDiskLimitMB: &c.PerRepoDiskLimitMB, MaxParallelJobs: &c.MaxParallelJobs,
		DefaultTimeoutMinutes: &c.DefaultTimeoutMinutes, DefaultConcurrency: &c.DefaultConcurrency,
		DefaultEffort: &c.DefaultEffort, DefaultMaxTokensBudget: &c.DefaultMaxTokensBudget,
		AutoResumeRounds: &c.AutoResumeRounds, LLMRequestTimeoutSeconds: &c.LLMRequestTimeoutSeconds,
		ColdStartCommits: &c.ColdStartCommits, DailyTokenBudget: &c.DailyTokenBudget,
		RunRetentionDays: &c.RunRetentionDays, KeepRunsPerRepo: &c.KeepRunsPerRepo,
		StoreComments: c.StoreComments, NotifyOn: &c.NotifyOn, WebhookSecret: &c.WebhookSecret,
		WebhookDebounceSeconds: &c.WebhookDebounceSeconds,
		NotifyCommitAuthor:     c.NotifyCommitAuthor, NotifyMembers: c.NotifyMembers,
		ProviderKey: &c.ProviderKey, ProviderProfile: &c.ProviderProfile,
		ProviderName: &c.ProviderName, ProviderURL: &c.ProviderURL,
		ProviderProtocol: &c.ProviderProtocol, ProviderModel: &c.ProviderModel,
		Background: &c.Background, Language: &c.Language, Exclude: c.Exclude,
		APIKeys: c.APIKeys,
	}
	for i := range c.Repos {
		r := c.Repos[i]
		rc.Repos = append(rc.Repos, rawRepo{
			ID: &r.ID, Name: &r.Name, Source: &r.Source, URL: &r.URL, LocalPath: &r.LocalPath,
			Branch: &r.Branch, AuthType: &r.AuthType, Credential: &r.Credential,
			Username: &r.Username, Members: r.Members,
			Schedule: &rawSchedule{Mode: &r.Schedule.Mode, IntervalHours: &r.Schedule.IntervalHours,
				At: &r.Schedule.At, Weekdays: r.Schedule.Weekdays},
			Overrides: &rawOverrides{Exclude: r.Overrides.Exclude,
				Background: &r.Overrides.Background, TimeoutMinutes: &r.Overrides.TimeoutMinutes,
				ColdStartCommits: &r.Overrides.ColdStartCommits},
			Enabled: r.Enabled, APITrigger: &r.APITrigger, PushTrigger: &r.PushTrigger,
			CreatedAt: &r.CreatedAt, UpdatedAt: &r.UpdatedAt,
		})
	}
	return rc.normalize(serverPort)
}

func (rc rawConfig) normalize(serverPort int) Config {
	if serverPort <= 0 {
		serverPort = 6789
	}
	c := Config{
		Enabled:       rc.Enabled != nil && *rc.Enabled,
		OCRPath:       trimMax(strOr(rc.OCRPath, ""), 500),
		OCRConfigMode: "isolated",
		WorkspaceDir:  trimMax(strOr(rc.WorkspaceDir, ""), 500),

		PerRepoDiskLimitMB: clampInt(intOr(rc.PerRepoDiskLimitMB, 2048), 64, 102400),
		MaxParallelJobs:    clampInt(intOr(rc.MaxParallelJobs, 2), 1, 4),

		DefaultTimeoutMinutes:    clampInt(intOr(rc.DefaultTimeoutMinutes, 30), 2, 240),
		DefaultConcurrency:       clampInt(intOr(rc.DefaultConcurrency, 4), 1, 32),
		DefaultEffort:            "high",
		DefaultMaxTokensBudget:   int64Or(rc.DefaultMaxTokensBudget, 8_000_000),
		AutoResumeRounds:         clampInt(intOr(rc.AutoResumeRounds, 2), 0, 10),
		LLMRequestTimeoutSeconds: clampInt(intOr(rc.LLMRequestTimeoutSeconds, 0), 0, 3600),
		ColdStartCommits:         clampInt(intOr(rc.ColdStartCommits, 10), 1, 500),
		DailyTokenBudget:         int64Or(rc.DailyTokenBudget, 50_000_000),

		RunRetentionDays: clampInt(intOr(rc.RunRetentionDays, 90), 1, 3650),
		KeepRunsPerRepo:  clampInt(intOr(rc.KeepRunsPerRepo, 50), 1, 1000),
		StoreComments:    rc.StoreComments,

		NotifyOn:               "always",
		WebhookSecret:          trimMax(strOr(rc.WebhookSecret, ""), 128),
		WebhookDebounceSeconds: clampInt(intOr(rc.WebhookDebounceSeconds, 300), 0, 3600),
		NotifyCommitAuthor:     rc.NotifyCommitAuthor,
		NotifyMembers:          rc.NotifyMembers,

		ProviderKey:      trimMax(strOr(rc.ProviderKey, ""), 500),
		ProviderProfile:  trimMax(strOr(rc.ProviderProfile, ""), 200),
		ProviderName:     trimMax(strOr(rc.ProviderName, "cc-team"), 64),
		ProviderURL:      trimMax(strOr(rc.ProviderURL, ""), 500),
		ProviderProtocol: "anthropic",
		ProviderModel:    trimMax(strOr(rc.ProviderModel, ""), 128),

		Background: trimMax(strOr(rc.Background, ""), 20000),
		Language:   "Simplified Chinese",
	}
	if v := rc.OCRConfigMode; v != nil && *v == "host" {
		c.OCRConfigMode = "host"
	}
	if v := rc.DefaultEffort; v != nil {
		switch *v {
		case "low", "medium", "high":
			c.DefaultEffort = *v
		}
	}
	if v := rc.NotifyOn; v != nil {
		switch *v {
		case "always", "failure", "never":
			c.NotifyOn = *v
		}
	}
	if v := rc.ProviderProtocol; v != nil && *v == "openai-responses" {
		c.ProviderProtocol = *v
	}
	if v := rc.ProviderName; v != nil && !providerNameRe.MatchString(c.ProviderName) {
		c.ProviderName = "cc-team"
	}
	if !localProviderURLRe.MatchString(c.ProviderURL) {
		c.ProviderURL = fmt.Sprintf("http://127.0.0.1:%d/v1", serverPort)
	}
	if v := rc.Language; v != nil && strings.TrimSpace(*v) != "" {
		c.Language = trimMax(strings.TrimSpace(*v), 40)
	}
	c.Exclude = sanitizeStringList(rc.Exclude, 500, 50)
	c.APIKeys = sanitizeStringList(rc.APIKeys, 200, 200)
	c.Repos = sanitizeRepos(rc.Repos)
	return c
}

var (
	providerNameRe     = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	localProviderURLRe = regexp.MustCompile(`^https?://(127\.0\.0\.1|localhost|\[::1\])(:\d+)?(/\S*)?$`)
	branchRe           = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,119}$`)
	repoURLRe          = regexp.MustCompile(`^(https://|ssh://|git@)[^\s"'\x60\\$]{3,500}$`)
	scheduleAtRe       = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
)

func sanitizeRepos(in []rawRepo) []Repo {
	out := make([]Repo, 0, len(in))
	seen := map[string]bool{}
	for _, rr := range in {
		r, ok := sanitizeRepo(rr)
		if !ok || seen[r.ID] {
			continue
		}
		seen[r.ID] = true
		out = append(out, r)
	}
	return out
}

func sanitizeRepo(rr rawRepo) (Repo, bool) {
	r := Repo{
		Source:   "local",
		Branch:   "main",
		AuthType: "none",
		Enabled:  boolPtr(true),
		Schedule: Schedule{Mode: "off", IntervalHours: 6, At: "03:00"},
	}
	if v := rr.Source; v != nil && *v == "remote" {
		r.Source = "remote"
	}
	if v := rr.URL; v != nil {
		r.URL = strings.TrimSpace(*v)
	}
	if v := rr.LocalPath; v != nil {
		r.LocalPath = strings.TrimSpace(*v)
	}
	if r.Source == "remote" {
		if !IsValidRepoURL(r.URL) {
			return Repo{}, false
		}
		r.LocalPath = ""
	} else {
		if !strings.HasPrefix(r.LocalPath, "/") || hasControlChars(r.LocalPath) {
			return Repo{}, false
		}
		r.URL = ""
	}
	if v := rr.Branch; v != nil {
		b := strings.TrimSpace(*v)
		if b != "" {
			if !branchRe.MatchString(b) {
				return Repo{}, false
			}
			r.Branch = b
		}
	}
	if v := rr.AuthType; v != nil {
		switch *v {
		case "token", "sshKey":
			r.AuthType = *v
		}
	}
	if v := rr.Credential; v != nil {
		r.Credential = strings.TrimSpace(*v)
	}
	if v := rr.Username; v != nil {
		r.Username = strings.TrimSpace(*v)
	}
	r.Members = sanitizeStringList(rr.Members, 128, 200)
	if v := rr.ID; v != nil {
		r.ID = strings.TrimSpace(*v)
	}
	if !repoIDRe.MatchString(r.ID) {
		r.ID = randomRepoID()
	}
	if v := rr.Name; v != nil {
		r.Name = trimMax(strings.TrimSpace(*v), 64)
	}
	if r.Name == "" {
		r.Name = "仓库-" + r.ID
	}
	if rr.Enabled != nil {
		r.Enabled = boolPtr(*rr.Enabled)
	}
	r.APITrigger = rr.APITrigger != nil && *rr.APITrigger
	r.PushTrigger = rr.PushTrigger != nil && *rr.PushTrigger
	if s := rr.Schedule; s != nil {
		if s.Mode != nil {
			switch *s.Mode {
			case "off", "interval", "daily":
				r.Schedule.Mode = *s.Mode
			}
		}
		if s.IntervalHours != nil {
			r.Schedule.IntervalHours = clampInt(*s.IntervalHours, 1, 168)
		}
		if s.At != nil && scheduleAtRe.MatchString(*s.At) {
			r.Schedule.At = *s.At
		}
		if len(s.Weekdays) > 0 {
			seen := map[int]bool{}
			for _, d := range s.Weekdays {
				if d >= 1 && d <= 7 && !seen[d] {
					seen[d] = true
					r.Schedule.Weekdays = append(r.Schedule.Weekdays, d)
				}
			}
		}
	}
	if o := rr.Overrides; o != nil {
		if o.Exclude != nil {
			r.Overrides.Exclude = sanitizeStringList(o.Exclude, 500, 50)
		}
		if o.Background != nil {
			r.Overrides.Background = trimMax(strings.TrimSpace(*o.Background), 20000)
		}
		if o.TimeoutMinutes != nil && *o.TimeoutMinutes > 0 {
			r.Overrides.TimeoutMinutes = clampInt(*o.TimeoutMinutes, 2, 240)
		}
		if o.ColdStartCommits != nil && *o.ColdStartCommits > 0 {
			r.Overrides.ColdStartCommits = clampInt(*o.ColdStartCommits, 1, 500)
		}
	}
	if v := rr.CreatedAt; v != nil {
		r.CreatedAt = trimMax(*v, 40)
	}
	if v := rr.UpdatedAt; v != nil {
		r.UpdatedAt = trimMax(*v, 40)
	}
	return r, true
}

var repoIDRe = regexp.MustCompile(`^[0-9a-f]{8}$`)

func randomRepoID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "00000000"
	}
	return hex.EncodeToString(b[:])
}

// Validate rejects a config the worker cannot run with.
func (c Config) Validate() error {
	if c.MaxParallelJobs < 1 {
		return fmt.Errorf("review: maxParallelJobs 必须在 1..4")
	}
	for _, r := range c.Repos {
		if !repoIDRe.MatchString(r.ID) {
			return fmt.Errorf("review: 仓库 id 不合法: %q", r.ID)
		}
		if r.Source == "remote" && !IsValidRepoURL(r.URL) {
			return fmt.Errorf("review: 仓库 %s 的 URL 不合法", r.Name)
		}
		if r.Source == "local" && !strings.HasPrefix(r.LocalPath, "/") {
			return fmt.Errorf("review: 仓库 %s 的本地路径必须是绝对路径", r.Name)
		}
	}
	return nil
}

// IsValidRepoURL mirrors the old REPO_URL_RE + leading-dash guard.
func IsValidRepoURL(u string) bool {
	if strings.HasPrefix(u, "-") || !repoURLRe.MatchString(u) {
		return false
	}
	return !hasControlChars(u)
}

// IsValidBranch reports whether b can be used as a git branch argument.
func IsValidBranch(b string) bool { return branchRe.MatchString(b) }

// IsValidCommit reports whether s is a 7..40 lowercase hex commit id.
func IsValidCommit(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// clampColdStart mirrors old clampColdStart (10 default, 1..500).
func clampColdStart(n int) int {
	if n <= 0 {
		return 10
	}
	return clampInt(n, 1, 500)
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func sanitizeStringList(in []string, maxLen, maxItems int) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, s := range in {
		s = trimMax(strings.TrimSpace(s), maxLen)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) >= maxItems {
			break
		}
	}
	return out
}

func trimMax(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	// Trim on a rune boundary so UTF-8 stays valid.
	cut := max
	for cut > 0 && !utf8Start(s[cut]) {
		cut--
	}
	return s[:cut]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

func strOr(p *string, def string) string {
	if p == nil {
		return def
	}
	return *p
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func int64Or(p *int64, def int64) int64 {
	if p == nil {
		return def
	}
	return *p
}

func clampInt(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func clampInt64(v, min, max int64) int64 {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func boolPtr(b bool) *bool { return &b }

// Workspace layout helpers -------------------------------------------------

// Workspace is the on-disk layout under workspaceDir. Old layout kept repos/,
// runs/, inputs/, ocr-home/, tmp/; distributed mode additionally scopes the
// internal dirs per worker (see WorkerScopedWorkspace).
type Workspace struct {
	Root string
}

func (w Workspace) ReposDir() string   { return path.Join(w.Root, "repos") }
func (w Workspace) RunsDir() string    { return path.Join(w.Root, "runs") }
func (w Workspace) InputsDir() string  { return path.Join(w.Root, "inputs") }
func (w Workspace) OCRHomeDir() string { return path.Join(w.Root, "ocr-home") }
func (w Workspace) TmpDir() string     { return path.Join(w.Root, "tmp") }

func (w Workspace) RepoDir(id string) (string, error) {
	cleanID := path.Clean("/" + id)
	if cleanID != "/"+id || id == "" || strings.Contains(id, "..") {
		return "", fmt.Errorf("review: 仓库目录越出工作区")
	}
	dir := path.Join(w.ReposDir(), id)
	resolved := path.Clean(dir)
	if !strings.HasPrefix(resolved, path.Clean(w.ReposDir())+"/") {
		return "", fmt.Errorf("review: 仓库目录越出工作区")
	}
	return resolved, nil
}
