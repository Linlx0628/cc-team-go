// Package platform contains the shared process bootstrap.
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

// Main is the shared command-line bootstrap used by every entry point.
func Main(role Role) {
	var (
		configPath  string
		showVersion bool
	)
	flag.StringVar(&configPath, "config", "", "path to config file (JSON; empty = built-in defaults)")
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
	if err := Run(role, cfg); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", role, err)
		os.Exit(1)
	}
}

// Run starts the role's HTTP surface and blocks until SIGINT/SIGTERM.
func Run(role Role, cfg config.Config) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.Log.SlogLevel()}))
	logger.Info("starting",
		"role", string(role),
		"version", version.String(),
		"listen", cfg.Listen,
		"db_driver", cfg.Database.Driver,
	)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", healthHandler(role))

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	logger.Info("stopped")
	return nil
}

func healthHandler(role Role) http.HandlerFunc {
	started := time.Now()
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":         "ok",
			"role":           string(role),
			"version":        version.String(),
			"uptime_seconds": time.Since(started).Seconds(),
		})
	}
}
