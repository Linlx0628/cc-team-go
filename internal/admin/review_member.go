package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"cc-team-go/internal/auth"
	"cc-team-go/internal/config"
	"cc-team-go/internal/review"
)

// ---- trigger ---------------------------------------------------------------

type triggerBody struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// handleTrigger is the member-facing CI/MCP trigger endpoint. A member key may
// trigger every repo it belongs to, or one named repo.
func (rr *reviewRoutes) handleTrigger(w http.ResponseWriter, r *http.Request) {
	member, key, ok := rr.memberFromRequest(r)
	if !ok {
		writeMemberUnauthorized(w)
		return
	}
	if _, ok := rr.reviewReady(w); !ok {
		return
	}
	var body triggerBody
	raw, err := readBody(w, r, 10_000)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body too large")
		return
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
			return
		}
	}
	rr.triggerForMember(w, r, member, key, body.Repo)
}

func (rr *reviewRoutes) triggerForMember(w http.ResponseWriter, r *http.Request, member *auth.Member, key, repoName string) {
	svc := rr.svc
	cfg := rr.s.cfg.Current()
	if !cfg.CodeReview.Enabled {
		writeError(w, http.StatusConflict, "code_review_disabled", "代码评审功能未启用")
		return
	}
	repoName = strings.TrimSpace(repoName)
	if repoName != "" {
		repo := findRepoByNameOrID(cfg, repoName)
		if repo == nil {
			writeError(w, http.StatusNotFound, "repo_not_found", "仓库「"+trimMaxRunes(repoName, 64)+"」不在白名单里")
			return
		}
		if !repo.Enabled {
			writeError(w, http.StatusForbidden, "repo_disabled", "仓库「"+repo.Name+"」已停用")
			return
		}
		if !repo.APITrigger {
			writeError(w, http.StatusForbidden, "trigger_disabled", "仓库「"+repo.Name+"」未开启在线触发（在设置页里打开）")
			return
		}
		if !member.Super && !listContains(repo.Members, member.Key) {
			writeError(w, http.StatusForbidden, "not_repo_member", "你不在仓库「"+repo.Name+"」的成员名单里，无法触发")
			return
		}
		if !rr.allowTrigger(w, key) {
			return
		}
		res, err := svc.Enqueue(r.Context(), repo.ID, review.EnqueueOptions{
			Trigger: review.TriggerAPI,
			Actor:   memberActor(member),
		})
		if err != nil {
			rr.writeReviewError(w, r, err)
			return
		}
		rr.auditMember(r, member, "code-review.trigger.api", repo.ID, "run#"+strconv.FormatInt(res.RunID, 10))
		writeTriggerResult(w, repo.ID, res)
		return
	}

	candidates := make([]*config.ReviewRepo, 0, len(cfg.CodeReview.Repos))
	for _, repo := range cfg.CodeReview.Repos {
		if canTriggerRepo(cfg, member, repo) {
			candidates = append(candidates, repo)
		}
	}
	if len(candidates) == 0 {
		writeError(w, http.StatusForbidden, "not_repo_member",
			"你没有负责任何仓库，无法触发评审（请让管理员把你的 Key 加进仓库成员）")
		return
	}
	if !rr.allowTrigger(w, key) {
		return
	}
	results := make([]map[string]any, 0, len(candidates))
	for _, repo := range candidates {
		res, err := svc.Enqueue(r.Context(), repo.ID, review.EnqueueOptions{
			Trigger: review.TriggerAPI,
			Actor:   memberActor(member),
			Dedupe:  true,
		})
		if err != nil {
			results = append(results, map[string]any{"repoId": repo.ID, "error": err.Error()})
			continue
		}
		rr.auditMember(r, member, "code-review.trigger.api", repo.ID, "run#"+strconv.FormatInt(res.RunID, 10))
		results = append(results, map[string]any{
			"repoId":  repo.ID,
			"runId":   res.RunID,
			"deduped": res.Deduped,
			"skipped": res.Skipped,
			"note":    res.Note,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "triggered": true, "results": results})
}

func writeTriggerResult(w http.ResponseWriter, repoID string, res *review.EnqueueResult) {
	out := map[string]any{
		"ok":      true,
		"repoId":  repoID,
		"runId":   res.RunID,
		"deduped": res.Deduped,
		"skipped": res.Skipped,
	}
	if res.Note != "" {
		out["note"] = res.Note
	}
	status := http.StatusAccepted
	if res.Deduped || res.Skipped {
		out["triggered"] = false
		status = http.StatusOK
	} else {
		out["triggered"] = true
	}
	writeJSON(w, status, out)
}

func (rr *reviewRoutes) allowTrigger(w http.ResponseWriter, key string) bool {
	const minInterval = 60 * time.Second
	key = strings.TrimSpace(key)
	if key == "" {
		return true
	}
	now := time.Now()
	rr.mu.Lock()
	last, ok := rr.rate[key]
	if ok {
		if remaining := minInterval - now.Sub(last); remaining > 0 {
			retry := int((remaining + time.Second - 1) / time.Second)
			rr.mu.Unlock()
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeError(w, http.StatusTooManyRequests, "rate_limited",
				fmt.Sprintf("触发过于频繁，请 %d 秒后重试", retry))
			return false
		}
	}
	rr.rate[key] = now
	rr.mu.Unlock()
	return true
}

func memberActor(member *auth.Member) string {
	if member == nil {
		return "api"
	}
	if strings.TrimSpace(member.Name) != "" {
		return member.Name
	}
	return member.Key
}

// ---- member review views ---------------------------------------------------

// handleMyReview lists the repos the member owns plus the most recent visible
// runs and the unresolved-findings badge count.
func (rr *reviewRoutes) handleMyReview(w http.ResponseWriter, r *http.Request) {
	member, key, ok := rr.memberFromRequest(r)
	if !ok {
		writeMemberUnauthorized(w)
		return
	}
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	cfg := rr.s.cfg.Current()
	ctx := r.Context()
	email := rr.memberEmail(ctx, key)
	states := rr.repoStateMap(ctx)

	repos := make([]map[string]any, 0, len(cfg.CodeReview.Repos))
	for _, repo := range cfg.CodeReview.Repos {
		if repo == nil || !(member.Super || listContains(repo.Members, member.Key)) {
			continue
		}
		branch := repoBranchOf(repo)
		item := map[string]any{
			"id":                  repo.ID,
			"name":                repo.Name,
			"branch":              branch,
			"enabled":             repo.Enabled,
			"canTrigger":          canTriggerRepo(cfg, member, repo),
			"lastStatus":          "",
			"lastRunAt":           "",
			"lastCommit":          "",
			"consecutiveFailures": 0,
		}
		if st, ok := states[repoStateKey(repo.ID, branch)]; ok {
			item["lastStatus"] = st.LastStatus
			item["lastRunAt"] = st.LastRunAt
			item["lastCommit"] = st.LastCommit
			item["consecutiveFailures"] = st.ConsecutiveFailures
		}
		repos = append(repos, item)
	}

	all, err := svc.ListRuns(ctx, "", "", 200, 0)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	visible := make([]review.Run, 0, len(all.Runs))
	pending := 0
	for _, run := range all.Runs {
		if !memberCanSeeRun(cfg, member, email, &run, false) {
			continue
		}
		visible = append(visible, run)
		if run.CommentsCount > 0 && !run.Resolved {
			pending++
		}
	}
	limit := queryIntDefault(r, "limit", 20)
	if limit < 1 {
		limit = 1
	}
	if limit > 50 {
		limit = 50
	}
	if len(visible) > limit {
		visible = visible[:limit]
	}
	out := map[string]any{
		"ok":        true,
		"enabled":   cfg.CodeReview.Enabled,
		"pending":   pending,
		"emailGate": email == "",
		"repos":     repos,
		"runs":      runViews(visible),
	}
	if email == "" {
		out["note"] = "还没有登记评审邮箱，无法接收代码评审通知和按邮箱匹配他人触发的运行"
	}
	writeJSON(w, http.StatusOK, out)
}

// handleMyReviewRun serves GET /api/my-review/run?id= and
// POST /api/my-review/run (detail when id is given, trigger when repo is
// given).
func (rr *reviewRoutes) handleMyReviewRun(w http.ResponseWriter, r *http.Request) {
	member, key, ok := rr.memberFromRequest(r)
	if !ok {
		writeMemberUnauthorized(w)
		return
	}
	if _, ok := rr.reviewReady(w); !ok {
		return
	}
	cfg := rr.s.cfg.Current()
	email := rr.memberEmail(r.Context(), key)
	var body struct {
		ID     int64  `json:"id"`
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
		From   string `json:"from"`
		To     string `json:"to"`
	}
	raw, err := readBody(w, r, 10_000)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body too large")
		return
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
			return
		}
	}
	if r.Method == http.MethodPost && strings.TrimSpace(body.Repo) != "" {
		rr.triggerForMember(w, r, member, key, body.Repo)
		return
	}
	id := body.ID
	if id == 0 {
		id = queryInt64(r, "id")
	}
	run, err := rr.svc.GetRun(r.Context(), id)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	if run == nil || !memberCanSeeRun(cfg, member, email, run, false) {
		writeError(w, http.StatusNotFound, "run_not_found", "运行不存在")
		return
	}
	comments, err := rr.svc.ListComments(r.Context(), run.ID, 500, 0)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": runView(run), "comments": commentViews(comments)})
}

