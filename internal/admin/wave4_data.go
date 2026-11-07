package admin

// wave4_data.go implements the data-management endpoints:
//
//	POST /api/data-import/preview  预览旧版 data.json / 导出包（不写库）
//	POST /api/data-import/apply    合并/替换导入（sourceHash 幂等，replace 需口令）
//	POST /api/data-clear           清空请求数据并重置为未配置状态（先备份）
//	GET  /api/data-export          把当前库导出为旧版兼容的数据形状（只读）
//
// 语义对齐旧 server.mjs:5345-5430 + lib/settings-write.mjs + lib/persistence.mjs
// 的 normalizeLegacyImportData / writeLegacyData / clearRequestData。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/config"
)

// 请求数据表：与旧版 clearRequestData 的 11 张表保持一致（point_* 不清）。
var requestDataTables = []string{
	"users",
	"usage_daily",
	"usage_daily_model",
	"usage_daily_client",
	"usage_daily_hourly",
	"usage_model",
	"usage_hourly",
	"usage_session",
	"errors",
	"quota_adjust_history",
	"quota_daily_ops",
}

// ---------------------------------------------------------------------------
// 旧版数据形状
// ---------------------------------------------------------------------------

type legacyUserRecord struct {
	Name                string `json:"name"`
	TotalInputTokens    int64  `json:"totalInputTokens"`
	TotalOutputTokens   int64  `json:"totalOutputTokens"`
	TotalRequests       int64  `json:"totalRequests"`
	CacheCreationTokens int64  `json:"cacheCreationTokens"`
	CacheReadTokens     int64  `json:"cacheReadTokens"`
	LastActive          string `json:"lastActive"`
}

type legacyUsageRecord struct {
	InputTokens         int64 `json:"inputTokens"`
	OutputTokens        int64 `json:"outputTokens"`
	Requests            int64 `json:"requests"`
	CacheCreationTokens int64 `json:"cacheCreationTokens"`
	CacheReadTokens     int64 `json:"cacheReadTokens"`
}

type legacyModelRecord struct {
	Tokens   int64 `json:"tokens"`
	Requests int64 `json:"requests"`
}

type legacyModelUsageRecord struct {
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
	Requests     int64 `json:"requests"`
}

type legacyErrorRecord struct {
	Time       string `json:"time"`
	User       string `json:"user"`
	UserName   string `json:"userName"`
	UserKey    string `json:"userKey"`
	StatusCode int64  `json:"statusCode"`
	Error      string `json:"error"`
	Path       string `json:"path"`
	Model      string `json:"model"`
}

type legacyQuotaAdjustRecord struct {
	UserKey       string  `json:"userKey"`
	UserName      string  `json:"userName"`
	Date          string  `json:"date"`
	OldQuota      int64   `json:"oldQuota"`
	NewQuota      int64   `json:"newQuota"`
	HitRate       float64 `json:"hitRate"`
	AvgDailyUsage float64 `json:"avgDailyUsage"`
	Auto          bool    `json:"auto"`
	Time          string  `json:"time"`
}

// legacyProfilePayload is the per-plan export shape produced by the Node
// implementation (data.json / _profiles entries).
type legacyProfilePayload struct {
	Users              map[string]legacyUserRecord                             `json:"users"`
	Daily              map[string]map[string]legacyUsageRecord                 `json:"daily"`
	DailyModels        map[string]map[string]map[string]legacyModelUsageRecord `json:"dailyModels"`
	DailyHourly        map[string]map[string]map[string]legacyUsageRecord      `json:"dailyHourly"`
	Models             map[string]legacyModelRecord                            `json:"models"`
	Hourly             map[string]map[string]legacyUsageRecord                 `json:"hourly"`
	Errors             []legacyErrorRecord                                     `json:"errors"`
	QuotaAdjustHistory []legacyQuotaAdjustRecord                               `json:"quotaAdjustHistory"`
	LastQuotaEval      json.RawMessage                                         `json:"_lastQuotaEval"`
}

// legacyImportPayload is the whole import document: the current export format
// wraps plans in _profiles, the old data.json kept them at the top level.
type legacyImportPayload struct {
	Profiles map[string]*legacyProfilePayload `json:"_profiles"`
	legacyProfilePayload
}

