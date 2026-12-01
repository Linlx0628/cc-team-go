// Package db provides the multi-database foundation: connection opening for
// the supported drivers, a small SQL dialect abstraction (placeholders,
// upserts, pagination) and versioned migration execution.
//
// The goal is one binary that serves PostgreSQL 18, MySQL 8 and SQLite
// depending only on configuration. Business packages are expected to depend on
// the Dialect rather than on a concrete engine.
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/config"

	// Driver registrations.
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Dialect captures the small set of engine differences the store depends on.
type Dialect struct {
	name string
}

// NewDialect builds a Dialect for name. Intended for tests and tools that
// need dialect-specific SQL without opening a database.
func NewDialect(name string) *Dialect { return &Dialect{name: name} }

// Name returns postgres, mysql or sqlite.
func (d *Dialect) Name() string { return d.name }

// Rebind converts a query written with '?' placeholders to the driver's
// placeholder style (numbered $1..$n for PostgreSQL; unchanged otherwise).
func (d *Dialect) Rebind(query string) string {
	if d.name != "postgres" {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 8)
	n := 0
	inSingle := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if ch == '\'' {
			inSingle = !inSingle
		}
		if ch == '?' && !inSingle {
			n++
			b.WriteByte('$')
			b.WriteString(fmt.Sprintf("%d", n))
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// Now returns a SQL expression for the current time in milliseconds.
func (d *Dialect) NowExpr() string {
	switch d.name {
	case "postgres":
		return "(EXTRACT(EPOCH FROM NOW()) * 1000)::BIGINT"
	case "mysql":
		return "CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)"
	default:
		return "CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)"
	}
}

// LimitOffset appends pagination clauses using the engine's syntax.
func (d *Dialect) LimitOffset(limit, offset int) string {
	if limit <= 0 {
		return ""
	}
	if d.name == "sqlite" && offset == 0 && limit < 0 {
		return " LIMIT -1"
	}
	return fmt.Sprintf(" LIMIT %d OFFSET %d", limit, offset)
}

// Open opens a connection pool for the configured driver and verifies it.
func Open(cfg config.DatabaseConfig) (*sql.DB, *Dialect, error) {
	var (
		driverName string
		dsn        string
		dialect    *Dialect
	)

	switch cfg.Driver {
	case "postgres":
		driverName, dsn = "pgx", cfg.DSN
		dialect = &Dialect{name: "postgres"}
	case "mysql":
		driverName, dsn = "mysql", cfg.DSN
		dialect = &Dialect{name: "mysql"}
	case "sqlite":
		driverName = "sqlite"
		dsn = sqliteDSN(cfg.DSN)
		dialect = &Dialect{name: "sqlite"}
	default:
		return nil, nil, fmt.Errorf("unsupported database driver %q", cfg.Driver)
	}

	sqlDB, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s: %w", cfg.Driver, err)
	}
	if cfg.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetimeSecs > 0 {
		sqlDB.SetConnMaxLifetime(time.Duration(cfg.ConnMaxLifetimeSecs) * time.Second)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, nil, fmt.Errorf("ping %s: %w", cfg.Driver, err)
	}
	return sqlDB, dialect, nil
}

func sqliteDSN(dsn string) string {
	if dsn == "" {
		dsn = "cc-team.db"
	}
	if strings.HasPrefix(dsn, "file:") {
		return dsn
	}
	pragmas := "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)"
	if dsn == ":memory:" {
		return "file::memory:?cache=shared" + strings.Replace(pragmas, "?", "&", 1)
	}
	return "file:" + dsn + pragmas
}

// Migrate applies every embedded migration for the dialect in lexical order,
// recording applied versions in schema_migrations. Each file runs in its own
// transaction where the engine supports transactional DDL.
func Migrate(ctx context.Context, sqlDB *sql.DB, d *Dialect, fsys fs.FS) error {
	if d == nil {
		return errors.New("nil dialect")
	}
	versions, err := migrationFiles(fsys, d.name)
	if err != nil {
		return err
	}
	if err := ensureMigrationsTable(ctx, sqlDB, d); err != nil {
		return err
	}
	applied, err := appliedVersions(ctx, sqlDB)
	if err != nil {
		return err
	}

	for _, v := range versions {
		if applied[v] {
			continue
		}
		raw, err := fs.ReadFile(fsys, path.Join(d.name, v))
		if err != nil {
			return fmt.Errorf("read migration %s: %w", v, err)
		}
		stmts := SplitStatements(string(raw))
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", v, err)
		}
		failed := false
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, d.Rebind(stmt)); err != nil {
				failed = true
				_ = tx.Rollback()
				return fmt.Errorf("migration %s: %w", v, err)
			}
		}
		if !failed {
			if _, err := tx.ExecContext(ctx, d.Rebind("INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)"), v, time.Now().UTC().Format(time.RFC3339)); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("record migration %s: %w", v, err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %s: %w", v, err)
		}
	}
	return nil
}

func migrationFiles(fsys fs.FS, dialect string) ([]string, error) {
	entries, err := fs.ReadDir(fsys, dialect)
	if err != nil {
		return nil, fmt.Errorf("read migrations dir %q: %w", dialect, err)
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		files = append(files, e.Name())
	}
	sort.Strings(files)
	return files, nil
}

func ensureMigrationsTable(ctx context.Context, sqlDB *sql.DB, d *Dialect) error {
	ddl := "CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)"
	if d.name == "mysql" {
		ddl = "CREATE TABLE IF NOT EXISTS schema_migrations (version VARCHAR(255) PRIMARY KEY, applied_at VARCHAR(64) NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4"
	}
	if _, err := sqlDB.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	return nil
}

func appliedVersions(ctx context.Context, sqlDB *sql.DB) (map[string]bool, error) {
	rows, err := sqlDB.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return nil, fmt.Errorf("read schema_migrations: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out[v] = true
	}
	return out, rows.Err()
}

// SplitStatements splits a SQL script into individual statements, honouring
// line comments, block comments and single/double-quoted strings. It is
// intentionally simple: the project's migrations avoid dollar-quoted bodies.
func SplitStatements(script string) []string {
	var (
		out      []string
		b        strings.Builder
		inSingle bool
		inDouble bool
		inLine   bool
		inBlock  bool
	)
	flush := func() {
		s := strings.TrimSpace(b.String())
		b.Reset()
		if s != "" {
			out = append(out, s)
		}
	}
	for i := 0; i < len(script); i++ {
		ch := script[i]
		if inLine {
			if ch == '\n' {
				inLine = false
				b.WriteByte(ch)
			}
			continue
		}
		if inBlock {
			if ch == '*' && i+1 < len(script) && script[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if inSingle {
			b.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		if inDouble {
			b.WriteByte(ch)
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		switch {
		case ch == '-' && i+1 < len(script) && script[i+1] == '-':
			inLine = true
			i++
			continue
		case ch == '/' && i+1 < len(script) && script[i+1] == '*':
			inBlock = true
			i++
			continue
		case ch == '\'':
			inSingle = true
			b.WriteByte(ch)
			continue
		case ch == '"':
			inDouble = true
			b.WriteByte(ch)
			continue
		case ch == ';':
			flush()
			continue
		default:
			b.WriteByte(ch)
		}
	}
	flush()
	return out
}
