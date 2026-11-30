package export

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cc-team-go/internal/blob"
	"cc-team-go/internal/config"
)

func newManagerTestEnv(t *testing.T) (*Manager, string) {
	t.Helper()
	sqlDB, dialect := newExportTestDB(t)
	seedPlanUsage(t, sqlDB, dialect)
	dir := t.TempDir()
	m, err := NewManager(ManagerOptions{
		DB:      sqlDB,
		Dialect: dialect,
		Dir:     dir,
		Now:     func() time.Time { return fixedNow },
		Profiles: func() []ProfileInfo {
			return []ProfileInfo{{Name: "GLM", Suffix: "glm", Protocol: string(config.ProtocolAnthropic), Upstream: "https://api.example.com/v1"}}
		},
		Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	return m, dir
}

func TestManagerStartJobAndFiles(t *testing.T) {
	ctx := context.Background()
	m, dir := newManagerTestEnv(t)
	job, err := m.StartJob(ctx, StartParams{Profile: "glm", Period: "month", Value: "2026-10", CreatedBy: "admin"})
	if err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	if job == nil || job.Status != "done" {
		t.Fatalf("job = %+v", job)
	}
	if len(job.Files) != 3 {
		t.Fatalf("files = %+v", job.Files)
	}
	for _, f := range job.Files {
		path := filepath.Join(dir, f.Name)
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("export file %s missing: %v", f.Name, err)
		}
		var want string
		switch f.Kind {
		case "html":
			want = ".html"
		case "xlsx":
			want = ".xlsx"
		case "csv":
			want = ".csv"
		default:
			t.Fatalf("unexpected kind %q", f.Kind)
		}
		if !strings.HasSuffix(f.Name, want) {
			t.Fatalf("file %q does not end with %q", f.Name, want)
		}
	}

	listed, err := m.ListJobs(ctx, ListOptions{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	if listed.Total != 1 || len(listed.Jobs) != 1 {
		t.Fatalf("listed = %+v", listed)
	}
	if len(listed.Statuses) == 0 || len(listed.Plans) != 1 || listed.Plans[0].Suffix != "glm" {
		t.Fatalf("statuses/plans = %+v", listed)
	}
	filtered, err := m.ListJobs(ctx, ListOptions{Page: 1, PageSize: 10, Status: "done", Suffix: "glm", Period: "month"})
	if err != nil || filtered.Total != 1 {
		t.Fatalf("filtered = %+v err=%v", filtered, err)
	}

	got, err := m.GetJob(ctx, job.ID)
	if err != nil || got == nil || got.ID != job.ID {
		t.Fatalf("GetJob = %+v err=%v", got, err)
	}
	if missing, err := m.GetJob(ctx, "exp-nope"); err != nil || missing != nil {
		t.Fatalf("missing job = %+v err=%v", missing, err)
	}

	periods, err := m.ListPeriods(ctx, "glm")
	if err != nil || len(periods.Months) == 0 {
		t.Fatalf("ListPeriods = %+v err=%v", periods, err)
	}

	path, err := m.FilePathForJob(ctx, job.ID, "html")
	if err != nil || path == "" {
		t.Fatalf("FilePathForJob = %q err=%v", path, err)
	}
	if _, err := m.FilePathForJob(ctx, job.ID, "pdf"); err == nil {
		t.Fatal("expected error for unknown export kind")
	}
}

func TestManagerValidationAndPathSafety(t *testing.T) {
	ctx := context.Background()
	m, dir := newManagerTestEnv(t)

	if _, err := m.StartJob(ctx, StartParams{Profile: "nope", Period: "month"}); err == nil {
		t.Fatal("expected error for unknown profile")
	}
	if _, err := m.StartJob(ctx, StartParams{Profile: "glm", Period: "day"}); err == nil {
		t.Fatal("expected error for unsupported period")
	}
	if _, err := m.StartJob(ctx, StartParams{Profile: "glm", Period: "week", Value: "2026-10-06"}); err == nil {
		t.Fatal("expected error for non-Monday week value")
	}

	for _, name := range []string{"../secret.html", "a/b.html", filepath.Join(dir, "x.html")} {
		if _, err := m.FilePath(name); err == nil {
			t.Fatalf("FilePath(%q) should be rejected", name)
		}
	}
	if _, err := m.FilePath("missing.html"); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestManagerRecoverStaleJobs(t *testing.T) {
	ctx := context.Background()
	m, _ := newManagerTestEnv(t)
	// Simulate a job left running by a previous process.
	_, err := m.db.Exec(m.d.Rebind(`INSERT INTO export_jobs (id, kind, status, params_json, created_at) VALUES (?, ?, ?, ?, ?)`),
		"exp-stale", "plan", "running", `{"profile":"glm","period":"month"}`, "2026-11-01T00:00:00Z")
	if err != nil {
		t.Fatalf("insert stale job: %v", err)
	}
	job, err := m.GetJob(ctx, "exp-stale")
	if err != nil || job == nil || job.Status != "running" {
		t.Fatalf("pre-recover job = %+v err=%v", job, err)
	}
	if err := m.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	job, err = m.GetJob(ctx, "exp-stale")
	if err != nil || job == nil {
		t.Fatalf("post-recover job = %+v err=%v", job, err)
	}
	if job.Status != "failed" || !strings.Contains(job.Error, "服务重启") {
		t.Fatalf("recovered job = %+v", job)
	}
}

func TestManagerBlobModeStoresArtifacts(t *testing.T) {
	ctx := context.Background()
	sqlDB, dialect := newExportTestDB(t)
	seedPlanUsage(t, sqlDB, dialect)
	mem := blob.NewMemory()
	dir := t.TempDir()
	m, err := NewManager(ManagerOptions{
		DB: sqlDB, Dialect: dialect, Dir: dir, Blob: mem,
		Now: func() time.Time { return fixedNow },
		Profiles: func() []ProfileInfo {
			return []ProfileInfo{{Name: "GLM", Suffix: "glm", Protocol: string(config.ProtocolAnthropic), Upstream: "https://api.example.com/v1"}}
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if !m.HasBlob() {
		t.Fatal("HasBlob should be true")
	}
	job, err := m.StartJob(ctx, StartParams{Profile: "glm", Period: "month", Value: "2026-10", CreatedBy: "admin"})
	if err != nil || job == nil || job.Status != "done" {
		t.Fatalf("StartJob job=%+v err=%v", job, err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".html") || strings.HasSuffix(e.Name(), ".xlsx") || strings.HasSuffix(e.Name(), ".csv") {
			t.Fatalf("artifact %s should not be written to local dir in blob mode", e.Name())
		}
	}
	for _, kind := range []string{"html", "xlsx", "csv"} {
		rc, size, name, ctype, err := m.OpenJobFile(ctx, job.ID, kind)
		if err != nil {
			t.Fatalf("OpenJobFile(%s): %v", kind, err)
		}
		body, _ := io.ReadAll(rc)
		rc.Close()
		if size != int64(len(body)) || size == 0 {
			t.Fatalf("%s size=%d body=%d", kind, size, len(body))
		}
		if !strings.HasSuffix(name, "."+kind) || ctype == "" {
			t.Fatalf("%s name=%q ctype=%q", kind, name, ctype)
		}
		if kind == "csv" && !strings.Contains(string(body), ",") {
			t.Fatalf("csv body looks wrong: %q", string(body[:min(len(body), 40)]))
		}
	}
	if _, _, _, _, err := m.OpenJobFile(ctx, job.ID, "pdf"); err == nil {
		t.Fatal("unknown kind should fail")
	}
}
