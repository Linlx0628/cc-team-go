// Package platform contains the shared process bootstrap used by every entry
// point (all-in-one, gateway, admin, worker, review-worker).
package platform

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/version"
)

// Role identifies which process role a binary entry point runs.
type Role string

const (
	// RoleAll runs every role in a single process (lite deployment).
	RoleAll Role = "cc-team"
	// RoleGateway serves the data plane (/v1/*).
	RoleGateway Role = "gateway"
	// RoleAdmin serves the control plane (/api/*).
	RoleAdmin Role = "admin"
	// RoleWorker runs background accounting/aggregation jobs.
	RoleWorker Role = "worker"
	// RoleReviewWorker consumes code-review jobs.
	RoleReviewWorker Role = "review-worker"
)

// Hooks let a role attach long-running background work and readiness checks to
// the shared lifecycle. Background runs in its own goroutine and must return
// when ctx is cancelled; the process waits for it during graceful shutdown.
type Hooks struct {
	// Mount registers the role's application routes. It runs after the shared
	// /health endpoint is registered and before the server starts.
	Mount      func(mux *http.ServeMux)
	Background func(ctx context.Context) error
	Ready      func() error
	// Wrap optionally wraps the final handler (access logs, trace, etc.).
	Wrap func(http.Handler) http.Handler
}

// Main is the shared command-line bootstrap used by every entry point.
func Main(role Role) {
	var (
		configPath  string
		showVersion bool
	)
	flag.StringVar(&configPath, "config", "", "path to config file (YAML or JSON; empty = built-in defaults)")
	flag.BoolVar(&showVersion, "version", false, "print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Println(version.String())
		return
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: load config: %v\n", role, err)
		os.Exit(1)
	}
	if err := RunRole(cfg, role, Hooks{}); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", role, err)
		os.Exit(1)
	}
}

// Run is a convenience wrapper for running a role without extra hooks.
func Run(role Role, cfg *config.Config) error {
	return RunRole(cfg, role, Hooks{})
}

// RunRole starts the role's HTTP surface (and optional background work) and
// blocks until SIGINT/SIGTERM or a fatal server error.
func RunRole(cfg *config.Config, role Role, hooks Hooks) error {
	logger := NewLogger(cfg)
	logger.Info("starting",
		"role", string(role),
		"version", version.String(),
		"listen", cfg.Server.Listen,
		"db_driver", cfg.Database.Driver,
		"state_driver", cfg.State.Driver,
	)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var bgWG sync.WaitGroup
	if hooks.Background != nil {
		bgWG.Add(1)
		go func() {
			defer bgWG.Done()
			if err := hooks.Background(ctx); err != nil && !errors.Is(err, context.Canceled) {
				logger.Error("background role stopped with error", "err", err)
			}
		}()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", healthHandler(role, hooks))
	if hooks.Mount != nil {
		hooks.Mount(mux)
	}

	var handler http.Handler = mux
	if hooks.Wrap != nil {
		handler = hooks.Wrap(handler)
	}
	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           handler,
		ReadHeaderTimeout: time.Duration(cfg.Server.ReadHeaderTimeoutSeconds) * time.Second,
		IdleTimeout:       time.Duration(cfg.Server.IdleTimeoutSeconds) * time.Second,
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			stop()
			bgWG.Wait()
			return fmt.Errorf("http server: %w", err)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}

	shutdownTimeout := time.Duration(cfg.Server.ShutdownTimeoutSeconds) * time.Second
	if shutdownTimeout <= 0 {
		shutdownTimeout = 15 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		stop()
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	stop()

	done := make(chan struct{})
	go func() { bgWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-shutdownCtx.Done():
		logger.Warn("background work did not stop before shutdown timeout")
	}

	logger.Info("stopped")
	return nil
}

// NewLogger builds the process logger from configuration.
func NewLogger(cfg *config.Config) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.Log.SlogLevel()}
	if cfg.Log.Format == "text" {
		return slog.New(slog.NewTextHandler(os.Stdout, opts))
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, opts))
}

func healthHandler(role Role, hooks Hooks) http.HandlerFunc {
	started := time.Now()
	return func(w http.ResponseWriter, r *http.Request) {
		status := "ok"
		code := http.StatusOK
		ready := true
		if hooks.Ready != nil {
			if err := hooks.Ready(); err != nil {
				status, code, ready = "degraded", http.StatusServiceUnavailable, false
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         status,
			"ready":          ready,
			"role":           string(role),
			"version":        version.String(),
			"uptime_seconds": time.Since(started).Seconds(),
			"time":           time.Now().UTC().Format(time.RFC3339),
		})
	}
}
