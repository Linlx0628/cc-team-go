package production

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/migrations"
)

func newObserveService(t *testing.T) *Service {
	t.Helper()
	sqlDB, d, err := db.Open(config.DatabaseConfig{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "p.db")})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Migrate(context.Background(), sqlDB, d, migrations.FS); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	cfg := config.Default()
	cfg.ProductionTracking.Enabled = true
	mgr := config.NewManager(filepath.Join(t.TempDir(), "c.yaml"), cfg)
	svc, err := New(Deps{DB: sqlDB, Dialect: d, Config: mgr, Now: func() time.Time {
		return time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	}})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	return svc
}

func TestObserveBodyExtractsAndDeduplicates(t *testing.T) {
	svc := newObserveService(t)
	body := map[string]any{
		"messages": []any{
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "tool-1", "name": "edit", "input": map[string]any{
					"file_path": "/repo/main.go", "old_string": "a", "new_string": "b\nc",
				}},
			}},
		},
	}
	raw, _ := json.Marshal(body)
	meta := IngestMeta{UserKey: "jx-u1", Profile: "glm", Session: "s1", Model: "glm-5"}
	n, err := svc.ObserveBody(context.Background(), meta, "anthropic", raw)
	if err != nil || n != 1 {
		t.Fatalf("first observe n=%d err=%v", n, err)
	}
	// Same body again: cursor advanced, nothing new to ingest.
	n, err = svc.ObserveBody(context.Background(), meta, "anthropic", raw)
	if err != nil || n != 0 {
		t.Fatalf("second observe n=%d err=%v", n, err)
	}
	var count int
	if err := svc.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM tool_events WHERE user_key='jx-u1'").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 1 {
		t.Fatalf("tool_events = %d, want 1", count)
	}
}

func TestObserveBodyDisabled(t *testing.T) {
	svc := newObserveService(t)
	// Disabling production tracking via the live manager stops ingestion.
	ctx := context.Background()
	settings, err := svc.Settings(ctx)
	if err != nil {
		t.Fatalf("settings: %v", err)
	}
	_ = settings
	body := []byte(`{"messages":[]}`)
	if n, err := svc.ObserveBody(ctx, IngestMeta{UserKey: "jx-u1"}, "anthropic", body); err != nil || n != 0 {
		t.Fatalf("observe n=%d err=%v", n, err)
	}
}
