package admin

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/review"
)

// ---- request payloads -----------------------------------------------------

type reviewRepoPayload struct {
	ID          *string                 `json:"id"`
	Name        *string                 `json:"name"`
	Source      *string                 `json:"source"`
	URL         *string                 `json:"url"`
	LocalPath   *string                 `json:"localPath"`
	Branch      *string                 `json:"branch"`
	AuthType    *string                 `json:"authType"`
	Username    *string                 `json:"username"`
	Credential  *string                 `json:"credential"`
	Enabled     *bool                   `json:"enabled"`
	APITrigger  *bool                   `json:"apiTrigger"`
	PushTrigger *bool                   `json:"pushTrigger"`
	Members     *[]string               `json:"members"`
	Schedule    *reviewSchedulePayload  `json:"schedule"`
	Overrides   *reviewOverridesPayload `json:"overrides"`
}

type reviewSchedulePayload struct {
	Mode          *string `json:"mode"`
	IntervalHours *int    `json:"intervalHours"`
	At            *string `json:"at"`
	Weekdays      *[]int  `json:"weekdays"`
}

type reviewOverridesPayload struct {
	Exclude          *[]string `json:"exclude"`
	Background       *string   `json:"background"`
	TimeoutMinutes   *int      `json:"timeoutMinutes"`
	ColdStartCommits *int      `json:"coldStartCommits"`
}

func nowISO() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z") }

// ---- settings: read --------------------------------------------------------

func (rr *reviewRoutes) handleSettingsGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, rr.settingsView(rr.s.cfg.Current()))
}

func (rr *reviewRoutes) settingsView(cfg *config.Config) map[string]any {
	cr := cfg.CodeReview
	hasProviderKey := strings.TrimSpace(cr.ProviderKey) != ""
	hasWebhookSecret := strings.TrimSpace(cr.WebhookSecret) != ""
	repos := make([]reviewRepoView, 0, len(cr.Repos))
	for _, repo := range cr.Repos {
		if repo == nil {
			continue
		}
		repos = append(repos, repoView(repo))
	}
	standardVersion := ""
	if std, err := review.LoadStandard(""); err == nil {
		standardVersion = std.Version
	}
	return map[string]any{
		"ok":                        true,
		"enabled":                   cr.Enabled,
		"ocrPath":                   cr.OCRPath,
		"ocrConfigMode":             cr.OCRConfigMode,
		"workspaceDir":              cr.WorkspaceDir,
		"perRepoDiskLimitMB":        cr.PerRepoDiskLimitMB,
		"maxParallelJobs":           cr.MaxParallelJobs,
		"defaultTimeoutMinutes":     cr.DefaultTimeoutMinutes,
		"defaultConcurrency":        cr.DefaultConcurrency,
		"defaultEffort":             cr.DefaultEffort,
		"defaultMaxTokensBudget":    cr.DefaultMaxTokensBudget,
		"autoResumeRounds":          cr.AutoResumeRounds,
		"llmRequestTimeoutSeconds":  cr.LLMRequestTimeoutSeconds,
		"coldStartCommits":          cr.ColdStartCommits,
		"dailyTokenBudget":          cr.DailyTokenBudget,
		"runRetentionDays":          cr.RunRetentionDays,
		"keepRunsPerRepo":           cr.KeepRunsPerRepo,
		"storeComments":             cr.StoreComments,
		"notifyOn":                  cr.NotifyOn,
		"notifyCommitAuthor":        cr.NotifyCommitAuthor,
		"notifyMembers":             cr.NotifyMembers,
		"webhookDebounceSeconds":    cr.WebhookDebounceSeconds,
		"providerProfile":           cr.ProviderProfile,
		"providerName":              cr.ProviderName,
		"providerUrl":               cr.ProviderURL,
		"providerProtocol":          cr.ProviderProtocol,
		"providerModel":             cr.ProviderModel,
		"providerKey":               maskSecret(cr.ProviderKey),
		"hasProviderKey":            hasProviderKey,
		"webhookSecret":             maskSecret(cr.WebhookSecret),
		"hasWebhookSecret":          hasWebhookSecret,
		"background":                cr.Background,
		"language":                  cr.Language,
		"exclude":                   append([]string(nil), cr.Exclude...),
		"repos":                     repos,
		"reposCount":                len(repos),
		"gateEnabled":               cr.GateEnabled,
		"gateMaxUnresolvedRuns":     cr.GateMaxUnresolvedRuns,
		"gateMaxUnresolvedComments": cr.GateMaxUnresolvedComments,
		"gateToken":                 maskSecret(cr.GateToken),
		"hasGateToken":              strings.TrimSpace(cr.GateToken) != "",
		"standardVersion":           standardVersion,
	}
}

