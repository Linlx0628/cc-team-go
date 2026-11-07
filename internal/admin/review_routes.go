package admin

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
	"cc-team-go/internal/notifier"
	"cc-team-go/internal/review"
)

// reviewRoutes wires the code-review REST surface (admin + member + webhook)
// into the control-plane mux. It is created by New and mounted by Register so
// admin.go only needs a two-line change (see NOTES.md).
type reviewRoutes struct {
	s   *Server
	svc *review.Service

	// lastPush is the per-repo webhook debounce window (old Node kept it in
	// process memory). Reset by a restart; the window is fixed (not extended).
	lastPush map[string]time.Time
	// rate is the member-trigger 60s window. review.Service.CheckTriggerRate
	// has a nil-map bug in the current wave-1 drop (triggerAt is never
	// initialised), so the admin layer keeps its own window until review
	// fixes it. TODO: delegate to the service once the init bug is fixed.
	rate map[string]time.Time
	mu   sync.Mutex
}

func newReviewRoutes(s *Server, svc *review.Service) *reviewRoutes {
	return &reviewRoutes{s: s, svc: svc, lastPush: map[string]time.Time{}, rate: map[string]time.Time{}}
}

// register mounts every code-review endpoint. Both the current REST shape
// (task-15 contract) and the legacy Node shape (OpenAPI + cc-team-vue) are
// registered: the SPA and the published OpenAPI still speak the legacy paths.
func (rr *reviewRoutes) register(mux *http.ServeMux) {
	s := rr.s

	// ---- admin reads ----
	mux.Handle("GET /api/code-review/settings", s.adminRead(rr.handleSettingsGet))
	mux.Handle("GET /api/code-review/status", s.adminRead(rr.handleStatus))
	mux.Handle("GET /api/code-review/standard", s.adminRead(rr.handleStandard))
	mux.Handle("GET /api/code-review/repos", s.adminRead(rr.handleReposList))
	mux.Handle("GET /api/code-review/runs", s.adminRead(rr.handleRunsList))
	mux.Handle("GET /api/code-review/runs/{id}", s.adminRead(rr.handleRunGetPath))
	mux.Handle("GET /api/code-review/run", s.adminRead(rr.handleRunGetQuery))
	mux.Handle("GET /api/code-review/report/{id}", s.adminRead(rr.handleReportPath))
	mux.Handle("GET /api/code-review/report", s.adminRead(rr.handleReportQuery))
	mux.Handle("GET /api/code-review/notify-test", s.adminRead(rr.handleNotifyTest))

	// ---- admin writes ----
	mux.Handle("POST /api/code-review/settings", s.adminWrite(rr.handleSettingsSave))
	mux.Handle("POST /api/code-review/repos", s.adminWrite(rr.handleRepoCreate))
	mux.Handle("DELETE /api/code-review/repos", s.adminWrite(rr.handleRepoDeleteQuery))
	mux.Handle("POST /api/code-review/repos/save", s.adminWrite(rr.handleRepoSaveLegacy))
	mux.Handle("POST /api/code-review/repos/delete", s.adminWrite(rr.handleRepoDeleteBody))
	mux.Handle("POST /api/code-review/repos/test", s.adminWrite(rr.handleRepoTest))
	mux.Handle("POST /api/code-review/repos/branches", s.adminWrite(rr.handleRepoBranches))
	mux.Handle("POST /api/code-review/runs/start", s.adminWrite(rr.handleRunStart))
	mux.Handle("POST /api/code-review/runs/cancel", s.adminWrite(rr.handleCancelQuery))
	mux.Handle("POST /api/code-review/runs/{id}/cancel", s.adminWrite(rr.handleCancelPath))
	mux.Handle("POST /api/code-review/runs/delete", s.adminWrite(rr.handleRunDelete))
	mux.Handle("POST /api/code-review/runs/resolve", s.adminWrite(rr.handleResolveQuery))
	mux.Handle("POST /api/code-review/runs/{id}/resolve", s.adminWrite(rr.handleResolvePath))
	mux.Handle("POST /api/code-review/runs/{id}/retry", s.adminWrite(rr.handleRunRetry))
	mux.Handle("POST /api/code-review/runs/notify", s.adminWrite(rr.handleRunNotify)) // legacy: id in body
	mux.Handle("POST /api/code-review/runs/{id}/notify", s.adminWrite(rr.handleRunNotify))
	mux.Handle("POST /api/code-review/comment/dismiss", s.adminWrite(rr.handleDismissBody))
	mux.Handle("POST /api/code-review/comment/{cid}/dismiss", s.adminWrite(rr.handleDismissPath))
	mux.Handle("POST /api/code-review/self-check", s.adminWrite(rr.handleSelfCheck))
	mux.Handle("POST /api/code-review/selfcheck", s.adminWrite(rr.handleSelfCheck))
	mux.Handle("POST /api/code-review/maintenance", s.adminWrite(rr.handleMaintenance))

	// ---- member / unauthenticated-by-session endpoints ----
	mux.HandleFunc("POST /api/code-review/trigger", rr.handleTrigger)
	mux.HandleFunc("POST /api/code-review/push", rr.handleWebhook)
	mux.HandleFunc("POST /api/code-review/webhook", rr.handleWebhook)
	mux.HandleFunc("GET /api/my-review", rr.handleMyReview)
	mux.HandleFunc("POST /api/my-review", rr.handleMyReview)
	mux.HandleFunc("GET /api/my-review/run", rr.handleMyReviewRun)
	mux.HandleFunc("POST /api/my-review/run", rr.handleMyReviewRun)
	mux.HandleFunc("POST /api/my-review/resolve", rr.handleMyReviewResolve)
	mux.HandleFunc("POST /api/my-review/comment/dismiss", rr.handleMyReviewDismiss)
	mux.HandleFunc("POST /api/my-review/seen", rr.handleMyReviewSeen)
}