// normalizeImport validates the document and returns a suffix→data map with the
// same top-level folding rules as the Node implementation (top-level data goes
// to the default plan, or "top-level" when that suffix is already present).
func normalizeImport(cfg *config.Config, raw *legacyImportPayload) (map[string]*legacyProfilePayload, error) {
	out := map[string]*legacyProfilePayload{}
	for suffix, data := range raw.Profiles {
		if data == nil || !hasLegacyData(data) {
			continue
		}
		norm := normalizeSuffix(suffix)
		if norm == "" {
			continue
		}
		out[norm] = data
	}
	top := &raw.legacyProfilePayload
	if hasLegacyData(top) {
		target := defaultPlanSuffix(cfg)
		if _, exists := out[target]; exists {
			target = "top-level"
		}
		out[target] = top
	}
	if len(out) == 0 {
		return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "未识别到可导入的数据")
	}
	return out, nil
}

func hasLegacyData(p *legacyProfilePayload) bool {
	if p == nil {
		return false
	}
	return len(p.Users) > 0 || len(p.Daily) > 0 || len(p.DailyModels) > 0 ||
		len(p.DailyHourly) > 0 || len(p.Models) > 0 || len(p.Hourly) > 0 ||
		len(p.Errors) > 0 || len(p.QuotaAdjustHistory) > 0 || len(p.LastQuotaEval) > 0
}

func defaultPlanSuffix(cfg *config.Config) string {
	if cfg != nil {
		for suffix, p := range cfg.Profiles {
			if p != nil && p.IsDefault {
				if norm := normalizeSuffix(suffix); norm != "" {
					return norm
				}
			}
		}
		if p, ok := cfg.DefaultProfile(config.ProtocolAnthropic); ok && p != nil {
			if norm := normalizeSuffix(p.Suffix); norm != "" {
				return norm
			}
		}
	}
	return "default"
}

// importSummary mirrors the preview summary returned by the Node server.
type importSummary struct {
	Users    int    `json:"users"`
	Requests int64  `json:"requests"`
	Records  int    `json:"records"`
	MinDate  string `json:"minDate"`
	MaxDate  string `json:"maxDate"`
}

func summarizeImport(normalized map[string]*legacyProfilePayload) importSummary {
	summary := importSummary{}
	users := map[string]bool{}
	found := false
	consider := func(date string) {
		if !validDate(date) {
			return
		}
		if !found || date < summary.MinDate {
			summary.MinDate = date
		}
		if !found || date > summary.MaxDate {
			summary.MaxDate = date
		}
		found = true
	}
	for _, data := range normalized {
		for key, user := range data.Users {
			users[key] = true
			summary.Requests += user.TotalRequests
		}
		for date, byUser := range data.Daily {
			for range byUser {
				summary.Records++
			}
			consider(date)
		}
		for date, byUser := range data.DailyModels {
			for _, byModel := range byUser {
				summary.Records += len(byModel)
			}
			consider(date)
		}
		for date, byUser := range data.DailyHourly {
			for _, byHour := range byUser {
				summary.Records += len(byHour)
			}
			consider(date)
		}
		for date, byHour := range data.Hourly {
			summary.Records += len(byHour)
			consider(date)
		}
		summary.Records += len(data.Models)
		summary.Records += len(data.Errors)
	}
	summary.Users = len(users)
	return summary
}

// ---------------------------------------------------------------------------
// preview
// ---------------------------------------------------------------------------

func (s *Server) handleDataImportPreview(w http.ResponseWriter, r *http.Request) {
	raw, err := readBody(w, r, 50<<20)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "读取请求体失败（上限 50MB）")
		return
	}
	payload, ok := decodeImportPayload(w, raw)
	if !ok {
		return
	}
	cfg := s.cfg.Current()
	normalized, err := normalizeImport(cfg, payload)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	available := availableSuffixes(cfg)
	sources := make([]string, 0, len(normalized))
	for suffix := range normalized {
		sources = append(sources, suffix)
	}
	sort.Strings(sources)
	sourceProfiles := make([]map[string]any, 0, len(sources))
	warnings := make([]string, 0)
	for _, suffix := range sources {
		var matched any
		if available[suffix] {
			matched = suffix
		} else {
			matched = nil
			warnings = append(warnings, fmt.Sprintf("来源方案 %s 未自动匹配，请选择目标方案或跳过", suffix))
		}
		sourceProfiles = append(sourceProfiles, map[string]any{
			"suffix":        suffix,
			"matchedTarget": matched,
		})
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "数据无法序列化")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"summary":        summarizeImport(normalized),
		"sourceProfiles": sourceProfiles,
		"warnings":       warnings,
		"sourceHash":     sha256Hex(canonical),
	})
}

