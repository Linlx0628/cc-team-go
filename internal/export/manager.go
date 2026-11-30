package export

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/biztime"
	"cc-team-go/internal/blob"
	"cc-team-go/internal/db"
)

// Job is one plan-export task. JSON field names intentionally mirror the old
// /api/plan-export payload (millisecond epochs, camelCase) so the Vue admin can
// consume the port unchanged.
type Job struct {
	ID          string    `json:"id"`
	Suffix      string    `json:"suffix"`
	ProfileName string    `json:"profileName"`
	Protocol    string    `json:"protocol"`
	Upstream    string    `json:"upstream"`
	Period      string    `json:"period"`
	Value       string    `json:"value"`
	From        string    `json:"from"`
	To          string    `json:"to"`
	Status      string    `json:"status"`
	Error       string    `json:"error,omitempty"`
	CreatedAt   int64     `json:"createdAt"`
	StartedAt   *int64    `json:"startedAt"`
	FinishedAt  *int64    `json:"finishedAt"`
	Files       []JobFile `json:"files"`
}

// JobFile is one generated artifact.
type JobFile struct {
	Kind string `json:"kind"` // html | xlsx | csv
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// JobParams is the persisted form of a job request.
type JobParams struct {
	Suffix      string `json:"suffix"`
	ProfileName string `json:"profileName"`
	Protocol    string `json:"protocol"`
	Upstream    string `json:"upstream"`
	Period      string `json:"period"`
	Value       string `json:"value"`
	From        string `json:"from"`
	To          string `json:"to"`
}

// ManagerOptions wires the exporter.
type ManagerOptions struct {
	DB       *sql.DB
	Dialect  *db.Dialect
	Dir      string
	Blob     blob.Store // 非空时产物写对象存储（fs/s3/memory），否则写本地目录
	Now      func() time.Time
	Profiles func() []ProfileInfo
	Logf     func(format string, args ...any)
}

// Manager owns the export directory and the export_jobs table.
type Manager struct {
	db       *sql.DB
	d        *db.Dialect
	dir      string
	now      func() time.Time
	profiles func() []ProfileInfo
	logf     func(format string, args ...any)
	blob     blob.Store
	mu       sync.Mutex
}

// NewManager creates the export directory and marks interrupted jobs failed.
func NewManager(opts ManagerOptions) (*Manager, error) {
	if opts.DB == nil || opts.Dialect == nil {
		return nil, fmt.Errorf("export: DB and Dialect are required")
	}
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" {
		dir = "./data/exports"
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("export: create directory: %w", err)
	}
	m := &Manager{db: opts.DB, d: opts.Dialect, dir: dir, now: opts.Now, profiles: opts.Profiles, logf: opts.Logf, blob: opts.Blob}
	if m.now == nil {
		m.now = biztime.Now
	}
	if m.logf == nil {
		m.logf = func(string, ...any) {}
	}
	if err := m.Recover(context.Background()); err != nil {
		return nil, err
	}
	return m, nil
}

// Dir returns the export directory.
func (m *Manager) Dir() string { return m.dir }

// Recover marks jobs left queued/running by a previous process as failed.
func (m *Manager) Recover(ctx context.Context) error {
	now := m.now()
	q := `UPDATE export_jobs SET status = 'failed', error = ?, finished_at = ?
		WHERE status IN ('queued', 'running')`
	_, err := m.db.ExecContext(ctx, m.d.Rebind(q), "服务重启,任务中断,请重新导出", now.UTC().Format(time.RFC3339))
	if err != nil && !isMissingTable(err) {
		return fmt.Errorf("export: recover jobs: %w", err)
	}
	return nil
}

// StartParams is one export request.
type StartParams struct {
	Profile string
	Period  string
	Value   string
	// CreatedBy is recorded for the audit trail.
	CreatedBy string
}