// ---- shared plumbing ------------------------------------------------------

func (rr *reviewRoutes) requireService(w http.ResponseWriter) bool {
	if rr.svc == nil {
		writeError(w, http.StatusServiceUnavailable, "code_review_unavailable", "代码评审服务未接入(admin.Options.Review 为空)")
		return false
	}
	return true
}

// reviewErrorStatus maps the review package's sentinel errors to the HTTP
// contract used by the old Node implementation.
func reviewErrorStatus(err error) (int, string) {
	switch {
	case errors.Is(err, review.ErrDisabled):
		return http.StatusConflict, "code_review_disabled"
	case errors.Is(err, review.ErrRepoNotFound):
		return http.StatusNotFound, "repo_not_found"
	case errors.Is(err, review.ErrRunNotFound):
		return http.StatusNotFound, "run_not_found"
	case errors.Is(err, review.ErrCommentMissing):
		return http.StatusNotFound, "comment_not_found"
	case errors.Is(err, review.ErrInvalidRange):
		return http.StatusBadRequest, "invalid_range"
	case errors.Is(err, review.ErrInvalidBranch):
		return http.StatusBadRequest, "invalid_branch"
	case errors.Is(err, review.ErrRunNotFinished):
		return http.StatusBadRequest, "run_not_finished"
	case errors.Is(err, review.ErrNotTriggerable):
		return http.StatusForbidden, "not_triggerable"
	case errors.Is(err, review.ErrDiskFull):
		return http.StatusRequestEntityTooLarge, "disk_full"
	}
	return 0, ""
}

func (rr *reviewRoutes) writeReviewError(w http.ResponseWriter, r *http.Request, err error) {
	if status, code := reviewErrorStatus(err); status != 0 {
		writeError(w, status, code, err.Error())
		return
	}
	rr.s.writeAPIError(w, r, err)
}

func (rr *reviewRoutes) reviewReady(w http.ResponseWriter) (*review.Service, bool) {
	if !rr.requireService(w) {
		return nil, false
	}
	return rr.svc, true
}

