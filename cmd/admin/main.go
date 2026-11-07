// Command admin runs the control-plane role: the administrator API, the SPA
// hosting surface and the session-backed login flow.
//
// It replaces the shared platform.Main bootstrap so it can open the database,
// run migrations and mount the admin routes through platform.Hooks.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"cc-team-go/internal/admin"
	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/notifier"
	"cc-team-go/internal/platform"
	"cc-team-go/internal/store"
	"cc-team-go/migrations"
)

func main() {
	configPath := flag.String("config", "", "path to config file (YAML or JSON; empty = built-in defaults)")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("load config: %v", err)
	}

	cfgMgr := config.NewManager(*configPath, cfg)
	logger := platform.NewLogger(cfg)
	ctx := context.Background()

	sqlDB, dialect, err := db.Open(cfg.Database)
	if err != nil {
		fatal("open database: %v", err)
	}
	defer sqlDB.Close()

	if cfg.Database.AutoMigrate {
		if err := db.Migrate(ctx, sqlDB, dialect, migrations.FS); err != nil {
			fatal("migrate database: %v", err)
		}
	}

	authMgr := auth.NewManager(sqlDB, dialect, cfgMgr)
	if err := authMgr.Bootstrap(ctx); err != nil {
		fatal("bootstrap auth: %v", err)
	}

	st := store.New(sqlDB, dialect)
	notifierSvc := notifier.New(func() config.NotifierConfig { return cfgMgr.Current().Notifier }, nil, logger)

	srv, err := admin.New(admin.Options{
		Config:   cfgMgr,
		DB:       sqlDB,
		Dialect:  dialect,
		Auth:     authMgr,
		Logger:   logger,
		Store:    st,
		Notifier: notifierSvc,
	})
	if err != nil {
		fatal("build admin server: %v", err)
	}

	if err := platform.RunRole(cfg, platform.RoleAdmin, platform.Hooks{Mount: srv.Register}); err != nil {
		fatal("run admin role: %v", err)
	}
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "admin: "+format+"\n", args...)
	os.Exit(1)
}
