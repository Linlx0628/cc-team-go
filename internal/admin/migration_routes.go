package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/etl"
)

// Legacy migration: operators upload the old Node.js data.db (and optionally
// the old config.json) directly in the admin UI. The heavy lifting is done by
// internal/etl, the same code the CLI uses, so both paths stay consistent.
const (
	legacyUploadLimit  = int64(512 << 20) // 512 MiB
	legacyAnalyzeLimit = 3 * time.Minute
	legacyImportLimit  = 30 * time.Minute
	legacyConfigLimit  = 8 << 20 // 8 MiB
)

var legacyMigrationRunning atomic.Bool

type migrationTableJSON struct {
	Table    string `json:"table"`
	Source   int64  `json:"source"`
	Inserted int64  `json:"inserted"`
	Skipped  int64  `json:"skipped"`
	Note     string `json:"note,omitempty"`
}

type migrationReportJSON struct {
	Mode          string               `json:"mode"`
	SourceName    string               `json:"sourceName"`
	SourceSize    int64                `json:"sourceSize"`
	Driver        string               `json:"driver"`
	DSN           string               `json:"dsnMasked"`
	Tables        []migrationTableJSON `json:"tables"`
	TotalRead     int64                `json:"totalRead"`
	TotalWrite    int64                `json:"totalWrite"`
	Warnings      []string             `json:"warnings,omitempty"`
	Verify        map[string][]int64   `json:"verify,omitempty"`
	Mismatched    []string             `json:"mismatched,omitempty"`
	ConfigApplied bool                 `json:"configApplied"`
	ConfigBackup  string               `json:"configBackup,omitempty"`
	TookMs        int64                `json:"tookMs"`
	StartedAt     string               `json:"startedAt"`
}

func (s *Server) registerMigrationRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/migrations/legacy", s.adminRead(s.handleMigrationInfo))
	mux.Handle("POST /api/migrations/legacy/analyze", s.adminWrite(s.handleMigrationAnalyze))
	mux.Handle("POST /api/migrations/legacy/import", s.adminWrite(s.handleMigrationImport))
	mux.Handle("POST /api/migrations/legacy/config", s.adminWrite(s.handleLegacyConfigImport))
}

func (s *Server) handleMigrationInfo(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Current()
	writeJSON(w, http.StatusOK, map[string]any{
		"running":     legacyMigrationRunning.Load(),
		"driver":      cfg.Database.Driver,
		"dsnMasked":   maskDSN(cfg.Database.DSN),
		"targetLabel": migrationTargetLabel(cfg),
		"tables":      len(etl.Tables),
		"maxUploadMB": legacyUploadLimit >> 20,
		"configPath":  s.cfg.Path(),
		"profiles":    len(cfg.Profiles),
		"users":       len(cfg.Users),
		"hint":        "上传旧版 token-monitor 的 data.db；如需沿用旧方案/成员/Key，可同时上传旧 config.json（会覆盖当前配置，导入前自动备份）。",
	})
}

