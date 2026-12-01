// Package app wires the process components together: configuration snapshot,
// database, accounting store, shared state, gateway, admin API, quota polling
// and the background job scheduler.
//
// The command entry points (cmd/cc-team, cmd/gateway, cmd/worker) stay thin so
// the wiring is exercised the same way in every role and in tests.
package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/admin"
	"cc-team-go/internal/auth"
	"cc-team-go/internal/blob"
	"cc-team-go/internal/budget"
	"cc-team-go/internal/concurrency"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/gateway"
	"cc-team-go/internal/httpcache"
	"cc-team-go/internal/httpgzip"
	"cc-team-go/internal/mcp"
	"cc-team-go/internal/member"
	"cc-team-go/internal/notifier"
	"cc-team-go/internal/observability"
	"cc-team-go/internal/platform"
	"cc-team-go/internal/policy"
	"cc-team-go/internal/production"
	"cc-team-go/internal/report"
	"cc-team-go/internal/review"
	"cc-team-go/internal/state"
	"cc-team-go/internal/store"
	"cc-team-go/internal/upstreamquota"
	"cc-team-go/internal/visionbridge"
	"cc-team-go/internal/worker"
	"cc-team-go/migrations"
)

// Options controls which components Boot builds.
type Options struct {
	// WithAdmin mounts the control-plane API and SPA.
	WithAdmin bool
	// WithJobs runs the leader-elected background scheduler (prune, quota tick).
	WithJobs bool
}

// App is a fully wired process. Fields are nil when the component was not
// requested; callers should not mutate them.
type App struct {
	Config  *config.Manager
	Blob    blob.Store
	DB      *sql.DB
	Dialect *db.Dialect
	Store   *store.Store
	State   state.Store
	Auth    *auth.Manager
	Gateway *gateway.Gateway
	Admin   *admin.Server
	Member  *member.Server
	Quota   *upstreamquota.Service
	Review  *review.Service
	MCP     *mcp.Server
	Metrics *observability.Metrics
	Concur  *concurrency.Tracker
	Produce *production.Service
	Notify  *notifier.Notifier
	Budget  *budget.Manager
	Reports *report.Manager
	Vision  *visionbridge.Service
	Wiki    http.Handler
	Log     *slog.Logger

	opts Options
}