// ---- settings: write -------------------------------------------------------

func (rr *reviewRoutes) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	payload := body
	if nested, ok := body["codeReview"].(map[string]any); ok {
		payload = nested
	}
	err := rr.s.cfg.Update(r.Context(), func(next *config.Config) error {
		if v, ok := stringValue(payload["providerKey"]); ok && v != "" && !isMasked(v) {
			next.CodeReview.ProviderKey = v
		}
		if v, ok := stringValue(payload["webhookSecret"]); ok && v != "" && !isMasked(v) {
			next.CodeReview.WebhookSecret = v
		}
		if v, ok := boolValue(payload["gateEnabled"]); ok {
			next.CodeReview.GateEnabled = v
		}
		if v, ok := intValue(payload["gateMaxUnresolvedRuns"]); ok {
			next.CodeReview.GateMaxUnresolvedRuns = clampIntValue(v, 0, 1000000)
		}
		if v, ok := intValue(payload["gateMaxUnresolvedComments"]); ok {
			next.CodeReview.GateMaxUnresolvedComments = clampIntValue(v, 0, 1000000)
		}
		if v, ok := stringValue(payload["gateToken"]); ok && !isMasked(v) {
			next.CodeReview.GateToken = strings.TrimSpace(v)
		}
		if err := applyCodeReview(&next.CodeReview, payload); err != nil {
			return err
		}
		if reposRaw, ok := payload["repos"]; ok && reposRaw != nil {
			if err := applyReviewReposPayload(next, reposRaw); err != nil {
				return err
			}
		}
		return deriveReviewEndpoint(next)
	})
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	rr.syncServiceConfig()
	rr.s.auditEvent(r, "code-review.settings.save", "codeReview", "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"configVersion": rr.s.cfg.Version(),
		"settings":      rr.settingsView(rr.s.cfg.Current()),
	})
}

// applyReviewReposPayload accepts the full repos array embedded in a settings
// save. Missing entries keep their saved credential; entries not present in the
// payload are left untouched (partial settings saves are allowed).
func applyReviewReposPayload(next *config.Config, raw any) error {
	list, ok := raw.([]any)
	if !ok {
		return apiErrorf(http.StatusBadRequest, "invalid_request", "codeReview.repos must be an array")
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "codeReview.repos entries must be objects")
		}
		var p reviewRepoPayload
		if err := unmarshalInto(m, &p); err != nil {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "invalid repo entry: %v", err)
		}
		if _, err := upsertReviewRepo(next, &p); err != nil {
			return err
		}
	}
	return nil
}

// ---- repos: CRUD -----------------------------------------------------------

func (rr *reviewRoutes) handleReposList(w http.ResponseWriter, r *http.Request) {
	cfg := rr.s.cfg.Current()
	views := make([]reviewRepoView, 0, len(cfg.CodeReview.Repos))
	for _, repo := range cfg.CodeReview.Repos {
		if repo == nil {
			continue
		}
		views = append(views, repoView(repo))
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "repos": views})
}

func (rr *reviewRoutes) handleRepoCreate(w http.ResponseWriter, r *http.Request) {
	var p reviewRepoPayload
	if !readJSON(w, r, &p, 1<<20) {
		return
	}
	rr.saveRepoPayload(w, r, &p, "create")
}

func (rr *reviewRoutes) handleRepoSaveLegacy(w http.ResponseWriter, r *http.Request) {
	var p reviewRepoPayload
	if !readJSON(w, r, &p, 1<<20) {
		return
	}
	rr.saveRepoPayload(w, r, &p, "save")
}