func (s *Server) handleMigrationAnalyze(w http.ResponseWriter, r *http.Request) {
	tmp, name, size, cleanup, ok := s.acceptLegacyUpload(w, r)
	if !ok {
		return
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(r.Context(), legacyAnalyzeLimit)
	defer cancel()
	report, err := etl.Run(ctx, etl.Options{SourcePath: tmp, DryRun: true, Logger: s.log})
	if err != nil {
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_analyze_failed", "%v", err))
		return
	}
	out := migrationReportJSON{
		Mode:       "preview",
		SourceName: name,
		SourceSize: size,
		Driver:     s.cfg.Current().Database.Driver,
		DSN:        maskDSN(s.cfg.Current().Database.DSN),
		StartedAt:  report.StartedAt.Format(time.RFC3339),
	}
	out.TotalRead = report.TotalRead
	out.Tables, out.Warnings = migrationTables(report)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMigrationImport(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(r.FormValue("confirm")) != "MIGRATE" {
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_confirm_required", "请输入 MIGRATE 确认迁移"))
		return
	}
	if r.FormValue("backupConfirmed") != "1" {
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_backup_required", "请先备份当前数据库并勾选确认"))
		return
	}
	if !legacyMigrationRunning.CompareAndSwap(false, true) {
		s.writeAPIError(w, r, apiErrorf(http.StatusConflict, "migration_running", "已有迁移任务在执行，请稍后再试"))
		return
	}
	defer legacyMigrationRunning.Store(false)

	tmp, name, size, cleanup, ok := s.acceptLegacyUpload(w, r)
	if !ok {
		return
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(r.Context(), legacyImportLimit)
	defer cancel()
	cfg := s.cfg.Current()
	opts := etl.Options{SourcePath: tmp, TargetDriver: cfg.Database.Driver, TargetDSN: cfg.Database.DSN, Logger: s.log}
	started := time.Now()
	report, err := etl.Run(ctx, opts)
	if err != nil {
		s.auditCategory(r, "admin", "migration.legacy.failed", name, err.Error())
		s.writeAPIError(w, r, apiErrorf(http.StatusInternalServerError, "migration_failed", "%v", err))
		return
	}
	verified, verr := etl.Verify(ctx, opts)
	out := migrationReportJSON{
		Mode:       "import",
		SourceName: name,
		SourceSize: size,
		Driver:     cfg.Database.Driver,
		DSN:        maskDSN(cfg.Database.DSN),
		TotalRead:  report.TotalRead,
		TotalWrite: report.TotalWrite,
		Verify:     map[string][]int64{},
		StartedAt:  report.StartedAt.Format(time.RFC3339),
		TookMs:     time.Since(started).Milliseconds(),
	}
	out.Tables, out.Warnings = migrationTables(report)
	if verr != nil {
		out.Warnings = append(out.Warnings, "行数校验未完成："+verr.Error())
	} else {
		for table, pair := range verified {
			out.Verify[table] = []int64{pair[0], pair[1]}
			if pair[1] < pair[0] {
				out.Mismatched = append(out.Mismatched, table)
			}
		}
	}
	if cfgFile, _, err := r.FormFile("config"); err == nil {
		defer cfgFile.Close()
		backup, applied, cfgErr := s.applyLegacyConfig(ctx, cfgFile)
		if cfgErr != nil {
			out.Warnings = append(out.Warnings, "配置文件导入失败："+cfgErr.Error())
		} else {
			out.ConfigApplied = applied
			out.ConfigBackup = backup
		}
	} else if !errors.Is(err, http.ErrMissingFile) {
		out.Warnings = append(out.Warnings, "读取 config.json 失败："+err.Error())
	} else if len(s.cfg.Current().Profiles) == 0 {
		out.Warnings = append(out.Warnings, "未选择 config.json：本次只迁移了统计数据，方案与成员配置仍为空。请使用「仅导入旧 config.json」补齐。")
	}
	detail := fmt.Sprintf("source=%s read=%d written=%d config=%v", name, out.TotalRead, out.TotalWrite, out.ConfigApplied)
	s.auditCategory(r, "admin", "migration.legacy", name, detail)
	writeJSON(w, http.StatusOK, out)
}

// handleLegacyConfigImport lets operators restore the legacy business
// configuration without re-running the (insert-only) database ETL.
func (s *Server) handleLegacyConfigImport(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, legacyConfigLimit)
	file, header, err := r.FormFile("config")
	if err != nil {
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_config_required", "请选择旧版 config.json 文件"))
		return
	}
	defer file.Close()
	if header.Size <= 0 {
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_config_empty", "配置文件为空"))
		return
	}
	backup, applied, cfgErr := s.applyLegacyConfig(r.Context(), file)
	if cfgErr != nil {
		s.auditCategory(r, "admin", "migration.legacy.config.failed", header.Filename, cfgErr.Error())
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_config_failed", "%v", cfgErr))
		return
	}
	cfg := s.cfg.Current()
	s.auditCategory(r, "admin", "migration.legacy.config", header.Filename, fmt.Sprintf("applied=%v profiles=%d users=%d backup=%s", applied, len(cfg.Profiles), len(cfg.Users), backup))
	writeJSON(w, http.StatusOK, map[string]any{
		"applied":    applied,
		"backup":     backup,
		"configPath": s.cfg.Path(),
		"profiles":   len(cfg.Profiles),
		"users":      len(cfg.Users),
	})
}

// acceptLegacyUpload stores the uploaded SQLite file in an owner-only temp
// file and validates the SQLite header before any ETL work starts.
func (s *Server) acceptLegacyUpload(w http.ResponseWriter, r *http.Request) (path, name string, size int64, cleanup func(), ok bool) {
	r.Body = http.MaxBytesReader(w, r.Body, legacyUploadLimit+1<<20)
	file, header, err := r.FormFile("file")
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			s.writeAPIError(w, r, apiErrorf(http.StatusRequestEntityTooLarge, "upload_too_large", "文件超过 %d MB 限制", legacyUploadLimit>>20))
		} else {
			s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_file_required", "请上传 data.db 文件"))
		}
		return "", "", 0, nil, false
	}
	defer file.Close()

	if header.Size <= 0 {
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_file_empty", "上传文件为空"))
		return "", "", 0, nil, false
	}
	if header.Size > legacyUploadLimit {
		s.writeAPIError(w, r, apiErrorf(http.StatusRequestEntityTooLarge, "upload_too_large", "文件超过 %d MB 限制", legacyUploadLimit>>20))
		return "", "", 0, nil, false
	}
	f, err := os.CreateTemp("", "cc-legacy-*.db")
	if err != nil {
		s.writeAPIError(w, r, err)
		return "", "", 0, nil, false
	}
	tmp := f.Name()
	_ = f.Chmod(0o600)
	n, copyErr := io.Copy(f, io.LimitReader(file, legacyUploadLimit+1))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		err := copyErr
		if err == nil {
			err = closeErr
		}
		s.writeAPIError(w, r, err)
		return "", "", 0, nil, false
	}
	if n > legacyUploadLimit {
		_ = os.Remove(tmp)
		s.writeAPIError(w, r, apiErrorf(http.StatusRequestEntityTooLarge, "upload_too_large", "文件超过 %d MB 限制", legacyUploadLimit>>20))
		return "", "", 0, nil, false
	}
	if err := validateSQLiteHeader(tmp); err != nil {
		_ = os.Remove(tmp)
		s.writeAPIError(w, r, apiErrorf(http.StatusBadRequest, "migration_invalid_sqlite", "%v", err))
		return "", "", 0, nil, false
	}
	return tmp, header.Filename, n, func() { _ = os.Remove(tmp) }, true
}

func validateSQLiteHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, 16)
	if _, err := io.ReadFull(f, buf); err != nil {
		return fmt.Errorf("文件过小，不是有效的 SQLite 数据库")
	}
	if string(buf) != "SQLite format 3\x00" {
		return fmt.Errorf("不是 SQLite 数据库（请上传旧版 token-monitor/data.db，不是 -wal/-shm 文件）")
	}
	return nil
}

// applyLegacyConfig validates the uploaded legacy config.json, backs up the
// current config file and atomically swaps it into the live manager. The old
// JSON format is fully understood by config.Load.
func (s *Server) applyLegacyConfig(ctx context.Context, file io.Reader) (backup string, applied bool, err error) {
	if s.cfg.Path() == "" {
		return "", false, fmt.Errorf("当前进程未指定配置文件（-config），配置只存在内存；请先在 compose 挂载配置文件并加 -config 参数，重启后再导入旧 config.json")
	}
	f, err := os.CreateTemp("", "cc-legacy-config-*.json")
	if err != nil {
		return "", false, err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	_ = f.Chmod(0o600)
	limit := io.LimitReader(file, 8<<20)
	if _, err := io.Copy(f, limit); err != nil {
		_ = f.Close()
		return "", false, err
	}
	if err := f.Close(); err != nil {
		return "", false, err
	}
	loaded, err := config.Load(tmp)
	if err != nil {
		return "", false, fmt.Errorf("解析 config.json 失败：%w", err)
	}
	if path := s.cfg.Path(); path != "" {
		if raw, readErr := os.ReadFile(path); readErr == nil {
			backup = fmt.Sprintf("%s.pre-migration-%s", path, time.Now().Format("20060102-150405"))
			if writeErr := os.WriteFile(backup, raw, 0o600); writeErr != nil {
				return "", false, fmt.Errorf("备份当前配置失败：%w", writeErr)
			}
		}
	}
	loaded = loaded.Clone()
	if err := s.cfg.Update(ctx, func(next *config.Config) error {
		preserved := next.Clone()
		*next = *loaded
		// 部署相关配置属于“当前服务器”，不能被旧 config.json 覆盖：
		// 否则 listen/database 可能变回旧值，甚至换掉管理员口令。
		next.Version = preserved.Version
		next.Server = preserved.Server
		next.Database = preserved.Database
		next.Redis = preserved.Redis
		next.State = preserved.State
		next.Blob = preserved.Blob
		next.Admin = preserved.Admin
		next.DashboardPassword = preserved.DashboardPassword
		next.Log = preserved.Log
		next.Port = preserved.Port
		// 迁移之后新增的运维功能也保留当前配置。
		next.BudgetAlerts = preserved.BudgetAlerts
		next.Reports = preserved.Reports
		next.SmartRouting = preserved.SmartRouting
		return nil
	}); err != nil {
		return backup, false, err
	}
	cur := s.cfg.Current()
	s.log.Info("legacy config imported", "path", s.cfg.Path(), "backup", backup, "profiles", len(cur.Profiles), "users", len(cur.Users))
	return backup, true, nil
}

func migrationTables(report *etl.Report) ([]migrationTableJSON, []string) {
	out := make([]migrationTableJSON, 0, len(report.Tables))
	var warnings []string
	for _, t := range report.Tables {
		row := migrationTableJSON{Table: t.Table, Source: t.SourceRows, Inserted: t.Inserted, Skipped: t.Skipped, Note: t.Note}
		out = append(out, row)
		if t.Note != "" {
			warnings = append(warnings, t.Note)
		}
	}
	return out, warnings
}

func migrationTargetLabel(cfg *config.Config) string {
	switch strings.ToLower(strings.TrimSpace(cfg.Database.Driver)) {
	case "postgres", "postgresql":
		return "PostgreSQL（当前生产库）"
	case "mysql":
		return "MySQL（当前生产库）"
	default:
		return "SQLite（当前数据文件）"
	}
}