func decodeImportPayload(w http.ResponseWriter, raw []byte) (*legacyImportPayload, bool) {
	body := struct {
		Data json.RawMessage `json:"data"`
	}{}
	if err := json.Unmarshal(raw, &body); err != nil || len(body.Data) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求体缺少 data 字段")
		return nil, false
	}
	payload := &legacyImportPayload{}
	if err := json.Unmarshal(body.Data, payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "data 格式无效："+err.Error())
		return nil, false
	}
	return payload, true
}

// ---------------------------------------------------------------------------
// apply
// ---------------------------------------------------------------------------

type importApplyRequest struct {
	Mode       string             `json:"mode"`
	Data       json.RawMessage    `json:"data"`
	SourceHash string             `json:"sourceHash"`
	ProfileMap map[string]*string `json:"profileMap"`
	Password   string             `json:"password"`
}

func (s *Server) handleDataImportApply(w http.ResponseWriter, r *http.Request) {
	raw, err := readBody(w, r, 50<<20)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "读取请求体失败（上限 50MB）")
		return
	}
	var req importApplyRequest
	if err := json.Unmarshal(raw, &req); err != nil || len(req.Data) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求体格式无效")
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode != "merge" && mode != "replace" {
		writeError(w, http.StatusBadRequest, "invalid_request", "mode 必须是 merge 或 replace")
		return
	}
	payload := &legacyImportPayload{}
	if err := json.Unmarshal(req.Data, payload); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "data 格式无效："+err.Error())
		return
	}
	canonical, err := json.Marshal(payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "数据无法序列化")
		return
	}
	digest := sha256Hex(canonical)
	if strings.TrimSpace(req.SourceHash) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少文件指纹，请重新预览")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(req.SourceHash), digest) {
		writeError(w, http.StatusBadRequest, "invalid_request", "文件指纹不匹配，请重新预览")
		return
	}

	cfg := s.cfg.Current()
	if mode == "replace" {
		if !hasPassword(cfg) || !s.auth.VerifyPassword(req.Password) {
			writeError(w, http.StatusUnauthorized, "unauthorized", "密码错误")
			return
		}
	}
	ctx := r.Context()
	metaKey := "dataImport:" + digest
	if _, found, err := s.store.GetMeta(ctx, metaKey); err != nil {
		s.writeAPIError(w, r, err)
		return
	} else if found {
		writeError(w, http.StatusConflict, "conflict", "该文件已经导入")
		return
	}

	normalized, err := normalizeImport(cfg, payload)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	profileMap, err := resolveImportProfileMap(cfg, normalized, req.ProfileMap)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}

	var backups map[string]any
	if mode == "replace" {
		if backups, err = s.backupState(ctx, "data-import-replace"); err != nil {
			s.writeAPIError(w, r, err)
			return
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	defer func() { _ = tx.Rollback() }()

	if mode == "replace" {
		if err := s.clearRequestDataTx(ctx, tx); err != nil {
			s.writeAPIError(w, r, err)
			return
		}
	}
	if err := s.writeLegacyDataTx(ctx, tx, cfg, normalized, profileMap); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if err := s.upsertMetaTx(ctx, tx, metaKey, s.nowISO()); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.writeAPIError(w, r, err)
		return
	}

	s.auditEvent(r, "data.import", "stats",
		jsonDetail(map[string]any{"mode": mode, "hash": digest, "profiles": profileMap, "backups": backups}))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"summary":    summarizeImport(normalized),
		"profileMap": profileMap,
		"backups":    backups,
	})
}