func pathInt(r *http.Request, name string) (int64, bool) {
	raw := strings.TrimSpace(r.PathValue(name))
	if raw == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func queryInt(r *http.Request, name string) (int64, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func queryIntDefault(r *http.Request, name string, def int) int {
	if n, ok := queryInt(r, name); ok {
		return int(n)
	}
	return def
}

// ---- admin: status / standard / self-check / maintenance ------------------

func (rr *reviewRoutes) handleStatus(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	info, err := svc.Status(r.Context())
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	probe := svc.Probe(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"enabled":          info.Enabled,
		"workspaceDir":     info.WorkspaceDir,
		"queue":            info.Queue,
		"queued":           info.Queue,
		"running":          info.Running,
		"repos":            len(info.Repos),
		"repoList":         info.Repos,
		"todayTokens":      info.TodayTokens,
		"dailyTokenBudget": info.DailyTokenBudget,
		"budgetExhausted":  info.BudgetExhausted,
		"providerKeySet":   info.ProviderKeySet,
		"probe": map[string]any{
			"ocrInstalled": probe.OCRInstalled,
			"ocrVersion":   probe.OCRVersion,
			"gitInstalled": probe.GitInstalled,
			"gitVersion":   probe.GitVersion,
			"gitOk":        probe.GitOK,
		},
	})
}

func (rr *reviewRoutes) handleStandard(w http.ResponseWriter, r *http.Request) {
	std, err := review.LoadStandard("")
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	view := std.View()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"version":     view.Version,
		"versionFull": view.VersionFull,
		"bytes":       view.Bytes,
		"segments":    view.Segments,
		"rules":       view.Rules,
		"standard":    fmt.Sprintf("评审标准 v%s · %d 段 · %d 条命中规则", view.Version, len(view.Segments), len(view.Rules)),
	})
}

func (rr *reviewRoutes) handleSelfCheck(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	res := svc.SelfCheck(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              res.OK,
		"ocr":             res.OCR,
		"git":             res.Git,
		"providerKeySet":  res.ProviderKeySet,
		"workspaceOk":     res.WorkspaceOK,
		"standardVersion": res.StandardVer,
		"problems":        res.Problems,
	})
}

// handleNotifyTest is a read-only diagnostic: it reports which notification
// channels the current configuration would use. It never sends a message.
func (rr *reviewRoutes) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	cfg := rr.s.cfg.Current()
	n := cfg.Notifier
	channels := []map[string]any{
		{"channel": "feishu", "configured": strings.TrimSpace(n.FeishuWebhook) != ""},
		{"channel": "dingtalk", "configured": strings.TrimSpace(n.DingtalkWebhook) != ""},
		{"channel": "wecom", "configured": strings.TrimSpace(n.WecomWebhook) != ""},
		{"channel": "serverchan", "configured": strings.TrimSpace(n.ServerchanSendKey) != ""},
		{"channel": "bark", "configured": strings.TrimSpace(n.BarkDeviceKey) != ""},
		{"channel": "email", "configured": strings.TrimSpace(n.SMTPHost) != "" && strings.TrimSpace(n.SMTPFrom) != ""},
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"dryRun":      true,
		"enabled":     n.Enabled,
		"notifyOn":    cfg.CodeReview.NotifyOn,
		"channels":    channels,
		"note":        "通知发送由通知子系统负责；此处只做配置诊断，不发送真实消息",
		"reviewCount": len(cfg.CodeReview.Repos),
	})
}

func (rr *reviewRoutes) handleMaintenance(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	deleted, err := svc.Prune(r.Context(), time.Now())
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	rr.s.auditEvent(r, "code-review.maintenance", "codeReview", fmt.Sprintf("deleted=%d", deleted))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted})
}

// ---- admin: runs ----------------------------------------------------------

func (rr *reviewRoutes) handleRunsList(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	limit := queryIntDefault(r, "limit", 50)
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := queryIntDefault(r, "offset", 0)
	if offset < 0 {
		offset = 0
	}
	repoID := strings.TrimSpace(r.URL.Query().Get("repo"))
	status := review.Status(strings.TrimSpace(r.URL.Query().Get("status")))
	list, err := svc.ListRuns(r.Context(), repoID, status, limit, offset)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"rows":  runViews(list.Runs),
		"total": list.Total,
	})
}

