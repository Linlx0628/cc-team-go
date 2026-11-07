package review

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Dialect is the minimal SQL dialect surface the review store needs. It is
// satisfied by *db.Dialect from internal/db (and by test stubs).
type Dialect interface {
	// Rebind rewrites '?' placeholders for the engine (numbered for PostgreSQL).
	Rebind(query string) string
	// Name returns postgres, mysql or sqlite.
	Name() string
}

// Notifier receives review events (run finished / failure / disk full). The
// admin-api implements it on top of the notification outbox; the worker only
// depends on this narrow interface so it can run without the admin plane.
type Notifier interface {
	Notify(ctx context.Context, ev Event)
}

// EventKind classifies a notification event.
type EventKind string

const (
	EventRun      EventKind = "run"
	EventFailure  EventKind = "failure"
	EventDiskFull EventKind = "disk_full"
	EventBudget   EventKind = "budget"
)

// Event is one notification payload. The shape mirrors the old notifyReview
// call sites; the admin-api decides channels/recipients.
type Event struct {
	Kind    EventKind `json:"kind"`
	Repo    Repo      `json:"repo"`
	RunID   int64     `json:"runId"`
	Status  Status    `json:"status"`
	Report  *Report   `json:"-"`
	Author  Author    `json:"author"`
	Branch  string    `json:"branch"`
	Mode    string    `json:"mode"`
	To      string    `json:"to"`
	Message string    `json:"message,omitempty"`
	AtMs    int64     `json:"atMs"`
}

// Options configures a Service.
type Options struct {
	// DB is the shared database handle (required).
	DB *sql.DB
	// Dialect selects SQL rewriting rules (required).
	Dialect Dialect
	// Config is the review configuration section. ServerPort feeds the default
	// provider URL fallback (old behavior used the admin port).
	Config     Config
	ServerPort int
	// Logger defaults to a text logger writing to stderr.
	Logger *slog.Logger
	// Notifier is optional.
	Notifier Notifier
	// Now overrides the clock (tests).
	Now func() time.Time
	// LeaseDuration is the job lease TTL; defaults to 5 minutes.
	LeaseDuration time.Duration
	// TickInterval is the poll cadence; defaults to 60s (CODE_REVIEW_TICK_MS).
	TickInterval time.Duration
	// StandardDir overrides the embedded review standard (tests/dep-injection).
	StandardDir string
}

// Service is the code-review subsystem: queue consumer, execution chain and the
// admin-facing operations (enqueue/cancel/list/resolve/dismiss/status/tick).
type Service struct {
	db      *sql.DB
	dialect Dialect
	logger  *slog.Logger
	notify  Notifier
	now     func() time.Time

	mu  sync.RWMutex
	cfg Config

	workspace Workspace
	std       *Standard
	lease     time.Duration
	tick      time.Duration

	busyMu   sync.Mutex
	repoBusy map[string]bool
	active   map[int64]bool // runID -> executing in this process

	maintMu      sync.Mutex
	lastPruneDay string

	rateMu    sync.Mutex
	triggerAt map[string]time.Time
}