// resolveImportProfileMap turns the SPA mapping into source→target suffixes.
// nil/"" means "auto" (use the source suffix when it exists), "skip" skips.
func resolveImportProfileMap(cfg *config.Config, normalized map[string]*legacyProfilePayload, requested map[string]*string) (map[string]string, error) {
	available := availableSuffixes(cfg)
	resolved := map[string]string{}
	nonEmpty := false
	sources := make([]string, 0, len(normalized))
	for suffix := range normalized {
		sources = append(sources, suffix)
	}
	sort.Strings(sources)
	for _, source := range sources {
		var want string
		if ptr, ok := requested[source]; ok && ptr != nil {
			want = strings.TrimSpace(*ptr)
			if want == "skip" {
				resolved[source] = ""
				continue
			}
		}
		if want == "" && available[normalizeSuffix(source)] {
			want = source
		}
		if want == "" {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "来源方案 %s 尚未映射", source)
		}
		target := normalizeSuffix(want)
		if !available[target] {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "目标方案 %s 不存在", want)
		}
		resolved[source] = target
		nonEmpty = true
	}
	if !nonEmpty {
		return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "至少需要导入一个来源方案")
	}
	return resolved, nil
}

// ---------------------------------------------------------------------------
// legacy write helpers (single transaction)
// ---------------------------------------------------------------------------

func (s *Server) clearRequestDataTx(ctx context.Context, tx *sql.Tx) error {
	for _, table := range requestDataTables {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return fmt.Errorf("清空 %s 失败: %w", table, err)
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM kv_meta"); err != nil {
		return fmt.Errorf("清空 kv_meta 失败: %w", err)
	}
	return nil
}

func (s *Server) upsertMetaTx(ctx context.Context, tx *sql.Tx, key, value string) error {
	var q string
	if s.isMySQL() {
		q = "INSERT INTO kv_meta (key, value) VALUES (?, ?) ON DUPLICATE KEY UPDATE value = VALUES(value)"
	} else {
		q = "INSERT INTO kv_meta (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value"
	}
	_, err := tx.ExecContext(ctx, s.d.Rebind(q), key, value)
	return err
}