func (rr *reviewRoutes) handleRunGetPath(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid run id")
		return
	}
	rr.writeRunDetail(w, r, id)
}

func (rr *reviewRoutes) handleRunGetQuery(w http.ResponseWriter, r *http.Request) {
	id, ok := queryInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	rr.writeRunDetail(w, r, id)
}

func (rr *reviewRoutes) writeRunDetail(w http.ResponseWriter, r *http.Request, id int64) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	run, err := svc.GetRun(r.Context(), id)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	if run == nil {
		writeError(w, http.StatusNotFound, "run_not_found", review.ErrRunNotFound.Error())
		return
	}
	limit := queryIntDefault(r, "commentsLimit", 200)
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	comments, err := svc.ListComments(r.Context(), id, limit, 0)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"run":      runView(run),
		"comments": commentViews(comments),
	})
}

// handleRunStart is the legacy admin "start a review" endpoint.
func (rr *reviewRoutes) handleRunStart(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	var body struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
		From   string `json:"from"`
		To     string `json:"to"`
	}
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	repoID := strings.TrimSpace(body.Repo)
	if repoID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "repo is required")
		return
	}
	res, err := svc.Enqueue(r.Context(), repoID, review.EnqueueOptions{
		Trigger: review.TriggerManual,
		Actor:   rr.s.actor(r),
		Branch:  strings.TrimSpace(body.Branch),
		From:    strings.TrimSpace(body.From),
		To:      strings.TrimSpace(body.To),
	})
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	rr.s.auditEvent(r, "code-review.run.start", repoID, fmt.Sprintf("runId=%d", res.RunID))
	rr.writeEnqueueResult(w, res)
}

func (rr *reviewRoutes) writeEnqueueResult(w http.ResponseWriter, res *review.EnqueueResult) {
	status := http.StatusAccepted
	if res.Deduped || res.Skipped {
		status = http.StatusOK
	}
	out := map[string]any{
		"ok":        true,
		"runId":     res.RunID,
		"deduped":   res.Deduped,
		"skipped":   res.Skipped,
		"triggered": !res.Deduped && !res.Skipped,
	}
	if res.Note != "" {
		out["note"] = res.Note
	}
	writeJSON(w, status, out)
}

func (rr *reviewRoutes) handleCancelPath(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid run id")
		return
	}
	rr.cancelRun(w, r, id)
}

func (rr *reviewRoutes) handleCancelQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID int64 `json:"id"`
	}
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	if body.ID <= 0 {
		if id, ok := queryInt(r, "id"); ok {
			body.ID = id
		}
	}
	if body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	rr.cancelRun(w, r, body.ID)
}

func (rr *reviewRoutes) cancelRun(w http.ResponseWriter, r *http.Request, id int64) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	res, err := svc.Cancel(r.Context(), id)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	rr.s.auditEvent(r, "code-review.run.cancel", fmt.Sprintf("#%d", id), "")
	out := map[string]any{"ok": true, "canceled": res.Canceled, "wasRunning": res.WasRunning}
	if res.Note != "" {
		out["note"] = res.Note
	}
	if res.Run != nil {
		out["run"] = runView(res.Run)
	}
	writeJSON(w, http.StatusOK, out)
}

func (rr *reviewRoutes) handleResolvePath(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid run id")
		return
	}
	rr.resolveRun(w, r, id)
}

func (rr *reviewRoutes) handleResolveQuery(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID       int64 `json:"id"`
		Resolved *bool `json:"resolved"`
	}
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	if body.ID <= 0 {
		if id, ok := queryInt(r, "id"); ok {
			body.ID = id
		}
	}
	if body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	resolved := true
	if body.Resolved != nil {
		resolved = *body.Resolved
	}
	rr.resolveRunValue(w, r, body.ID, resolved)
}

func (rr *reviewRoutes) resolveRun(w http.ResponseWriter, r *http.Request, id int64) {
	resolved := true
	if r.ContentLength > 0 {
		var body struct {
			Resolved *bool `json:"resolved"`
		}
		if !readJSON(w, r, &body, 1<<20) {
			return
		}
		if body.Resolved != nil {
			resolved = *body.Resolved
		}
	}
	rr.resolveRunValue(w, r, id, resolved)
}