func (rr *reviewRoutes) saveRepoPayload(w http.ResponseWriter, r *http.Request, p *reviewRepoPayload, action string) {
	var saved *config.ReviewRepo
	err := rr.s.cfg.Update(r.Context(), func(next *config.Config) error {
		repo, repoErr := upsertReviewRepo(next, p)
		if repoErr != nil {
			return repoErr
		}
		saved = repo
		return nil
	})
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	rr.syncServiceConfig()
	rr.s.auditEvent(r, "code-review.repo."+action, saved.ID, saved.Name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": saved.ID, "repo": repoView(saved)})
}

// upsertReviewRepo validates p and creates or updates one repo on next.
func upsertReviewRepo(next *config.Config, p *reviewRepoPayload) (*config.ReviewRepo, error) {
	cr := &next.CodeReview
	var repo *config.ReviewRepo
	if p.ID != nil && strings.TrimSpace(*p.ID) != "" {
		id := strings.TrimSpace(*p.ID)
		for _, candidate := range cr.Repos {
			if candidate != nil && candidate.ID == id {
				repo = candidate
				break
			}
		}
	}
	isNew := repo == nil
	if isNew {
		repo = &config.ReviewRepo{ID: newReviewRepoID(cr), CreatedAt: nowISO()}
		repo.Enabled = true
	}
	if err := applyRepoPayload(repo, p, isNew); err != nil {
		return nil, err
	}
	if isNew {
		cr.Repos = append(cr.Repos, repo)
	}
	return repo, nil
}

func applyRepoPayload(dst *config.ReviewRepo, p *reviewRepoPayload, isNew bool) error {
	if p.Name != nil {
		name := strings.TrimSpace(*p.Name)
		if len([]rune(name)) > 64 {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "仓库名称过长(最多 64 字)")
		}
		dst.Name = name
	}
	if p.Source != nil {
		source := strings.TrimSpace(*p.Source)
		switch source {
		case "remote", "local":
			dst.Source = source
		case "":
		default:
			return apiErrorf(http.StatusBadRequest, "invalid_request", "仓库来源只能是 remote 或 local")
		}
	}
	if dst.Source == "" {
		dst.Source = "remote"
	}
	if p.URL != nil {
		dst.URL = strings.TrimSpace(*p.URL)
	}
	if p.LocalPath != nil {
		dst.LocalPath = strings.TrimSpace(*p.LocalPath)
	}
	if dst.Source == "local" {
		if dst.LocalPath == "" {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "本地仓库必须填写绝对路径")
		}
		if !filepath.IsAbs(dst.LocalPath) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "本地仓库路径必须是绝对路径")
		}
		dst.URL = ""
	} else {
		if dst.URL == "" {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "远程仓库必须填写地址(https/ssh/git@)")
		}
		if !review.IsValidRepoURL(dst.URL) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "仓库地址不合法(仅支持 https://、ssh:// 或 git@ 开头)")
		}
	}
	if p.Branch != nil {
		branch := strings.TrimSpace(*p.Branch)
		if branch != "" && !review.IsValidBranch(branch) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "分支名不合法")
		}
		dst.Branch = branch
	}
	if p.AuthType != nil {
		switch strings.TrimSpace(*p.AuthType) {
		case "", "none":
			dst.AuthType = "none"
		case "token", "sshKey":
			dst.AuthType = strings.TrimSpace(*p.AuthType)
		default:
			return apiErrorf(http.StatusBadRequest, "invalid_request", "鉴权方式只能是 none、token 或 sshKey")
		}
	}
	if p.Username != nil {
		dst.Username = trimMaxRunes(strings.TrimSpace(*p.Username), 200)
	}
	if p.Credential != nil {
		credential := strings.TrimSpace(*p.Credential)
		// Masked or empty on update means "keep the stored credential".
		if !isMasked(credential) && (credential != "" || isNew) {
			dst.Credential = trimMaxRunes(credential, 500)
		}
	}
	if p.Enabled != nil {
		dst.Enabled = *p.Enabled
	}
	if p.APITrigger != nil {
		dst.APITrigger = *p.APITrigger
	}
	if p.PushTrigger != nil {
		dst.PushTrigger = *p.PushTrigger
	}
	if p.Members != nil {
		members, err := normalizeMembers(*p.Members)
		if err != nil {
			return err
		}
		dst.Members = members
	}
	if p.Schedule != nil {
		if err := applySchedulePayload(&dst.Schedule, p.Schedule); err != nil {
			return err
		}
	}
	if p.Overrides != nil {
		if err := applyOverridesPayload(&dst.Overrides, p.Overrides); err != nil {
			return err
		}
	}
	if dst.Name == "" {
		dst.Name = defaultRepoName(dst)
	}
	dst.UpdatedAt = nowISO()
	return nil
}