// StartJob generates the report files synchronously and records the job.
// The old implementation queued jobs in memory; the port deliberately keeps
// the generation synchronous (the API contract and job table are unchanged)
// because each report is a handful of aggregate queries.
func (m *Manager) StartJob(ctx context.Context, p StartParams) (*Job, error) {
	profiles := m.allProfiles()
	var prof *ProfileInfo
	for i := range profiles {
		if profiles[i].Suffix == p.Profile {
			prof = &profiles[i]
			break
		}
	}
	if prof == nil {
		return nil, fmt.Errorf("未知方案:%s", p.Profile)
	}
	from, to, err := ResolvePeriod(p.Period, p.Value, m.now())
	if err != nil {
		return nil, err
	}
	job := &Job{
		ID:          m.newJobID(),
		Suffix:      prof.Suffix,
		ProfileName: prof.Name,
		Protocol:    prof.Protocol,
		Upstream:    prof.Upstream,
		Period:      p.Period,
		Value:       p.Value,
		From:        from,
		To:          to,
		Status:      "running",
		CreatedAt:   m.now().UnixMilli(),
		Files:       []JobFile{},
	}
	if err := m.insertJob(ctx, job, p.CreatedBy); err != nil {
		return nil, err
	}
	report, err := CollectPlanReport(ctx, m.db, m.d, Params{
		Suffix:      job.Suffix,
		ProfileName: job.ProfileName,
		Protocol:    job.Protocol,
		Upstream:    job.Upstream,
		Period:      job.Period,
		From:        job.From,
		To:          job.To,
	})
	if err == nil {
		job.Files, err = m.writeFiles(job.ID, report, job.Suffix)
	}
	if err != nil {
		job.Status = "failed"
		job.Error = err.Error()
		job.Files = nil
		_ = m.updateJob(ctx, job)
		return job, nil
	}
	job.Status = "done"
	_ = m.updateJob(ctx, job)
	return job, nil
}

// writeFiles renders and stores the three artifacts, returning their metadata.
func (m *Manager) writeFiles(jobID string, r *Report, suffix string) ([]JobFile, error) {
	base := "plan-" + r.ProfileName + "-" + sanitizeExportToken(suffix) + "-" + r.Period + "-" + r.From + "_" + r.To
	htmlBody := r.HTML()
	xlsxBody, err := r.XLSX()
	if err != nil {
		return nil, fmt.Errorf("render xlsx: %w", err)
	}
	csvBody, err := r.CSV()
	if err != nil {
		return nil, fmt.Errorf("render csv: %w", err)
	}
	files := []JobFile{
		{Kind: "html", Name: base + ".html"},
		{Kind: "xlsx", Name: base + ".xlsx"},
		{Kind: "csv", Name: base + ".csv"},
	}
	bodies := [][]byte{[]byte(htmlBody), xlsxBody, csvBody}
	contentTypes := map[string]string{
		"html": "text/html; charset=utf-8",
		"xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"csv":  "text/csv; charset=utf-8",
	}
	for i := range files {
		if m.blob != nil {
			key := blobKey(jobID, files[i].Kind)
			if _, err := m.blob.Put(context.Background(), key, bytes.NewReader(bodies[i]), contentTypes[files[i].Kind]); err != nil {
				return nil, fmt.Errorf("put export blob: %w", err)
			}
		} else {
			path := filepath.Join(m.dir, files[i].Name)
			if err := os.WriteFile(path, bodies[i], 0o644); err != nil {
				return nil, fmt.Errorf("write export file: %w", err)
			}
		}
		files[i].Size = int64(len(bodies[i]))
	}
	return files, nil
}

// HasBlob reports whether artifacts live in object storage.
func (m *Manager) HasBlob() bool { return m.blob != nil }

func blobKey(jobID, kind string) string { return "exports/" + jobID + "-" + kind }

// OpenJobFile streams an artifact from object storage (blob mode only).
func (m *Manager) OpenJobFile(ctx context.Context, id, kind string) (io.ReadCloser, int64, string, string, error) {
	if m.blob == nil {
		return nil, 0, "", "", fmt.Errorf("export: blob storage is not configured")
	}
	if kind != "html" && kind != "xlsx" && kind != "csv" {
		return nil, 0, "", "", fmt.Errorf("未知导出格式:%s", kind)
	}
	job, err := m.GetJob(ctx, id)
	if err != nil {
		return nil, 0, "", "", err
	}
	rc, info, err := m.blob.Get(ctx, blobKey(job.ID, kind))
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return nil, 0, "", "", fmt.Errorf("文件不存在或已被删除")
		}
		return nil, 0, "", "", err
	}
	base := "plan-" + job.ProfileName + "-" + sanitizeExportToken(job.Suffix) + "-" + job.Period + "-" + job.From + "_" + job.To
	return rc, info.Size, base + "." + kind, info.ContentType, nil
}

