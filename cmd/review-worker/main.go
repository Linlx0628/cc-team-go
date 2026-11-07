// Command review-worker is the standalone code-review worker: it owns the
// persistent review queue (code_review_runs), the git/OCR execution chain and
// the cursor state machine. The admin API only enqueues runs; this process
// claims and executes them, so several workers can share one database.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/platform"
	"cc-team-go/internal/review"
	"cc-team-go/internal/version"
	"cc-team-go/migrations"
)

func main() {
	configPath := flag.String("config", "", "config file path (YAML or JSON; empty uses built-in defaults)")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version.String())
		return
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatalf("load config: %v", err)
	}

	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		fatalf("open database: %v", err)
	}
	defer sqlDB.Close()

	migrateCtx, cancelMigrate := context.WithTimeout(context.Background(), 2*time.Minute)
	if err := db.Migrate(migrateCtx, sqlDB, dialect, migrations.FS); err != nil {
		cancelMigrate()
		fatalf("migrate database: %v", err)
	}
	cancelMigrate()

	serverPort := listenPort(cfg.Server.Listen)
	logger := platform.NewLogger(cfg)
	if !cfg.CodeReview.Enabled {
		logger.Warn("代码评审功能未启用:review-worker 仅提供 /health")
	}
	svc, err := review.New(review.Options{
		DB:           sqlDB,
		Dialect:      dialect,
		Config:       review.FromCodeReviewConfig(cfg.CodeReview, serverPort),
		ServerPort:   serverPort,
		Logger:       logger,
		TickInterval: tickInterval(),
	})
	if err != nil {
		fatalf("init review service: %v", err)
	}

	if err := platform.RunRole(cfg, platform.RoleReviewWorker, platform.Hooks{
		Background: svc.Run,
		Ready:      func() error { return nil },
	}); err != nil {
		fatalf("review-worker: %v", err)
	}
}

// tickInterval reads CODE_REVIEW_TICK_MS (old default 60000ms).
func tickInterval() time.Duration {
	const def = 60 * time.Second
	raw := os.Getenv("CODE_REVIEW_TICK_MS")
	if raw == "" {
		return def
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return def
	}
	if ms < 100 {
		ms = 100
	}
	return time.Duration(ms) * time.Millisecond
}

// listenPort extracts the port from [host]:port, defaulting to 6789 (old port).
func listenPort(listen string) int {
	if _, portStr, err := net.SplitHostPort(listen); err == nil {
		if p, err := strconv.Atoi(portStr); err == nil && p > 0 {
			return p
		}
	}
	return 6789
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