func applySchedulePayload(dst *config.ReviewSchedule, p *reviewSchedulePayload) error {
	if p.Mode != nil {
		switch mode := strings.TrimSpace(*p.Mode); mode {
		case "", "off":
			dst.Mode = "off"
		case "interval", "daily":
			dst.Mode = mode
		default:
			return apiErrorf(http.StatusBadRequest, "invalid_request", "定时模式只能是 off、interval 或 daily")
		}
	}
	if p.IntervalHours != nil {
		dst.IntervalHours = clampIntValue(*p.IntervalHours, 1, 168)
	}
	if p.At != nil {
		at := strings.TrimSpace(*p.At)
		if at != "" && !validScheduleAt(at) {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "定时时间格式必须是 HH:MM")
		}
		dst.At = at
	}
	if p.Weekdays != nil {
		days := normalizeWeekdays(*p.Weekdays)
		dst.Weekdays = days
	}
	if dst.IntervalHours == 0 {
		dst.IntervalHours = 6
	}
	if dst.At == "" {
		dst.At = "03:00"
	}
	return nil
}

func applyOverridesPayload(dst *config.ReviewOverrides, p *reviewOverridesPayload) error {
	if p.Exclude != nil {
		exclude := make([]string, 0, len(*p.Exclude))
		for _, v := range *p.Exclude {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			exclude = append(exclude, trimMaxRunes(v, 500))
			if len(exclude) >= 50 {
				break
			}
		}
		dst.Exclude = exclude
	}
	if p.Background != nil {
		bg := strings.TrimSpace(*p.Background)
		if len([]rune(bg)) > 20000 {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "业务背景最多 20000 字")
		}
		dst.Background = &bg
	}
	if p.TimeoutMinutes != nil {
		v := clampIntValue(*p.TimeoutMinutes, 2, 240)
		dst.TimeoutMinutes = &v
	}
	if p.ColdStartCommits != nil {
		v := clampIntValue(*p.ColdStartCommits, 1, 500)
		dst.ColdStartCommits = &v
	}
	return nil
}

func normalizeMembers(in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, raw := range in {
		key := strings.TrimSpace(raw)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, key)
		if len(out) > 200 {
			return nil, apiErrorf(http.StatusBadRequest, "invalid_request", "仓库成员最多 200 个")
		}
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func normalizeWeekdays(in []int) []int {
	seen := map[int]bool{}
	out := make([]int, 0, len(in))
	for _, d := range in {
		if d < 1 || d > 7 || seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	sort.Ints(out)
	return out
}

func defaultRepoName(repo *config.ReviewRepo) string {
	if repo.Source == "local" && repo.LocalPath != "" {
		return filepath.Base(repo.LocalPath)
	}
	raw := strings.TrimSuffix(strings.TrimSuffix(repo.URL, "/"), ".git")
	if i := strings.LastIndexAny(raw, "/:"); i >= 0 && i+1 < len(raw) {
		return raw[i+1:]
	}
	return repo.ID
}

func newReviewRepoID(cr *config.CodeReviewConfig) string {
	for i := 0; i < 8; i++ {
		buf := make([]byte, 4)
		if _, err := rand.Read(buf); err != nil {
			break
		}
		id := hex.EncodeToString(buf)
		used := false
		for _, repo := range cr.Repos {
			if repo != nil && repo.ID == id {
				used = true
				break
			}
		}
		if !used {
			return id
		}
	}
	return fmt.Sprintf("repo-%d", time.Now().UnixNano())
}

func (rr *reviewRoutes) handleRepoDeleteQuery(w http.ResponseWriter, r *http.Request) {
	rr.deleteRepo(w, r, strings.TrimSpace(r.URL.Query().Get("id")))
}

func (rr *reviewRoutes) handleRepoDeleteBody(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	rr.deleteRepo(w, r, strings.TrimSpace(body.ID))
}

func (rr *reviewRoutes) deleteRepo(w http.ResponseWriter, r *http.Request, id string) {
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	found := false
	err := rr.s.cfg.Update(r.Context(), func(next *config.Config) error {
		repos := make([]*config.ReviewRepo, 0, len(next.CodeReview.Repos))
		for _, repo := range next.CodeReview.Repos {
			if repo != nil && repo.ID == id {
				found = true
				continue
			}
			repos = append(repos, repo)
		}
		if !found {
			return apiErrorf(http.StatusNotFound, "repo_not_found", "仓库不存在")
		}
		next.CodeReview.Repos = repos
		return nil
	})
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	rr.syncServiceConfig()
	rr.s.auditEvent(r, "code-review.repo.delete", id, "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

// ---- repos: test / branches ------------------------------------------------

func (rr *reviewRoutes) handleRepoTest(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	repo, err := rr.repoForProbe(w, r)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	if err := svc.TestRepo(r.Context(), repo); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "连接正常"})
}

func (rr *reviewRoutes) handleRepoBranches(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	repo, err := rr.repoForProbe(w, r)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	branches, err := svc.ListBranches(r.Context(), repo)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "branches": []string{}, "error": err.Error()})
		return
	}
	if branches == nil {
		branches = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "branches": branches})
}