// Boot loads config, opens the database, runs migrations and builds the
// requested components. The caller owns Close.
func Boot(configPath string, opts Options) (*App, error) {
	// A mounted config path may not exist on a brand-new deployment. Seed a
	// default file so `-config` is immediately usable; env vars still apply.
	if configPath != "" {
		if _, statErr := os.Stat(configPath); errors.Is(statErr, os.ErrNotExist) {
			if err := config.Save(configPath, config.Default()); err != nil {
				return nil, errors.New("create config: " + err.Error())
			}
			fmt.Fprintf(os.Stderr, "created default config: %s\n", configPath)
		}
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, errors.New("load config: " + err.Error())
	}
	mgr := config.NewManager(configPath, cfg)
	log := platform.NewLogger(cfg)
	if configPath == "" {
		log.Warn("config path is empty: configuration changes are in-memory only and will be lost on restart; start with -config <file>")
	}

	a := &App{
		Metrics: &observability.Metrics{}, Config: mgr, Log: log}

	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		return nil, errors.New("open database: " + err.Error())
	}
	a.DB, a.Dialect = sqlDB, dialect
	a.Concur = concurrency.New(sqlDB, dialect, log)
	a.Produce, err = production.New(production.Deps{DB: sqlDB, Dialect: dialect, Config: mgr, Logger: log})
	if err != nil {
		sqlDB.Close()
		return nil, errors.New("build production: " + err.Error())
	}

	if cfg.AutoMigrateEnabled() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := db.Migrate(ctx, sqlDB, dialect, migrations.FS); err != nil {
			sqlDB.Close()
			return nil, errors.New("migrate database: " + err.Error())
		}
	}

	a.Store = store.New(sqlDB, dialect)
	a.Store.Logf = func(format string, args ...any) { log.Warn("store: "+format, args...) }

	st, err := state.New(cfg)
	if err != nil {
		sqlDB.Close()
		return nil, errors.New("state store: " + err.Error())
	}
	a.State = st

	a.Auth = auth.NewManager(sqlDB, dialect, mgr)
	if err := a.Auth.Bootstrap(context.Background()); err != nil {
		sqlDB.Close()
		return nil, errors.New("bootstrap auth: " + err.Error())
	}

	a.Notify = notifier.New(func() config.NotifierConfig { return mgr.Current().Notifier }, st, log)
	a.Budget = &budget.Manager{Store: a.Store, Config: mgr, Notifier: a.Notify, Log: log}
	a.Reports = &report.Manager{Store: a.Store, Config: mgr, Notifier: a.Notify, State: st, Log: log}
	if store, err := blob.New(mgr.Current()); err == nil {
		a.Blob = store
	} else {
		log.Warn("blob storage disabled", "err", err)
	}
	a.Quota = upstreamquota.New(upstreamquota.Deps{
		HTTPClient: &http.Client{},
		Config:     func() *config.Config { return mgr.Current() },
		Logger:     log,
	})

	// 预热上游额度快照：冷启动时首次查询需要访问各平台，放到后台避免首个页面长时间等待。
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if _, err := a.Quota.Snapshot(ctx); err != nil {
			log.Warn("upstream quota warmup", "err", err)
		}
	}()

	eng := policy.New(func() *config.Config { return mgr.Current() }, a.Store, log)
	a.Vision = visionbridge.New(func() *config.Config { return mgr.Current() }, sqlDB, a.Dialect, log)
	if dir := resolveWikiDir(); dir != "" {
		a.Wiki = newWikiHandler(dir)
	}
	prefCache := gateway.NewPreferredCache(a.Store, 2*time.Second)
	gw, err := gateway.New(func() *config.Config { return mgr.Current() }, gateway.Deps{
		Recorder:      usageRecorder{st: a.Store},
		ErrorRecorder: errorRecorder{st: a.Store},
		Logger:        log,
		State:         st,
		Policy:        eng,
		RateSelector:  eng,
		Concurrency:   a.Concur,
		Production:    productionObserver{svc: a.Produce},
		VisionBridge:  a.Vision,
		OnUpstream:    a.Metrics.IncUpstream,
		Preferred:     prefCache,
	})
	if err != nil {
		sqlDB.Close()
		return nil, errors.New("build gateway: " + err.Error())
	}
	a.Gateway = gw
	// Warm the upstream request-gzip probes in the background so the first
	// real user request already knows whether compression is safe.
	gw.WarmUpstreamGzipProbes()

	port := listenPort(cfg.Server.Listen)
	rev, err := review.New(review.Options{
		DB:         sqlDB,
		Dialect:    dialect,
		Config:     review.FromCodeReviewConfig(cfg.CodeReview, port),
		ServerPort: port,
		Logger:     log,
		Notifier:   reviewNotifier{n: a.Notify},
	})
	if err != nil {
		sqlDB.Close()
		return nil, errors.New("build review service: " + err.Error())
	}
	a.Review = rev

	if opts.WithAdmin {
		srv, err := admin.New(admin.Options{
			Config:      mgr,
			DB:          sqlDB,
			Dialect:     dialect,
			Blob:        a.Blob,
			Auth:        a.Auth,
			Logger:      log,
			Review:      a.Review,
			Store:       a.Store,
			Notifier:    a.Notify,
			Runtime:     a.Gateway,
			Concurrency: a.Concur,
			State:       st,
			Diagnostics: func() ([]byte, error) { return json.Marshal(a.Gateway.DiagnosticsSnapshot()) },
			Budget:      a.Budget,
			Reports:     a.Reports,
			Gateway:     a.Gateway,
		})
		if err != nil {
			sqlDB.Close()
			return nil, errors.New("build admin server: " + err.Error())
		}
		a.Admin = srv
		a.Member = member.New(member.Options{
			Config:              mgr,
			Store:               a.Store,
			Logger:              log,
			InvalidatePreferred: prefCache.Invalidate,
		})
	}
	if a.Admin != nil && a.Member != nil {
		wikiDir := os.Getenv("CC_WIKI_DIR")
		if wikiDir == "" {
			wikiDir = "wiki"
		}
		mcpSrv, mcpErr := mcp.New(mcp.Options{
			Config:  a.Config,
			Member:  a.Member.Handler(),
			Admin:   a.Admin.Handler(),
			WikiDir: wikiDir,
			Logger:  log,
		})
		if mcpErr != nil {
			sqlDB.Close()
			return nil, errors.New("build mcp server: " + mcpErr.Error())
		}
		a.MCP = mcpSrv
	}

	a.opts = opts
	return a, nil
}