// New builds a Service and prepares the workspace and review standard.
func New(opts Options) (*Service, error) {
	if opts.DB == nil {
		return nil, errors.New("review: 需要数据库连接")
	}
	if opts.Dialect == nil {
		return nil, errors.New("review: 需要数据库方言")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	cfg := NormalizeConfig(opts.Config, opts.ServerPort)
	ws := Workspace{Root: cfg.WorkspaceDir}
	if ws.Root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("review: 无法确定工作目录: %w", err)
		}
		ws.Root = filepath.Join(cwd, "code-review-workspaces")
	}
	std, err := LoadStandard(opts.StandardDir)
	if err != nil {
		return nil, err
	}
	lease := opts.LeaseDuration
	if lease <= 0 {
		lease = 5 * time.Minute
	}
	tick := opts.TickInterval
	if tick <= 0 {
		tick = 60 * time.Second
	}
	s := &Service{
		db:        opts.DB,
		dialect:   opts.Dialect,
		logger:    logger,
		notify:    opts.Notifier,
		now:       nowFn,
		cfg:       cfg,
		workspace: ws,
		std:       std,
		lease:     lease,
		tick:      tick,
		repoBusy:  map[string]bool{},
		active:    map[int64]bool{},
		triggerAt: map[string]time.Time{},
	}
	if err := s.prepareWorkspace(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) prepareWorkspace() error {
	for _, dir := range []string{
		s.workspace.Root, s.workspace.ReposDir(), s.workspace.RunsDir(), s.workspace.InputsDir(), s.workspace.OCRHomeDir(), s.workspace.TmpDir(),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("review: 创建工作区目录 %s: %w", dir, err)
		}
	}
	return nil
}

// Config returns the current configuration snapshot.
func (s *Service) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// UpdateConfig swaps the configuration (admin-api calls this after saving).
func (s *Service) UpdateConfig(cfg Config, serverPort int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = NormalizeConfig(cfg, serverPort)
}

// Workspace exposes the workspace layout (read-only use).
func (s *Service) Workspace() Workspace { return s.workspace }

// TickInterval returns the worker poll cadence.
func (s *Service) TickInterval() time.Duration { return s.tick }

// Logger returns the service logger.
func (s *Service) Logger() *slog.Logger { return s.logger }

// nowTime is the service clock.
func (s *Service) nowTime() time.Time { return s.now() }

// isoTime formats a timestamp exactly like the old JS Date#toISOString.
func isoTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// beijingDayStart returns the instant of 00:00 Beijing time for t's Beijing day.
func beijingDayStart(t time.Time) time.Time {
	bj := t.UTC().Add(8 * time.Hour)
	y, m, d := bj.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC).Add(-8 * time.Hour)
}

// beijingParts returns the Beijing date (YYYY-MM-DD) and weekday (1=Mon..7=Sun).
func beijingParts(t time.Time) (string, int) {
	bj := t.UTC().Add(8 * time.Hour)
	day := bj.Format("2006-01-02")
	wd := int(bj.Weekday()) // Sunday=0
	if wd == 0 {
		wd = 7
	}
	return day, wd
}

// TodayTokens sums the token usage of runs created since Beijing midnight.
func (s *Service) TodayTokens(ctx context.Context) (int64, error) {
	dayStart := isoTime(beijingDayStart(s.nowTime()))
	row := s.queryRow(ctx,
		`SELECT COALESCE(SUM(input_tokens + output_tokens), 0) FROM code_review_runs WHERE created_at >= ?`,
		dayStart)
	var total int64
	if err := row.Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

// BudgetExhausted reports whether the daily token budget is used up (0=unlimited).
func (s *Service) BudgetExhausted(ctx context.Context) bool {
	cfg := s.Config()
	if cfg.DailyTokenBudget <= 0 {
		return false
	}
	total, err := s.TodayTokens(ctx)
	if err != nil {
		s.logger.Warn("统计当日 token 用量失败", "err", err)
		return false
	}
	return total >= cfg.DailyTokenBudget
}

// sql helpers ---------------------------------------------------------------

func (s *Service) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.dialect.Rebind(q), args...)
}

func (s *Service) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, s.dialect.Rebind(q), args...)
}

func (s *Service) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, s.dialect.Rebind(q), args...)
}

func (s *Service) begin(ctx context.Context) (*sql.Tx, error) {
	return s.db.BeginTx(ctx, nil)
}

// quoteIdent quotes a column name for the active dialect. Lowercase identifiers
// quoted in any style still resolve to the same column on all three engines.
func (s *Service) quoteIdent(name string) string {
	if s.dialect.Name() == "mysql" {
		return "`" + name + "`"
	}
	return `"` + name + `"`
}

// placeholders renders "?" groups for n columns.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