// repoForProbe resolves the repo from the saved config when id is given, or
// builds an ad-hoc repo from the posted form values (old repos/test contract).
func (rr *reviewRoutes) repoForProbe(w http.ResponseWriter, r *http.Request) (review.Repo, error) {
	var body struct {
		ID         string `json:"id"`
		Source     string `json:"source"`
		URL        string `json:"url"`
		LocalPath  string `json:"localPath"`
		Branch     string `json:"branch"`
		AuthType   string `json:"authType"`
		Username   string `json:"username"`
		Credential string `json:"credential"`
	}
	if r.ContentLength > 0 {
		if !readJSON(w, r, &body, 1<<20) {
			return review.Repo{}, apiErrorf(http.StatusBadRequest, "invalid_request", "invalid body")
		}
	}
	if id := strings.TrimSpace(body.ID); id != "" {
		if saved := rr.configRepo(id); saved != nil {
			return *saved, nil
		}
	}
	repo := &config.ReviewRepo{
		Source:     strings.TrimSpace(body.Source),
		URL:        strings.TrimSpace(body.URL),
		LocalPath:  strings.TrimSpace(body.LocalPath),
		Branch:     strings.TrimSpace(body.Branch),
		AuthType:   strings.TrimSpace(body.AuthType),
		Username:   strings.TrimSpace(body.Username),
		Credential: strings.TrimSpace(body.Credential),
	}
	if repo.Source == "" {
		repo.Source = "remote"
	}
	if repo.Source == "remote" && !review.IsValidRepoURL(repo.URL) {
		return review.Repo{}, apiErrorf(http.StatusBadRequest, "invalid_request", "仓库地址不合法(仅支持 https://、ssh:// 或 git@ 开头)")
	}
	if repo.Source == "local" && !filepath.IsAbs(repo.LocalPath) {
		return review.Repo{}, apiErrorf(http.StatusBadRequest, "invalid_request", "本地仓库路径必须是绝对路径")
	}
	if repo.AuthType == "" {
		repo.AuthType = "none"
	}
	return cfgRepoToReview(repo), nil
}

// ---- config <-> review helpers --------------------------------------------