func (rr *reviewRoutes) resolveRunValue(w http.ResponseWriter, r *http.Request, id int64, resolved bool) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	run, err := svc.SetResolved(r.Context(), id, resolved, rr.s.actor(r))
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	rr.s.auditEvent(r, "code-review.run.resolve", fmt.Sprintf("#%d", id), fmt.Sprintf("resolved=%v", resolved))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"run": map[string]any{
			"id":         run.ID,
			"resolved":   run.Resolved,
			"resolvedAt": run.ResolvedAt,
			"resolvedBy": run.ResolvedBy,
		},
	})
}

func (rr *reviewRoutes) handleRunDelete(w http.ResponseWriter, r *http.Request) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	var body struct {
		ID int64 `json:"id"`
	}
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	if body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	res, err := svc.DeleteRun(r.Context(), body.ID)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	if res == nil {
		writeError(w, http.StatusNotFound, "run_not_found", review.ErrRunNotFound.Error())
		return
	}
	if res.InFlight {
		writeError(w, http.StatusBadRequest, "run_in_flight", "这次评审还在进行中,请先取消再删除")
		return
	}
	rr.s.auditEvent(r, "code-review.run.delete", fmt.Sprintf("#%d", body.ID), "")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": body.ID})
}

// handleRunRetry re-queues the scope of an existing run (manual re-review).
func (rr *reviewRoutes) handleRunRetry(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid run id")
		return
	}
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	run, err := svc.GetRun(r.Context(), id)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	if run == nil {
		writeError(w, http.StatusNotFound, "run_not_found", review.ErrRunNotFound.Error())
		return
	}
	opts := review.EnqueueOptions{
		Trigger: review.TriggerManual,
		Actor:   rr.s.actor(r),
		Branch:  run.Branch,
		Dedupe:  true,
	}
	if run.RangeSource == "manual" && run.FromCommit != "" && run.ToCommit != "" {
		opts.From, opts.To = run.FromCommit, run.ToCommit
	}
	res, err := svc.Enqueue(r.Context(), run.RepoID, opts)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	rr.s.auditEvent(r, "code-review.run.retry", fmt.Sprintf("#%d", id), fmt.Sprintf("runId=%d", res.RunID))
	rr.writeEnqueueResult(w, res)
}

