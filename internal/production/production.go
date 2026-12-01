// Package production ports token-monitor's production-quality analysis
// (production.mjs, 1034 lines) and the /api/production/* management endpoints:
// tool-event ingestion, member quality metrics (net lines, failure/rewrite
// rates, verification density, tokens per line), project attribution from file
// paths, idle-burn/error-loop/burst alerts, equivalent cost estimation and the
// self-contained Chinese period report.
//
// The gateway is not wired to Ingest yet (same state as the old server when the
// port started); ExtractEvents + Ingest are the stable interface for it.
package production

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
)

// Default alert thresholds (legacy DEFAULT_ALERTS contract).
const (
	DefaultIdleHourTokens           int64 = 100000
	DefaultLoopWindowMinutes              = 10
	DefaultLoopCount                      = 5
	DefaultBurstWindowMinutes             = 30
	DefaultBurstMinEdits                  = 10
	DefaultBurstFailRate                  = 0.5
	DefaultCooldownMinutes                = 30
	DefaultErrorLoopCooldownMinutes       = 60
	DefaultIdleEpisodeTTLMinutes          = 120
	DefaultRetentionDays                  = 90
	DefaultScanLimit                      = 5000
)

// DocExts are extensions that do not count as source output (legacy DOC_EXTS).
var DocExts = []string{"md", "markdown", "txt", "rst", "adoc"}

// DefaultFileTools are the built-in file-modifying tools (legacy FILE_TOOL_SET).
var DefaultFileTools = []string{
	"edit", "multiedit", "write", "write_file", "notebookedit", "notebook_edit", "apply_patch",
}

// ShellTools are command-running tools (legacy SHELL_TOOL_SET).
var ShellTools = []string{
	"bash", "exec_command", "pwsh", "powershell", "shell", "write_stdin", "local_shell", "unified_exec",
}

// Deps wires the production service.
type Deps struct {
	DB      *sql.DB
	Dialect *db.Dialect
	// Config is the live config manager (productionTracking + profiles). Nil is
	// tolerated for tests and for a service that only serves seeded data.
	Config *config.Manager
	Logger *slog.Logger
	// Now overrides the clock; defaults to biztime.Now.
	Now func() time.Time
}

// Service is the production-quality analysis service.
type Service struct {
	db  *sql.DB
	d   *db.Dialect
	cfg *config.Manager
	log *slog.Logger
	now func() time.Time

	mu             sync.Mutex
	episodes       map[string]*idleEpisode
	cooldown       map[string]time.Time
	settings       *Settings
	settingsLoaded bool

	obsMu      sync.Mutex
	obsCursors map[string]int
}

// dayExpr returns a portable Beijing-date expression for a TEXT UTC timestamp
// column. SQLite has date(); PostgreSQL needs a cast; MySQL needs STR_TO_DATE
// because the stored value is RFC3339 (T/Z), which DATE_ADD does not parse.
func (s *Service) dayExpr() string {
	switch s.d.Name() {
	case "postgres":
		return "to_char((time::timestamptz) AT TIME ZONE 'Asia/Shanghai', 'YYYY-MM-DD')"
	case "mysql":
		return "DATE_FORMAT(DATE_ADD(STR_TO_DATE(SUBSTRING(time,1,19), '%Y-%m-%dT%H:%i:%s'), INTERVAL 8 HOUR), '%Y-%m-%d')"
	default:
		return "date(time, '+8 hours')"
	}
}

type idleEpisode struct {
	hour     string
	lastSeen time.Time
}

