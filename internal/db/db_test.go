package db

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"cc-team-go/internal/config"
	"cc-team-go/migrations"
)

func TestRebind(t *testing.T) {
	sqlite := &Dialect{name: "sqlite"}
	if got := sqlite.Rebind("SELECT * FROM t WHERE a = ? AND b = ?"); got != "SELECT * FROM t WHERE a = ? AND b = ?" {
		t.Fatalf("sqlite rebind = %q", got)
	}
	pg := &Dialect{name: "postgres"}
	want := "SELECT * FROM t WHERE a = $1 AND b = $2 AND c = '$3'"
	if got := pg.Rebind("SELECT * FROM t WHERE a = ? AND b = ? AND c = '$3'"); got != want {
		t.Fatalf("postgres rebind = %q, want %q", got, want)
	}
}

func TestSplitStatements(t *testing.T) {
	script := `-- comment
CREATE TABLE a (x TEXT);
CREATE TABLE b (y TEXT); -- trailing
INSERT INTO a VALUES ('semi;colon');
/* block; comment */
`
	stmts := SplitStatements(script)
	if len(stmts) != 3 {
		t.Fatalf("statements = %d: %#v", len(stmts), stmts)
	}
	if !strings.Contains(stmts[2], "semi;colon") {
		t.Fatalf("quoted semicolon lost: %q", stmts[2])
	}
}

func TestMigrateSQLite(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "test.db")
	sqlDB, dialect, err := Open(config.DatabaseConfig{Driver: "sqlite", DSN: dsn})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer sqlDB.Close()

	ctx := context.Background()
	if err := Migrate(ctx, sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Idempotent.
	if err := Migrate(ctx, sqlDB, dialect, migrations.FS); err != nil {
		t.Fatalf("second migrate: %v", err)
	}

	var tables int
	if err := sqlDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table'").Scan(&tables); err != nil {
		t.Fatalf("count tables: %v", err)
	}
	if tables < 35 {
		t.Fatalf("tables = %d, want >= 35", tables)
	}
	var versions int
	if err := sqlDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&versions); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if versions < 2 {
		t.Fatalf("migration versions = %d, want >= 2", versions)
	}
	var leaseCols int
	if err := sqlDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('code_review_runs') WHERE name = 'lease_owner'").Scan(&leaseCols); err != nil {
		t.Fatalf("review migration columns missing: %v", err)
	}
	if leaseCols != 1 {
		t.Fatalf("lease_owner column count = %d", leaseCols)
	}
}

func TestOpenRejectsUnknownDriver(t *testing.T) {
	if _, _, err := Open(config.DatabaseConfig{Driver: "oracle", DSN: "x"}); err == nil {
		t.Fatal("expected error")
	}
}