func (s *Server) writeLegacyDataTx(ctx context.Context, tx *sql.Tx, cfg *config.Config, normalized map[string]*legacyProfilePayload, profileMap map[string]string) error {
	sources := make([]string, 0, len(normalized))
	for source := range normalized {
		sources = append(sources, source)
	}
	sort.Strings(sources)
	for _, source := range sources {
		target := profileMap[source]
		if target == "" {
			continue
		}
		profile, ok := cfg.ProfileBySuffix(target)
		if !ok || profile == nil {
			return fmt.Errorf("目标方案 %s 不存在", target)
		}
		if err := s.writeLegacyProfileTx(ctx, tx, target, profile, normalized[source]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) writeLegacyProfileTx(ctx context.Context, tx *sql.Tx, suffix string, profile *config.Profile, data *legacyProfilePayload) error {
	aligned := func(input, cacheRead int64) int64 {
		if profile.Protocol == config.ProtocolResponses && input >= cacheRead {
			return input - cacheRead
		}
		return input
	}

	// users：累加数值，name/lastActive 取新值（空值保留旧值）。
	usersCols := []string{"profile", "user_key", "name", "total_input", "total_output", "total_requests", "cache_creation", "cache_read", "last_active"}
	usersSQL := s.upsertSQL("users", usersCols, []string{"profile", "user_key"}, []string{
		"total_input = users.total_input + " + s.excl("total_input"),
		"total_output = users.total_output + " + s.excl("total_output"),
		"total_requests = users.total_requests + " + s.excl("total_requests"),
		"cache_creation = users.cache_creation + " + s.excl("cache_creation"),
		"cache_read = users.cache_read + " + s.excl("cache_read"),
		"name = CASE WHEN " + s.excl("name") + " <> '' THEN " + s.excl("name") + " ELSE users.name END",
		"last_active = CASE WHEN " + s.excl("last_active") + " <> '' THEN " + s.excl("last_active") + " ELSE users.last_active END",
	})
	for userKey, user := range data.Users {
		if strings.TrimSpace(userKey) == "" {
			continue
		}
		name := user.Name
		if name == "" {
			name = shortKey(userKey)
		}
		if _, err := tx.ExecContext(ctx, usersSQL, suffix, userKey, name,
			user.TotalInputTokens, user.TotalOutputTokens, user.TotalRequests,
			user.CacheCreationTokens, user.CacheReadTokens, user.LastActive); err != nil {
			return fmt.Errorf("导入用户 %s 失败: %w", userKey, err)
		}
	}

	// usage_daily（按用户日聚合）
	dailySQL := s.upsertSQL("usage_daily",
		[]string{"profile", "date", "user_key", "input_tokens", "output_tokens", "requests", "cache_creation", "cache_read", "weighted_tokens"},
		[]string{"profile", "date", "user_key"},
		sumUpdates("usage_daily", []string{"input_tokens", "output_tokens", "requests", "cache_creation", "cache_read", "weighted_tokens"}, s))
	for date, byUser := range data.Daily {
		for userKey, row := range byUser {
			in := aligned(row.InputTokens, row.CacheReadTokens)
			if _, err := tx.ExecContext(ctx, dailySQL, suffix, date, userKey,
				in, row.OutputTokens, row.Requests, row.CacheCreationTokens, row.CacheReadTokens, in+row.OutputTokens); err != nil {
				return fmt.Errorf("导入日用量失败: %w", err)
			}
		}
	}

	// usage_daily_model
	dailyModelSQL := s.upsertSQL("usage_daily_model",
		[]string{"profile", "date", "user_key", "model", "input_tokens", "output_tokens", "requests", "weighted_tokens"},
		[]string{"profile", "date", "user_key", "model"},
		sumUpdates("usage_daily_model", []string{"input_tokens", "output_tokens", "requests", "weighted_tokens"}, s))
	for date, byUser := range data.DailyModels {
		for userKey, byModel := range byUser {
			for model, row := range byModel {
				in := row.InputTokens
				if _, err := tx.ExecContext(ctx, dailyModelSQL, suffix, date, userKey, model,
					in, row.OutputTokens, row.Requests, in+row.OutputTokens); err != nil {
					return fmt.Errorf("导入日模型用量失败: %w", err)
				}
			}
		}
	}

	// usage_model
	modelSQL := s.upsertSQL("usage_model",
		[]string{"profile", "model", "tokens", "requests"},
		[]string{"profile", "model"},
		sumUpdates("usage_model", []string{"tokens", "requests"}, s))
	for model, row := range data.Models {
		if _, err := tx.ExecContext(ctx, modelSQL, suffix, model, row.Tokens, row.Requests); err != nil {
			return fmt.Errorf("导入模型用量失败: %w", err)
		}
	}

	// usage_hourly
	hourlySQL := s.upsertSQL("usage_hourly",
		[]string{"profile", "date", "hour", "requests", "input_tokens", "output_tokens", "cache_creation", "cache_read"},
		[]string{"profile", "date", "hour"},
		sumUpdates("usage_hourly", []string{"requests", "input_tokens", "output_tokens", "cache_creation", "cache_read"}, s))
	for date, byHour := range data.Hourly {
		for hour, row := range byHour {
			in := aligned(row.InputTokens, row.CacheReadTokens)
			if _, err := tx.ExecContext(ctx, hourlySQL, suffix, date, hour,
				row.Requests, in, row.OutputTokens, row.CacheCreationTokens, row.CacheReadTokens); err != nil {
				return fmt.Errorf("导入小时用量失败: %w", err)
			}
		}
	}

	// usage_daily_hourly
	dailyHourlySQL := s.upsertSQL("usage_daily_hourly",
		[]string{"profile", "date", "user_key", "hour", "requests", "input_tokens", "output_tokens", "cache_creation", "cache_read", "weighted_tokens"},
		[]string{"profile", "date", "user_key", "hour"},
		sumUpdates("usage_daily_hourly", []string{"requests", "input_tokens", "output_tokens", "cache_creation", "cache_read", "weighted_tokens"}, s))
	for date, byUser := range data.DailyHourly {
		for userKey, byHour := range byUser {
			for hour, row := range byHour {
				in := aligned(row.InputTokens, row.CacheReadTokens)
				if _, err := tx.ExecContext(ctx, dailyHourlySQL, suffix, date, userKey, hour,
					row.Requests, in, row.OutputTokens, row.CacheCreationTokens, row.CacheReadTokens, in+row.OutputTokens); err != nil {
					return fmt.Errorf("导入用户小时用量失败: %w", err)
				}
			}
		}
	}

	// errors
	errSQL := s.d.Rebind("INSERT INTO errors (profile, time, user_name, user_key, status_code, error, path, model) VALUES (?,?,?,?,?,?,?,?)")
	for _, row := range data.Errors {
		userName := row.UserName
		if userName == "" {
			userName = row.User
		}
		if userName == "" {
			userName = shortKey(row.UserKey)
		}
		if _, err := tx.ExecContext(ctx, errSQL, suffix, row.Time, userName, row.UserKey,
			row.StatusCode, row.Error, row.Path, row.Model); err != nil {
			return fmt.Errorf("导入错误记录失败: %w", err)
		}
	}

	// quota_adjust_history（旧版表没有 profile 列）
	adjustSQL := s.d.Rebind("INSERT INTO quota_adjust_history (user_key, user_name, date, old_quota, new_quota, hit_rate, avg_daily_usage, auto, time) VALUES (?,?,?,?,?,?,?,?,?)")
	for _, row := range data.QuotaAdjustHistory {
		if _, err := tx.ExecContext(ctx, adjustSQL, row.UserKey, row.UserName, row.Date, row.OldQuota,
			row.NewQuota, row.HitRate, row.AvgDailyUsage, boolToInt(row.Auto), row.Time); err != nil {
			return fmt.Errorf("导入配额调整历史失败: %w", err)
		}
	}
	return nil
}

// sumUpdates builds "col = table.col + excluded.col" assignments.
func sumUpdates(table string, cols []string, s *Server) []string {
	updates := make([]string, 0, len(cols))
	for _, col := range cols {
		updates = append(updates, col+" = "+table+"."+col+" + "+s.excl(col))
	}
	return updates
}

func boolToInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func shortKey(key string) string {
	key = strings.TrimSpace(key)
	if len(key) <= 8 {
		return key
	}
	return key[:8]
}

// ---------------------------------------------------------------------------
// clear
// ---------------------------------------------------------------------------

func (s *Server) handleDataClear(w http.ResponseWriter, r *http.Request) {
	body, ok := decodeBody(w, r, 1<<20)
	if !ok {
		return
	}
	password := stringField(body, "password")
	cfg := s.cfg.Current()
	if hasPassword(cfg) && !s.auth.VerifyPassword(password) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "密码错误")
		return
	}
	ctx := r.Context()
	backups, err := s.backupState(ctx, "data-clear")
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := s.clearRequestDataTx(ctx, tx); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	if err := tx.Commit(); err != nil {
		s.writeAPIError(w, r, err)
		return
	}

	if err := s.cfg.Update(ctx, func(c *config.Config) error {
		resetConfigToUnconfigured(c)
		return nil
	}); err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	s.upstreamService().ClearCache("")
	s.auditEvent(r, "data.clear", "stats", jsonDetail(map[string]any{"backups": backups}))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "backups": backups})
}