func cfgRepoToReview(r *config.ReviewRepo) review.Repo {
	if r == nil {
		return review.Repo{}
	}
	out := review.Repo{
		ID:          r.ID,
		Name:        r.Name,
		Source:      r.Source,
		URL:         r.URL,
		LocalPath:   r.LocalPath,
		Branch:      r.Branch,
		AuthType:    r.AuthType,
		Credential:  r.Credential,
		Username:    r.Username,
		Members:     append([]string(nil), r.Members...),
		APITrigger:  r.APITrigger,
		PushTrigger: r.PushTrigger,
		CreatedAt:   r.CreatedAt,
		UpdatedAt:   r.UpdatedAt,
		Schedule: review.Schedule{
			Mode:          r.Schedule.Mode,
			IntervalHours: r.Schedule.IntervalHours,
			At:            r.Schedule.At,
			Weekdays:      append([]int(nil), r.Schedule.Weekdays...),
		},
		Overrides: review.Overrides{
			Exclude: append([]string(nil), r.Overrides.Exclude...),
		},
	}
	enabled := r.Enabled
	out.Enabled = &enabled
	if r.Overrides.Background != nil {
		out.Overrides.Background = *r.Overrides.Background
	}
	if r.Overrides.TimeoutMinutes != nil {
		out.Overrides.TimeoutMinutes = *r.Overrides.TimeoutMinutes
	}
	if r.Overrides.ColdStartCommits != nil {
		out.Overrides.ColdStartCommits = *r.Overrides.ColdStartCommits
	}
	return out
}

// configRepo returns the review runtime shape of one saved repo (nil when the
// repo was deleted from configuration but old runs still reference it).
func (rr *reviewRoutes) configRepo(repoID string) *review.Repo {
	cfg := rr.s.cfg.Current()
	for _, repo := range cfg.CodeReview.Repos {
		if repo != nil && repo.ID == repoID {
			rp := cfgRepoToReview(repo)
			return &rp
		}
	}
	return nil
}

// deriveReviewEndpoint pins the review provider to the selected profile. The
// old Node implementation did the same: the endpoint must carry the profile
// suffix so the review key is billed against the selected upstream instead of
// falling into the profile-group failover.
func deriveReviewEndpoint(cfg *config.Config) error {
	port := cfg.Port
	if port <= 0 {
		port = 6789
	}
	cr := &cfg.CodeReview
	profileName := strings.TrimSpace(cr.ProviderProfile)
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	protocol := "anthropic"
	if profileName != "" {
		profile := cfg.Profiles[profileName]
		if profile == nil {
			return apiErrorf(http.StatusBadRequest, "invalid_request", "评审方案「%s」不存在", profileName)
		}
		if profile.Protocol == config.ProtocolResponses {
			protocol = "responses"
		}
		if suffix := strings.TrimSpace(profile.Suffix); suffix != "" {
			base += "/" + strings.TrimPrefix(suffix, "/")
		}
		if strings.TrimSpace(cr.ProviderModel) == "" && len(profile.AllowedModels) > 0 {
			cr.ProviderModel = profile.AllowedModels[0]
		}
	}
	cr.ProviderName = "cc-team"
	cr.ProviderProtocol = protocol
	if protocol == "responses" {
		cr.ProviderURL = base + "/v1/responses"
	} else {
		cr.ProviderURL = base + "/v1"
	}
	return nil
}

// syncServiceConfig pushes the saved config into the in-process review service
// so subsequent triggers/scheduling use the new settings without a restart.
func (rr *reviewRoutes) syncServiceConfig() {
	if rr.svc == nil {
		return
	}
	cfg := rr.s.cfg.Current()
	rc := review.FromCodeReviewConfig(cfg.CodeReview, cfg.Port)
	if cfg.CodeReview.ProviderProtocol == "responses" {
		rc.ProviderProtocol = "openai-responses"
	}
	rr.svc.UpdateConfig(rc, cfg.Port)
}

// ---- small helpers --------------------------------------------------------

func stringValue(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	return strings.TrimSpace(s), true
}

func trimMaxRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func clampIntValue(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}

func validScheduleAt(at string) bool {
	if len(at) != 5 || at[2] != ':' {
		return false
	}
	hour := (int(at[0]-'0') * 10) + int(at[1]-'0')
	minute := (int(at[3]-'0') * 10) + int(at[4]-'0')
	if at[0] < '0' || at[0] > '9' || at[1] < '0' || at[1] > '9' || at[3] < '0' || at[3] > '9' || at[4] < '0' || at[4] > '9' {
		return false
	}
	return hour >= 0 && hour <= 23 && minute >= 0 && minute <= 59
}