// handleMyReviewResolve toggles the run-level resolved flag for a run the
// member can see. Visibility ignores the hidden-status rule because the old
// implementation allowed flagging terminal failures too.
func (rr *reviewRoutes) handleMyReviewResolve(w http.ResponseWriter, r *http.Request) {
	member, key, ok := rr.memberFromRequest(r)
	if !ok {
		writeMemberUnauthorized(w)
		return
	}
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	var body struct {
		ID       int64 `json:"id"`
		Resolved *bool `json:"resolved"`
	}
	if !readJSON(w, r, &body, 10_000) {
		return
	}
	if body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	cfg := rr.s.cfg.Current()
	email := rr.memberEmail(r.Context(), key)
	run, err := svc.GetRun(r.Context(), body.ID)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	if run == nil || !memberCanSeeRun(cfg, member, email, run, true) {
		writeError(w, http.StatusNotFound, "run_not_found", "运行不存在")
		return
	}
	resolved := true
	if body.Resolved != nil {
		resolved = *body.Resolved
	}
	updated, err := svc.SetResolved(r.Context(), body.ID, resolved, memberActor(member))
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run": map[string]any{
		"id":         updated.ID,
		"resolved":   updated.Resolved,
		"resolvedAt": updated.ResolvedAt,
		"resolvedBy": updated.ResolvedBy,
	}})
}