// resetConfigToUnconfigured mirrors resetConfigToUnconfiguredState in
// lib/settings-write.mjs: keep the process/infrastructure settings and clear
// every domain section (users, plans, quota pools, schedules, ...).
//
// The legacy version also re-created an empty "默认方案" profile with an empty
// upstream. The Go config model validates that every plan has an upstream, so
// the closest valid representation is an empty Profiles map: the dashboard then
// shows the unconfigured state and the administrator creates a plan again.
func resetConfigToUnconfigured(c *config.Config) {
	version := c.Version
	if version == 0 {
		version = 1
	}
	// Infrastructure that must survive the reset: without server/database/admin
	// settings the process could not start or would lose its login credentials.
	infra := config.Config{
		Version:           version,
		Port:              c.Port,
		DashboardPassword: c.DashboardPassword,
		Server:            c.Server,
		Database:          c.Database,
		Redis:             c.Redis,
		State:             c.State,
		Blob:              c.Blob,
		Admin:             c.Admin,
		Log:               c.Log,
		Proxy:             c.Proxy,
	}
	*c = infra
	c.Users = map[string]*config.User{}
	c.QuotaPools = map[string]*config.QuotaPool{}
	c.Profiles = map[string]*config.Profile{}
}

// ---------------------------------------------------------------------------
// export（只读，不写库）
// ---------------------------------------------------------------------------