// Hooks returns the platform hooks for the requested role.
func (a *App) Hooks() platform.Hooks {
	return platform.Hooks{
		Wrap: func(next http.Handler) http.Handler {
			logged := accessLog(next, a.Log, a.Config.Current().Log.RequestSampleRate)
			// 百炼控制台授权回调落在根路径（?state=），必须在路由/静态服务之前认领。
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if a.Admin != nil && a.Admin.TryConsoleLoginCallback(w, r) {
					return
				}
				logged.ServeHTTP(w, r)
			})
		},
		Mount: func(mux *http.ServeMux) {
			// 数据面同样计数，便于用 /metrics 观察出网字节、错误率与在途请求（Recorder 支持 Flush，SSE 不受影响）。
			mux.Handle("/v1/", a.Metrics.Middleware(a.Gateway.Handler())) // keep raw: SSE flush/WS hijack must pass through
			if a.Admin == nil && a.Member == nil {
				return
			}
			// The member API and the admin API share /api/*; ServeMux forbids
			// registering the same pattern twice, so each gets its own mux and
			// the member-owned paths are dispatched first (legacy semantics:
			// member endpoints always identify the caller with a virtual key).
			memberMux := http.NewServeMux()
			if a.Member != nil {
				a.Member.Register(memberMux)
			}
			adminMux := http.NewServeMux()
			if a.Admin != nil {
				a.Admin.Register(adminMux)
			}
			memberHandler := httpgzip.Middleware(httpcache.Middleware(memberMux))
			adminHandler := httpgzip.Middleware(httpcache.Middleware(adminMux))
			mux.HandleFunc("/metrics", a.Metrics.TextHandler)
			mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
				if err := a.Hooks().Ready(); err != nil {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"status":"unready","error":"database unavailable"}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"ready"}`))
			})
			mux.Handle("/", a.Metrics.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/wiki" {
					http.Redirect(w, r, "/wiki/", http.StatusMovedPermanently)
					return
				}
				if strings.HasPrefix(r.URL.Path, "/wiki/") && a.Wiki != nil {
					a.Wiki.ServeHTTP(w, r)
					return
				}
				if a.MCP != nil && r.URL.Path == "/mcp" {
					a.MCP.ServeHTTP(w, r)
					return
				}
				if gatewayOwns(r.URL.Path) {
					a.Gateway.Handler().ServeHTTP(w, r)
					return
				}
				if a.memberOwns(r) {
					memberHandler.ServeHTTP(w, r)
					return
				}
				adminHandler.ServeHTTP(w, r)
			})))
		},
		Ready: func() error {
			if a.DB == nil {
				return nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			return a.DB.PingContext(ctx)
		},
		Background: a.runBackground,
	}
}

// memberOwns reports whether a request belongs to the member API mux. The two
// surfaces share /api/*; a virtual key (or ?mine=1 on quota requests) selects
// the member handler, mirroring the legacy server's dispatch.
func (a *App) memberOwns(r *http.Request) bool {
	if a.Member == nil {
		return false
	}
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/api/my-"):
		return true
	case path == "/api/checkin" || strings.HasPrefix(path, "/api/checkin/"):
		return true
	case path == "/api/quota-request" || path == "/api/quota-request/status":
		return true
	case path == "/api/production/me":
		return true
	case path == "/api/quota-requests":
		key := auth.ExtractVirtualKey(r)
		if key != "" {
			_, ok := a.Config.Current().Users[key]
			return ok
		}
		return r.URL.Query().Get("mine") == "1"
	}
	return false
}

func (a *App) runBackground(ctx context.Context) error {
	a.Store.Start(ctx)
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := a.Store.Shutdown(shutdownCtx); err != nil {
			a.Log.Warn("store shutdown failed", "error", err)
		}
	}()

	go func() { _ = a.Concur.Run(ctx) }()

	if !a.shouldRunJobs() {
		<-ctx.Done()
		return nil
	}

	var lastBudgetRun time.Time
	jobs := []worker.Job{

		{
			Name:     "prune",
			Interval: time.Hour,
			Timeout:  5 * time.Minute,
			Run: func(jobCtx context.Context) error {
				_, _, err := a.Store.PruneIfNeeded(jobCtx, time.Now())
				return err
			},
		},
		{
			Name:     "production-alerts",
			Interval: time.Minute,
			Timeout:  time.Minute,
			Run: func(jobCtx context.Context) error {
				if !a.Config.Current().ProductionTracking.Enabled {
					return nil
				}
				alerts, err := a.Produce.ScanAlerts(jobCtx)
				if err != nil {
					return err
				}
				if len(alerts) > 0 {
					a.Log.Info("production alerts", "count", len(alerts))
				}
				return nil
			},
		},
		{
			Name:     "budget-alerts",
			Interval: time.Minute,
			Timeout:  2 * time.Minute,
			Run: func(jobCtx context.Context) error {
				cfg := a.Config.Current().BudgetAlerts
				if !cfg.Enabled && !cfg.AnomalyEnabled {
					return nil
				}
				interval := time.Duration(cfg.CheckIntervalMinutes) * time.Minute
				if interval <= 0 {
					interval = 15 * time.Minute
				}
				if !lastBudgetRun.IsZero() && time.Since(lastBudgetRun) < interval {
					return nil
				}
				res := a.Budget.Evaluate(jobCtx)
				lastBudgetRun = time.Now()
				if res.Created > 0 || len(res.Problems) > 0 {
					a.Log.Info("budget evaluation", "checked", res.Checked, "created", res.Created, "notified", res.Notified, "problems", len(res.Problems))
				}
				return nil
			},
		},
		{
			Name:     "reports",
			Interval: time.Minute,
			Timeout:  2 * time.Minute,
			Run: func(jobCtx context.Context) error {
				cfg := a.Config.Current().Reports
				if !cfg.Enabled || a.Reports == nil {
					return nil
				}
				now := time.Now()
				for _, kind := range []string{"weekly", "monthly"} {
					if !report.Due(cfg, kind, now) {
						continue
					}
					if _, err := a.Reports.Run(jobCtx, kind, false); err != nil {
						a.Log.Warn("report send failed", "kind", kind, "err", err)
					}
				}
				return nil
			},
		},
		{
			Name:     "smart-routing",
			Interval: 30 * time.Second,
			Timeout:  10 * time.Second,
			Run: func(jobCtx context.Context) error {
				cfg := a.Config.Current().SmartRouting
				if cfg.Mode == "off" || a.Gateway == nil {
					return nil
				}
				a.Gateway.CollectScores(cfg.WeightLatency, cfg.WeightErrors)
				return nil
			},
		},
		{
			Name:     "upstream-quota",
			Interval: time.Minute,
			Timeout:  2 * time.Minute,
			Run: func(jobCtx context.Context) error {
				_, err := a.Quota.Tick(jobCtx)
				return err
			},
		},
	}
	if a.Review != nil && a.Config.Current().CodeReview.Enabled {
		jobs = append(jobs, worker.Job{
			Name:     "code-review",
			Interval: a.Review.TickInterval(),
			Timeout:  2 * time.Minute,
			Run: func(jobCtx context.Context) error {
				_, err := a.Review.Tick(jobCtx)
				return err
			},
		})
	}
	sched := worker.New(a.State, a.Log, jobs...)
	return sched.Run(ctx)
}

func (a *App) shouldRunJobs() bool { return a.opts.WithJobs }

// listenPort extracts the numeric port from a listen address ("127.0.0.1:6789"
// or ":6789"); zero means the platform default.
func listenPort(listen string) int {
	if listen == "" {
		return 0
	}
	_, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return 0
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return port
}

// Close flushes accounting and closes shared resources.
// gatewayOwns reports paths owned by the data plane that are not under /v1/
// (the legacy /{suffix}/v1/messages|responses|models entry points).
func gatewayOwns(path string) bool {
	if path == "/v1" || strings.HasPrefix(path, "/v1/") {
		return false // already served by the explicit /v1/ route
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) < 3 || parts[1] != "v1" {
		return false
	}
	switch parts[2] {
	case "messages", "responses", "models":
		return true
	}
	return false
}

func (a *App) Close() {
	if a.Store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = a.Store.Shutdown(ctx)
		cancel()
	}
	if a.State != nil {
		_ = a.State.Close()
	}
	if a.Blob != nil {
		_ = a.Blob.Close()
	}
	if a.DB != nil {
		_ = a.DB.Close()
	}
}