// handleMyReviewDismiss marks one comment as "will not fix" for the member.
func (rr *reviewRoutes) handleMyReviewDismiss(w http.ResponseWriter, r *http.Request) {
	member, key, ok := rr.memberFromRequest(r)
	if !ok {
		writeMemberUnauthorized(w)
		return
	}
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	var body struct {
		ID        int64  `json:"id"`
		Dismissed *bool  `json:"dismissed"`
		Reason    string `json:"reason"`
	}
	if !readJSON(w, r, &body, 10_000) {
		return
	}
	if body.ID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "id is required")
		return
	}
	cfg := rr.s.cfg.Current()
	email := rr.memberEmail(r.Context(), key)
	runID, err := rr.commentRunID(r.Context(), body.ID)
	if err != nil {
		writeError(w, http.StatusNotFound, "comment_not_found", "意见不存在")
		return
	}
	run, err := svc.GetRun(r.Context(), runID)
	if err != nil {
		rr.writeReviewError(w, r, err)
		return
	}
	if run == nil || !memberCanSeeRun(cfg, member, email, run, true) {
		writeError(w, http.StatusNotFound, "comment_not_found", "意见不存在")
		return
	}
	dismissed := true
	if body.Dismissed != nil {
		dismissed = *body.Dismissed
	}
	updated, err := svc.SetCommentDismissed(r.Context(), body.ID, dismissed, body.Reason, memberActor(member))
	if err != nil {
		if status, code := reviewErrorStatus(err); status != http.StatusInternalServerError {
			writeError(w, status, code, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "comment": commentView(updated)})
}