func (s *Server) handleDataExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()
	requested := normalizeSuffix(query.Get("profile"))
	cfg := s.cfg.Current()

	suffixes := make([]string, 0, len(cfg.Profiles))
	for suffix := range cfg.Profiles {
		norm := normalizeSuffix(suffix)
		if norm == "" {
			continue
		}
		if requested != "" && norm != requested {
			continue
		}
		suffixes = append(suffixes, norm)
	}
	sort.Strings(suffixes)
	if requested != "" && len(suffixes) == 0 {
		writeError(w, http.StatusNotFound, "not_found", "方案不存在")
		return
	}

	profiles := map[string]any{}
	for _, suffix := range suffixes {
		data, err := s.exportProfile(ctx, suffix)
		if err != nil {
			s.writeAPIError(w, r, err)
			return
		}
		profiles[suffix] = data
	}
	adjustments, err := s.exportQuotaAdjustHistory(ctx)
	if err != nil {
		s.writeAPIError(w, r, err)
		return
	}
	stamp := s.now().UTC().Format("20060102-150405")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"data-export-%s.json\"", stamp))
	writeJSON(w, http.StatusOK, map[string]any{
		"version":            1,
		"exportedAt":         s.now().UTC().Format(time.RFC3339),
		"profiles":           profiles,
		"quotaAdjustHistory": adjustments,
	})
}

func (s *Server) exportProfile(ctx context.Context, suffix string) (map[string]any, error) {
	users := map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT user_key, COALESCE(name,''), total_input, total_output, total_requests, cache_creation, cache_read, COALESCE(last_active,'') FROM users WHERE profile = ?"),
		suffix)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key, name, lastActive string
		var totalInput, totalOutput, totalRequests, cacheCreation, cacheRead int64
		if err := rows.Scan(&key, &name, &totalInput, &totalOutput, &totalRequests, &cacheCreation, &cacheRead, &lastActive); err != nil {
			_ = rows.Close()
			return nil, err
		}
		users[key] = map[string]any{
			"name":                name,
			"totalInputTokens":    totalInput,
			"totalOutputTokens":   totalOutput,
			"totalRequests":       totalRequests,
			"cacheCreationTokens": cacheCreation,
			"cacheReadTokens":     cacheRead,
			"lastActive":          lastActive,
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	daily, err := s.exportDaily(ctx, suffix)
	if err != nil {
		return nil, err
	}
	dailyModels, err := s.exportDailyModels(ctx, suffix)
	if err != nil {
		return nil, err
	}
	dailyHourly, err := s.exportDailyHourly(ctx, suffix)
	if err != nil {
		return nil, err
	}
	models, err := s.exportModels(ctx, suffix)
	if err != nil {
		return nil, err
	}
	hourly, err := s.exportHourly(ctx, suffix)
	if err != nil {
		return nil, err
	}
	errors, err := s.exportErrors(ctx, suffix)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"users":       users,
		"daily":       daily,
		"dailyModels": dailyModels,
		"dailyHourly": dailyHourly,
		"models":      models,
		"hourly":      hourly,
		"errors":      errors,
	}, nil
}

func (s *Server) exportDaily(ctx context.Context, suffix string) (map[string]any, error) {
	out := map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT date, user_key, input_tokens, output_tokens, requests, cache_creation, cache_read FROM usage_daily WHERE profile = ? ORDER BY date"),
		suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var date, key string
		var in, outT, req, cacheC, cacheR int64
		if err := rows.Scan(&date, &key, &in, &outT, &req, &cacheC, &cacheR); err != nil {
			return nil, err
		}
		byUser := ensureMap(out, date)
		byUser[key] = map[string]any{
			"inputTokens": in, "outputTokens": outT, "requests": req,
			"cacheCreationTokens": cacheC, "cacheReadTokens": cacheR,
		}
	}
	return out, rows.Err()
}