// New validates the dependencies and returns the service.
func New(deps Deps) (*Service, error) {
	if deps.DB == nil {
		return nil, fmt.Errorf("production: Deps.DB is required")
	}
	if deps.Dialect == nil {
		return nil, fmt.Errorf("production: Deps.Dialect is required")
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := deps.Now
	if now == nil {
		now = biztime.Now
	}
	return &Service{
		db:       deps.DB,
		d:        deps.Dialect,
		cfg:      deps.Config,
		log:      logger,
		now:      now,
		episodes: map[string]*idleEpisode{},
		cooldown: map[string]time.Time{},
	}, nil
}

// Now returns the service clock in Beijing time.
func (s *Service) Now() time.Time { return biztime.In(s.now()) }

// RangeFromTo expands the dashboard range selector (today|7d|30d) into
// inclusive Beijing dates; unknown values default to 7 days.
func RangeFromTo(rangeParam string, now time.Time) (from, to string) {
	today := biztime.Date(now)
	days := 7
	switch strings.ToLower(strings.TrimSpace(rangeParam)) {
	case "today":
		days = 1
	case "30d":
		days = 30
	case "7d", "":
		days = 7
	}
	start, err := biztime.ParseDate(today)
	if err != nil {
		return today, today
	}
	return biztime.Date(start.AddDate(0, 0, -(days - 1))), today
}

// utcBounds converts inclusive Beijing dates into the exclusive UTC RFC3339
// bounds used by tool_events.time indexes (portable across dialects).
func utcBounds(from, to string) (string, string, error) {
	start, err := biztime.ParseDate(from)
	if err != nil {
		return "", "", fmt.Errorf("invalid from date %q", from)
	}
	end, err := biztime.ParseDate(to)
	if err != nil {
		return "", "", fmt.Errorf("invalid to date %q", to)
	}
	return start.UTC().Format(time.RFC3339), end.AddDate(0, 0, 1).UTC().Format(time.RFC3339), nil
}

// FileTool is a custom file-tool definition persisted in settings.
type FileTool struct {
	Tool         string   `json:"tool"`
	FilePathKeys []string `json:"filePathKeys,omitempty"`
	AddKeys      []string `json:"addKeys,omitempty"`
	DelKeys      []string `json:"delKeys,omitempty"`
}

// Rate is one model's equivalent cost per million tokens (USD). Peak fields
// are optional: nil falls back to the base price, an explicit 0 is honoured.
type Rate struct {
	Input          float64  `json:"input"`
	Output         float64  `json:"output"`
	CacheWrite     float64  `json:"cacheWrite"`
	CacheRead      float64  `json:"cacheRead"`
	PeakInput      *float64 `json:"peakInput,omitempty"`
	PeakOutput     *float64 `json:"peakOutput,omitempty"`
	PeakCacheWrite *float64 `json:"peakCacheWrite,omitempty"`
	PeakCacheRead  *float64 `json:"peakCacheRead,omitempty"`
}

// DefaultCostRates are the legacy reference prices (USD per 1M tokens).
var DefaultCostRates = map[string]Rate{
	"claude-opus-4":   {Input: 15, Output: 75, CacheWrite: 18.75, CacheRead: 1.5},
	"claude-sonnet-4": {Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.3},
	"claude-haiku-4":  {Input: 1, Output: 5, CacheWrite: 1.25, CacheRead: 0.1},
	"claude-opus":     {Input: 15, Output: 75, CacheWrite: 18.75, CacheRead: 1.5},
	"claude-sonnet":   {Input: 3, Output: 15, CacheWrite: 3.75, CacheRead: 0.3},
	"claude-haiku":    {Input: 1, Output: 5, CacheWrite: 1.25, CacheRead: 0.1},
}

// Settings is the persisted production-tracking configuration.
type Settings struct {
	Enabled        bool            `json:"enabled"`
	StoreFilePaths bool            `json:"storeFilePaths"`
	FileTools      []FileTool      `json:"fileTools"`
	CostRates      map[string]Rate `json:"costRates"`
	Alerts         AlertThresholds `json:"alerts"`
}

// AlertThresholds reflects the legacy DEFAULT_ALERTS contract.
type AlertThresholds struct {
	IdleHourTokens           int64   `json:"idleHourTokens"`
	LoopWindowMinutes        int     `json:"loopWindowMinutes"`
	LoopCount                int     `json:"loopCount"`
	BurstWindowMinutes       int     `json:"burstWindowMinutes"`
	BurstMinEdits            int     `json:"burstMinEdits"`
	BurstFailRate            float64 `json:"burstFailRate"`
	CooldownMinutes          int     `json:"cooldownMinutes"`
	ErrorLoopCooldownMinutes int     `json:"errorLoopCooldownMinutes"`
	IdleEpisodeTTLMinutes    int     `json:"idleEpisodeTtlMinutes"`
}

// DefaultAlertThresholds returns the legacy defaults.
func DefaultAlertThresholds() AlertThresholds {
	return AlertThresholds{
		IdleHourTokens: DefaultIdleHourTokens, LoopWindowMinutes: DefaultLoopWindowMinutes,
		LoopCount: DefaultLoopCount, BurstWindowMinutes: DefaultBurstWindowMinutes,
		BurstMinEdits: DefaultBurstMinEdits, BurstFailRate: DefaultBurstFailRate,
		CooldownMinutes: DefaultCooldownMinutes, ErrorLoopCooldownMinutes: DefaultErrorLoopCooldownMinutes,
		IdleEpisodeTTLMinutes: DefaultIdleEpisodeTTLMinutes,
	}
}

const settingsMetaKey = "production.settings"

// Settings returns the effective tracking settings. productionTracking.enabled
// and storeFilePaths come from config.json; fileTools/costRates/alerts live in
// kv_meta because the config struct keeps them out of the typed surface.
func (s *Service) Settings(ctx context.Context) (Settings, error) {
	s.mu.Lock()
	if s.settingsLoaded && s.settings != nil {
		out := *s.settings
		s.mu.Unlock()
		return out, nil
	}
	s.mu.Unlock()

	out := Settings{
		Enabled:        true,
		StoreFilePaths: true,
		FileTools:      []FileTool{},
		CostRates:      cloneRates(DefaultCostRates),
		Alerts:         DefaultAlertThresholds(),
	}
	if s.cfg != nil {
		cfg := s.cfg.Current()
		out.Enabled = cfg.ProductionTracking.Enabled
		out.StoreFilePaths = cfg.ProductionTracking.StoreFilePaths
	}
	if raw, ok, err := s.getMeta(ctx, settingsMetaKey); err == nil && ok {
		var persisted struct {
			FileTools []FileTool       `json:"fileTools"`
			CostRates map[string]Rate  `json:"costRates"`
			Alerts    *AlertThresholds `json:"alerts"`
		}
		if json.Unmarshal([]byte(raw), &persisted) == nil {
			out.FileTools = persisted.FileTools
			if len(persisted.CostRates) > 0 {
				out.CostRates = cloneRates(persisted.CostRates)
			}
			if persisted.Alerts != nil {
				out.Alerts = *persisted.Alerts
			}
		}
	}
	s.mu.Lock()
	s.settings = &out
	s.settingsLoaded = true
	s.mu.Unlock()
	return out, nil
}

// SettingsPatch is the mutable subset of Settings (JSON-editable from the
// /api/production/settings endpoint).
type SettingsPatch struct {
	Enabled        *bool            `json:"enabled"`
	StoreFilePaths *bool            `json:"storeFilePaths"`
	FileTools      *[]FileTool      `json:"fileTools"`
	CostRates      *map[string]Rate `json:"costRates"`
}

// UpdateSettings validates and persists tracking settings, then reflects
// enabled/storeFilePaths into config.ProductionTracking via Config.Update.
func (s *Service) UpdateSettings(ctx context.Context, patch SettingsPatch) (Settings, error) {
	current, err := s.Settings(ctx)
	if err != nil {
		return Settings{}, err
	}
	next := current
	if patch.Enabled != nil {
		next.Enabled = *patch.Enabled
	}
	if patch.StoreFilePaths != nil {
		next.StoreFilePaths = *patch.StoreFilePaths
	}
	if patch.FileTools != nil {
		tools, verr := normalizeFileTools(*patch.FileTools)
		if verr != nil {
			return Settings{}, verr
		}
		next.FileTools = tools
	}
	if patch.CostRates != nil {
		rates := cloneRates(*patch.CostRates)
		for model, r := range rates {
			if strings.TrimSpace(model) == "" {
				return Settings{}, fmt.Errorf("模型名不能为空")
			}
			if r.Input < 0 || r.Output < 0 || r.CacheWrite < 0 || r.CacheRead < 0 {
				return Settings{}, fmt.Errorf("模型 %s 的牌价不能为负数", model)
			}
		}
		next.CostRates = rates
	}
	persisted := struct {
		FileTools []FileTool      `json:"fileTools"`
		CostRates map[string]Rate `json:"costRates"`
		Alerts    AlertThresholds `json:"alerts"`
	}{next.FileTools, next.CostRates, next.Alerts}
	raw, _ := json.Marshal(persisted)
	if err := s.setMeta(ctx, settingsMetaKey, string(raw)); err != nil {
		return Settings{}, err
	}
	if s.cfg != nil && (patch.Enabled != nil || patch.StoreFilePaths != nil) {
		if err := s.cfg.Update(ctx, func(c *config.Config) error {
			c.ProductionTracking.Enabled = next.Enabled
			c.ProductionTracking.StoreFilePaths = next.StoreFilePaths
			return nil
		}); err != nil {
			return Settings{}, err
		}
	}
	s.mu.Lock()
	s.settings = &next
	s.settingsLoaded = true
	s.mu.Unlock()
	return next, nil
}

// normalizeFileTools trims and validates custom tool definitions.
func normalizeFileTools(in []FileTool) ([]FileTool, error) {
	out := make([]FileTool, 0, len(in))
	seen := map[string]bool{}
	for _, t := range in {
		name := strings.TrimSpace(t.Tool)
		if name == "" {
			return nil, fmt.Errorf("fileTools[].tool 不能为空")
		}
		if !validToolName(name) {
			return nil, fmt.Errorf("fileTools[].tool 只能包含字母、数字、下划线: %s", name)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, FileTool{
			Tool:         name,
			FilePathKeys: cleanKeys(t.FilePathKeys),
			AddKeys:      cleanKeys(t.AddKeys),
			DelKeys:      cleanKeys(t.DelKeys),
		})
	}
	return out, nil
}

func cleanKeys(in []string) []string {
	out := make([]string, 0, len(in))
	for _, k := range in {
		k = strings.TrimSpace(k)
		if k != "" {
			out = append(out, k)
		}
	}
	return out
}

func validToolName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			continue
		}
		return false
	}
	return true
}

func cloneRates(in map[string]Rate) map[string]Rate {
	out := make(map[string]Rate, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// getMeta reads a kv_meta value.
func (s *Service) getMeta(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT value FROM kv_meta WHERE key = ?`), key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// setMeta upserts a kv_meta value in a portable way (UPDATE then INSERT).
func (s *Service) setMeta(ctx context.Context, key, value string) error {
	res, err := s.db.ExecContext(ctx, s.d.Rebind(`UPDATE kv_meta SET value = ? WHERE key = ?`), value, key)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
	_, err = s.db.ExecContext(ctx, s.d.Rebind(`INSERT INTO kv_meta (key, value) VALUES (?, ?)`), key, value)
	if err != nil && isUniqueViolation(err) {
		_, err = s.db.ExecContext(ctx, s.d.Rebind(`UPDATE kv_meta SET value = ? WHERE key = ?`), value, key)
	}
	return err
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate")
}