// handleMyReviewSeen records that the member has looked at the review section,
// which is the watermark for MCP code_review_findings?unseenOnly=1.
func (rr *reviewRoutes) handleMyReviewSeen(w http.ResponseWriter, r *http.Request) {
	member, key, ok := rr.memberFromRequest(r)
	if !ok {
		writeMemberUnauthorized(w)
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	ctx := r.Context()
	update := rr.s.d.Rebind(`UPDATE member_notify SET last_seen_review_at = ?, updated_at = ? WHERE user_key = ?`)
	res, err := rr.s.db.ExecContext(ctx, update, now, now, key)
	if err == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			insert := rr.s.d.Rebind(`INSERT INTO member_notify (user_key, enabled, last_seen_review_at, updated_at) VALUES (?, 1, ?, ?)`)
			_, _ = rr.s.db.ExecContext(ctx, insert, key, now, now)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "lastSeenReviewAt": now, "member": member.Name})
}

// ---- member helpers --------------------------------------------------------

func (rr *reviewRoutes) memberEmail(ctx context.Context, key string) string {
	var email string
	row := rr.s.db.QueryRowContext(ctx, rr.s.d.Rebind(`SELECT email FROM member_notify WHERE user_key = ?`), key)
	_ = row.Scan(&email)
	return strings.TrimSpace(email)
}

func (rr *reviewRoutes) commentRunID(ctx context.Context, commentID int64) (int64, error) {
	var runID int64
	row := rr.s.db.QueryRowContext(ctx, rr.s.d.Rebind(`SELECT run_id FROM code_review_comments WHERE id = ?`), commentID)
	if err := row.Scan(&runID); err != nil {
		return 0, err
	}
	return runID, nil
}

func (rr *reviewRoutes) repoStateMap(ctx context.Context) map[string]review.RepoState {
	out := map[string]review.RepoState{}
	states, err := rr.svc.RepoStates(ctx)
	if err != nil {
		return out
	}
	for _, st := range states {
		out[repoStateKey(st.RepoID, st.Branch)] = st
	}
	return out
}

func (rr *reviewRoutes) auditMember(r *http.Request, member *auth.Member, action, target, detail string) {
	if rr.s.audit == nil {
		return
	}
	actor := "system"
	if member != nil && strings.TrimSpace(member.Name) != "" {
		actor = member.Name
	}
	cfg := rr.s.cfg.Current()
	entry := auditEntry{
		Actor:    actor,
		Action:   action,
		Target:   target,
		Detail:   detail,
		IP:       auth.ClientIP(r, cfg.Server.TrustProxyHeaders),
		Category: "admin",
	}
	if err := rr.s.audit.insert(r.Context(), entry); err != nil && rr.s.log != nil {
		rr.s.log.Warn("audit insert failed", "action", action, "err", err)
	}
}

// memberCanSeeRun decides run visibility for members. ignoreStatus controls
// whether the hidden-status rule (failed/timeout/canceled) applies: list and
// detail hide them, while resolve/dismiss only need "can this member touch the
// run at all" (the old canMemberSeeRun semantics).
func memberCanSeeRun(cfg *config.Config, member *auth.Member, email string, run *review.Run, ignoreStatus bool) bool {
	if cfg == nil || member == nil || run == nil {
		return false
	}
	if !ignoreStatus && !review.MemberVisible(run.Status) {
		return false
	}
	if member.Super {
		return true
	}
	if repo := findRepoByID(cfg, run.RepoID); repo != nil && listContains(repo.Members, member.Key) {
		return true
	}
	if email != "" && (strings.EqualFold(run.AuthorEmail, email) || strings.EqualFold(run.PusherEmail, email)) {
		return true
	}
	return false
}

func findRepoByID(cfg *config.Config, id string) *config.ReviewRepo {
	if cfg == nil {
		return nil
	}
	for _, repo := range cfg.CodeReview.Repos {
		if repo != nil && repo.ID == id {
			return repo
		}
	}
	return nil
}

func findRepoByNameOrID(cfg *config.Config, name string) *config.ReviewRepo {
	if cfg == nil {
		return nil
	}
	for _, repo := range cfg.CodeReview.Repos {
		if repo == nil {
			continue
		}
		if repo.ID == name || repo.Name == name {
			return repo
		}
	}
	return nil
}

func queryInt64(r *http.Request, name string) int64 {
	v, _ := queryInt(r, name)
	return v
}

func repoBranchOf(repo *config.ReviewRepo) string {
	if repo == nil {
		return "main"
	}
	if strings.TrimSpace(repo.Branch) == "" {
		return "main"
	}
	return repo.Branch
}

func repoStateKey(repoID, branch string) string {
	return repoID + "\x00" + branch
}