func (s *Server) exportDailyModels(ctx context.Context, suffix string) (map[string]any, error) {
	out := map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT date, user_key, model, input_tokens, output_tokens, requests FROM usage_daily_model WHERE profile = ? ORDER BY date"),
		suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var date, key, model string
		var in, outT, req int64
		if err := rows.Scan(&date, &key, &model, &in, &outT, &req); err != nil {
			return nil, err
		}
		byUser := ensureMap(out, date)
		byModel := ensureMap(byUser, key)
		byModel[model] = map[string]any{"inputTokens": in, "outputTokens": outT, "requests": req}
	}
	return out, rows.Err()
}

func (s *Server) exportDailyHourly(ctx context.Context, suffix string) (map[string]any, error) {
	out := map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT date, user_key, hour, requests, input_tokens, output_tokens, cache_creation, cache_read FROM usage_daily_hourly WHERE profile = ? ORDER BY date"),
		suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var date, key, hour string
		var req, in, outT, cacheC, cacheR int64
		if err := rows.Scan(&date, &key, &hour, &req, &in, &outT, &cacheC, &cacheR); err != nil {
			return nil, err
		}
		byUser := ensureMap(out, date)
		byHour := ensureMap(byUser, key)
		byHour[hour] = map[string]any{
			"requests": req, "inputTokens": in, "outputTokens": outT,
			"cacheCreationTokens": cacheC, "cacheReadTokens": cacheR,
		}
	}
	return out, rows.Err()
}

func (s *Server) exportModels(ctx context.Context, suffix string) (map[string]any, error) {
	out := map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT model, tokens, requests FROM usage_model WHERE profile = ?"),
		suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var tokens, req int64
		if err := rows.Scan(&model, &tokens, &req); err != nil {
			return nil, err
		}
		out[model] = map[string]any{"tokens": tokens, "requests": req}
	}
	return out, rows.Err()
}

func (s *Server) exportHourly(ctx context.Context, suffix string) (map[string]any, error) {
	out := map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT date, hour, requests, input_tokens, output_tokens, cache_creation, cache_read FROM usage_hourly WHERE profile = ? ORDER BY date"),
		suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var date, hour string
		var req, in, outT, cacheC, cacheR int64
		if err := rows.Scan(&date, &hour, &req, &in, &outT, &cacheC, &cacheR); err != nil {
			return nil, err
		}
		byHour := ensureMap(out, date)
		byHour[hour] = map[string]any{
			"requests": req, "inputTokens": in, "outputTokens": outT,
			"cacheCreationTokens": cacheC, "cacheReadTokens": cacheR,
		}
	}
	return out, rows.Err()
}

func (s *Server) exportErrors(ctx context.Context, suffix string) ([]map[string]any, error) {
	out := []map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT time, COALESCE(user_name,''), user_key, status_code, COALESCE(error,''), COALESCE(path,''), COALESCE(model,'') FROM errors WHERE profile = ? ORDER BY id DESC LIMIT 5000"),
		suffix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var at, userName, userKey, errText, path, model string
		var status int64
		if err := rows.Scan(&at, &userName, &userKey, &status, &errText, &path, &model); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"time": at, "user": userName, "userName": userName, "userKey": userKey,
			"statusCode": status, "error": errText, "path": path, "model": model,
		})
	}
	return out, rows.Err()
}

func (s *Server) exportQuotaAdjustHistory(ctx context.Context) ([]map[string]any, error) {
	out := []map[string]any{}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(
		"SELECT user_key, COALESCE(user_name,''), date, old_quota, new_quota, hit_rate, avg_daily_usage, auto, COALESCE(time,'') FROM quota_adjust_history ORDER BY id LIMIT 5000"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var userKey, userName, date, timeText string
		var oldQuota, newQuota, auto int64
		var hitRate, avgDaily float64
		if err := rows.Scan(&userKey, &userName, &date, &oldQuota, &newQuota, &hitRate, &avgDaily, &auto, &timeText); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"userKey": userKey, "userName": userName, "date": date,
			"oldQuota": oldQuota, "newQuota": newQuota, "hitRate": hitRate,
			"avgDailyUsage": avgDaily, "auto": auto != 0, "time": timeText,
		})
	}
	return out, rows.Err()
}

// ensureMap returns out[key] as map[string]any, creating it when absent.
func ensureMap(parent map[string]any, key string) map[string]any {
	if existing, ok := parent[key].(map[string]any); ok {
		return existing
	}
	created := map[string]any{}
	parent[key] = created
	return created
}