// insertJob records a new job row.
func (m *Manager) insertJob(ctx context.Context, job *Job, createdBy string) error {
	params, _ := json.Marshal(JobParams{
		Suffix: job.Suffix, ProfileName: job.ProfileName, Protocol: job.Protocol,
		Upstream: job.Upstream, Period: job.Period, Value: job.Value, From: job.From, To: job.To,
	})
	q := `INSERT INTO export_jobs (id, kind, status, params_json, file_path, file_name, size, error, created_by, created_at, started_at, finished_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	now := m.now().UTC().Format(time.RFC3339)
	_, err := m.db.ExecContext(ctx, m.d.Rebind(q),
		job.ID, "plan", job.Status, string(params), m.dir, "", 0, "", createdBy, now, now, nil)
	if err != nil {
		return fmt.Errorf("export: insert job: %w", err)
	}
	return nil
}

// updateJob persists the final status/files of a job.
func (m *Manager) updateJob(ctx context.Context, job *Job) error {
	now := m.now().UTC().Format(time.RFC3339)
	var firstName string
	var size int64
	if len(job.Files) > 0 {
		firstName = job.Files[0].Name
		size = job.Files[0].Size
	}
	q := `UPDATE export_jobs SET status = ?, file_name = ?, size = ?, error = ?, finished_at = ? WHERE id = ?`
	_, err := m.db.ExecContext(ctx, m.d.Rebind(q), job.Status, firstName, size, job.Error, now, job.ID)
	if err != nil {
		return fmt.Errorf("export: update job: %w", err)
	}
	return nil
}

// ListOptions filters job listing.
type ListOptions struct {
	Page     int
	PageSize int
	Suffix   string
	Status   string
	Period   string
}

// JobStatus is the per-job state consumed by toast/dot indicators.
type JobStatus struct {
	Status string `json:"status"`
	Name   string `json:"name"`
	Err    string `json:"err,omitempty"`
}

// PlanRef pairs a suffix with its display name.
type PlanRef struct {
	Suffix string `json:"suffix"`
	Name   string `json:"name"`
}

// ListResult is one page of jobs plus the unfiltered status/plan maps.
type ListResult struct {
	Jobs     []*Job               `json:"jobs"`
	Total    int                  `json:"total"`
	Page     int                  `json:"page"`
	PageSize int                  `json:"pageSize"`
	Pages    int                  `json:"pages"`
	Statuses map[string]JobStatus `json:"statuses"`
	Plans    []PlanRef            `json:"plans"`
}

// ListJobs loads every job row, filters and paginates in memory (export
// history is small and this keeps SQL portable across the three dialects).
func (m *Manager) ListJobs(ctx context.Context, opts ListOptions) (ListResult, error) {
	jobs, err := m.loadJobs(ctx)
	if err != nil {
		return ListResult{}, err
	}
	out := ListResult{Statuses: map[string]JobStatus{}}
	seen := map[string]string{}
	for _, j := range jobs {
		out.Statuses[j.ID] = JobStatus{Status: j.Status, Name: j.ProfileName, Err: j.Error}
		if _, ok := seen[j.Suffix]; !ok {
			seen[j.Suffix] = j.ProfileName
		}
	}
	for suffix, name := range seen {
		out.Plans = append(out.Plans, PlanRef{Suffix: suffix, Name: name})
	}
	sortPlanRefs(out.Plans)
	filtered := make([]*Job, 0, len(jobs))
	for _, j := range jobs {
		if opts.Suffix != "" && j.Suffix != opts.Suffix {
			continue
		}
		if opts.Status != "" && j.Status != opts.Status {
			continue
		}
		if opts.Period != "" && j.Period != opts.Period {
			continue
		}
		filtered = append(filtered, j)
	}
	out.Total = len(filtered)
	pageSize := opts.PageSize
	if pageSize < 1 {
		pageSize = 10
	}
	if pageSize > 100 {
		pageSize = 100
	}
	pages := (out.Total + pageSize - 1) / pageSize
	if pages < 1 {
		pages = 1
	}
	page := opts.Page
	if page < 1 {
		page = 1
	}
	if page > pages {
		page = pages
	}
	start := (page - 1) * pageSize
	end := start + pageSize
	if start > out.Total {
		start = out.Total
	}
	if end > out.Total {
		end = out.Total
	}
	out.Jobs = filtered[start:end]
	out.Page, out.PageSize, out.Pages = page, pageSize, pages
	if out.Jobs == nil {
		out.Jobs = []*Job{}
	}
	return out, nil
}

// GetJob returns one job by id.
func (m *Manager) GetJob(ctx context.Context, id string) (*Job, error) {
	q := `SELECT id, params_json, status, error, created_at, started_at, finished_at
		FROM export_jobs WHERE id = ? AND kind = 'plan'`
	row := m.db.QueryRowContext(ctx, m.d.Rebind(q), id)
	return m.scanJob(row)
}

// ListPeriods lists exportable months/weeks for one plan suffix.
func (m *Manager) ListPeriods(ctx context.Context, suffix string) (Periods, error) {
	return ListPeriods(ctx, m.db, m.d, suffix, m.now())
}

// FilePath validates an export file name against the export directory and
// returns its path. It rejects separators, traversal segments and empty names.
func (m *Manager) FilePath(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || name != filepath.Base(name) {
		return "", fmt.Errorf("invalid export file name")
	}
	if strings.ContainsAny(name, `/\`) || name == "." || name == ".." || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid export file name")
	}
	path := filepath.Join(m.dir, name)
	absDir, err := filepath.Abs(m.dir)
	if err != nil {
		return "", err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if filepath.Dir(absPath) != absDir {
		return "", fmt.Errorf("invalid export file name")
	}
	if _, err := os.Stat(absPath); err != nil {
		return "", err
	}
	return absPath, nil
}

// FilePathForJob returns the file of the given kind generated for a job.
func (m *Manager) FilePathForJob(ctx context.Context, id, kind string) (string, error) {
	job, err := m.GetJob(ctx, id)
	if err != nil {
		return "", err
	}
	base := "plan-" + job.ProfileName + "-" + sanitizeExportToken(job.Suffix) + "-" + job.Period + "-" + job.From + "_" + job.To
	switch kind {
	case "html":
		return m.FilePath(base + ".html")
	case "xlsx":
		return m.FilePath(base + ".xlsx")
	case "csv":
		return m.FilePath(base + ".csv")
	default:
		return "", fmt.Errorf("未知导出格式:%s", kind)
	}
}

// loadJobs reads all job rows newest first.
func (m *Manager) loadJobs(ctx context.Context) ([]*Job, error) {
	q := `SELECT id, params_json, status, error, created_at, started_at, finished_at
		FROM export_jobs WHERE kind = 'plan' ORDER BY created_at DESC, id DESC`
	rows, err := m.db.QueryContext(ctx, m.d.Rebind(q))
	if err != nil {
		if isMissingTable(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("export: list jobs: %w", err)
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		job, err := m.scanJob(rows)
		if err != nil {
			return nil, err
		}
		if job != nil {
			out = append(out, job)
		}
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

// scanJob decodes an export_jobs row into a Job (files are re-derived from the
// deterministic names and their presence on disk).
func (m *Manager) scanJob(sc rowScanner) (*Job, error) {
	var (
		id, paramsJSON, status string
		errText                sql.NullString
		createdAt              string
		startedAt, finishedAt  sql.NullString
	)
	if err := sc.Scan(&id, &paramsJSON, &status, &errText, &createdAt, &startedAt, &finishedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	var p JobParams
	_ = json.Unmarshal([]byte(paramsJSON), &p)
	job := &Job{
		ID: id, Suffix: p.Suffix, ProfileName: p.ProfileName, Protocol: p.Protocol,
		Upstream: p.Upstream, Period: p.Period, Value: p.Value, From: p.From, To: p.To,
		Status: status, Error: errText.String,
	}
	if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		job.CreatedAt = t.UnixMilli()
	}
	if startedAt.Valid {
		if t, err := time.Parse(time.RFC3339, startedAt.String); err == nil {
			v := t.UnixMilli()
			job.StartedAt = &v
		}
	}
	if finishedAt.Valid {
		if t, err := time.Parse(time.RFC3339, finishedAt.String); err == nil {
			v := t.UnixMilli()
			job.FinishedAt = &v
		}
	}
	job.Files = []JobFile{}
	if status == "done" && p.Suffix != "" {
		base := "plan-" + p.ProfileName + "-" + sanitizeExportToken(p.Suffix) + "-" + p.Period + "-" + p.From + "_" + p.To
		for _, kind := range []string{"html", "xlsx", "csv"} {
			name := base + "." + kind
			if st, err := os.Stat(filepath.Join(m.dir, name)); err == nil {
				job.Files = append(job.Files, JobFile{Kind: kind, Name: name, Size: st.Size()})
			}
		}
	}
	return job, nil
}

// allProfiles returns the configured profile list (nil-safe).
func (m *Manager) allProfiles() []ProfileInfo {
	if m.profiles == nil {
		return nil
	}
	return m.profiles()
}

// newJobID mirrors the legacy "exp-<base36 ms>-<4 hex>" identifier.
func (m *Manager) newJobID() string {
	var buf [2]byte
	_, _ = rand.Read(buf[:])
	return "exp-" + strconv.FormatInt(m.now().UnixMilli(), 36) + "-" + hex.EncodeToString(buf[:])
}

// sanitizeExportToken keeps a file-name-safe token.
func sanitizeExportToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		out = "plan"
	}
	return out
}

func sortPlanRefs(list []PlanRef) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].Suffix < list[j-1].Suffix; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

// isMissingTable tolerates a pre-migration database in tests/dev.
func isMissingTable(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "no such table") || strings.Contains(s, "doesn't exist") || strings.Contains(s, "undefined table")
}