// handleRunNotify re-sends one run's result through the configured notification
// channels (manual resend from the admin UI).
func (rr *reviewRoutes) handleRunNotify(w http.ResponseWriter, r *http.Request) {
	// New REST route carries the id in the path; the legacy route posts {id}.
	id, ok := pathInt(r, "id")
	if !ok {
		var body struct {
			ID int64 `json:"id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err == nil && body.ID > 0 {
			id, ok = body.ID, true
		}
	}
	if !ok || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid run id")
		return
	}
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	run, err := svc.GetRun(r.Context(), id)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	if rr.s.notifier == nil {
		writeError(w, http.StatusNotImplemented, "review_notify_unavailable",
			"通知渠道未配置")
		return
	}
	title := fmt.Sprintf("代码评审 #%d", run.ID)
	if run.RepoName != "" {
		title += " · " + run.RepoName
	}
	text := fmt.Sprintf("状态：%s\n问题数量：%d\n审查文件：%d", run.Status, run.CommentsCount, run.FilesReviewed)
	if run.Note != "" {
		text += "\n说明：" + run.Note
	}
	if run.Error != "" {
		text += "\n错误：" + run.Error
	}
	rr.s.notifier.Notify(r.Context(), notifier.Event{
		Kind:      notifier.KindCodeReview,
		Title:     title,
		Text:      text,
		DedupeKey: fmt.Sprintf("review:admin-notify:%d:%d", run.ID, rr.s.now().UnixMilli()),
		DedupeTTL: time.Minute,
		Force:     true,
	})
	rr.s.auditEvent(r, "code-review.run.notify", fmt.Sprintf("#%d", id), fmt.Sprintf("runId=%d", id))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "runId": id,
		"message": fmt.Sprintf("已发送评审结果通知（运行 #%d）", id),
	})
}

// ---- admin: comments ------------------------------------------------------

func (rr *reviewRoutes) handleDismissPath(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "cid")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid comment id")
		return
	}
	rr.dismissComment(w, r, id)
}

func (rr *reviewRoutes) handleDismissBody(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID        int64  `json:"id"`
		Dismissed *bool  `json:"dismissed"`
		Reason    string `json:"reason"`
	}
	if !readJSON(w, r, &body, 1<<20) {
		return
	}
	if body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	dismissed := true
	if body.Dismissed != nil {
		dismissed = *body.Dismissed
	}
	rr.dismissCommentValue(w, r, body.ID, dismissed, body.Reason)
}

func (rr *reviewRoutes) dismissComment(w http.ResponseWriter, r *http.Request, id int64) {
	dismissed := true
	reason := ""
	if r.ContentLength > 0 {
		var body struct {
			Dismissed *bool  `json:"dismissed"`
			Reason    string `json:"reason"`
		}
		if !readJSON(w, r, &body, 1<<20) {
			return
		}
		if body.Dismissed != nil {
			dismissed = *body.Dismissed
		}
		reason = body.Reason
	}
	rr.dismissCommentValue(w, r, id, dismissed, reason)
}

func (rr *reviewRoutes) dismissCommentValue(w http.ResponseWriter, r *http.Request, id int64, dismissed bool, reason string) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	comment, err := svc.SetCommentDismissed(r.Context(), id, dismissed, reason, rr.s.actor(r))
	if err != nil {
		if errors.Is(err, review.ErrCommentMissing) {
			writeError(w, http.StatusNotFound, "comment_not_found", err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	rr.s.auditEvent(r, "code-review.comment.dismiss", fmt.Sprintf("#%d", id), fmt.Sprintf("dismissed=%v", dismissed))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "comment": commentView(comment)})
}

// ---- admin: report --------------------------------------------------------

func (rr *reviewRoutes) handleReportPath(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid run id")
		return
	}
	rr.writeReport(w, r, id)
}

func (rr *reviewRoutes) handleReportQuery(w http.ResponseWriter, r *http.Request) {
	id, ok := queryInt(r, "id")
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	rr.writeReport(w, r, id)
}

func (rr *reviewRoutes) writeReport(w http.ResponseWriter, r *http.Request, id int64) {
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	run, err := svc.GetRun(r.Context(), id)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	if run == nil {
		writeError(w, http.StatusNotFound, "run_not_found", review.ErrRunNotFound.Error())
		return
	}
	comments, err := svc.ListComments(r.Context(), id, 500, 0)
	if err != nil {
		rr.s.writeAPIError(w, r, err)
		return
	}
	repo := rr.configRepo(run.RepoID)
	html := review.BuildReportHTML(run, comments, repo, run.Coverage)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fmt.Sprintf("code-review-run-%d.html", id)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(html))
}

// ---- member auth helpers --------------------------------------------------

func (rr *reviewRoutes) memberFromRequest(r *http.Request) (*auth.Member, string, bool) {
	key := strings.TrimSpace(auth.ExtractVirtualKey(r))
	if key == "" {
		return nil, "", false
	}
	cfg := rr.s.cfg.Current()
	member, ok := auth.AuthenticateMember(cfg, key)
	if !ok || member == nil {
		return nil, key, false
	}
	return member, key, true
}

func writeMemberUnauthorized(w http.ResponseWriter) {
	writeError(w, http.StatusUnauthorized, "unauthorized", "认证失败：请提供有效的虚拟Key (Authorization: Bearer jx-...)")
}

// canTriggerRepo mirrors the old canTriggerRepo: the feature and repo are
// enabled, online triggering is on, and the member owns the repo.
func canTriggerRepo(cfg *config.Config, member *auth.Member, repo *config.ReviewRepo) bool {
	if cfg == nil || member == nil || repo == nil {
		return false
	}
	if !cfg.CodeReview.Enabled || !repo.Enabled || !repo.APITrigger {
		return false
	}
	return member.Super || listContains(repo.Members, member.Key)
}

func listContains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
