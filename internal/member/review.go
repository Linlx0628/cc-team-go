package member

import (
	"context"
	"net/http"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/review"
)

// This file ports the member code-review surface:
//
//	GET  /api/my-review                 visible review runs
//	GET  /api/my-review/run             run detail + comments
//	POST /api/my-review/resolve         mark a run resolved
//	POST /api/my-review/comment/dismiss dismiss a single comment (with reason)
//	POST /api/my-review/seen            clear the unread badge
//
// Permission model: a member may see runs of repositories whose review member
// list contains the virtual key or the user name; super users see everything.
// Runs in failed/timeout/canceled are invisible (legacy MemberHiddenStatuses).

func authorizedRepoIDs(cfg *config.Config, m *memberSession) []string {
	if m == nil {
		return nil
	}
	ids := []string{}
	for _, repo := range cfg.CodeReview.Repos {
		if repo == nil || !repo.Enabled {
			continue
		}
		if m.Super {
			ids = append(ids, repo.ID)
			continue
		}
		for _, member := range repo.Members {
			if member == m.Key || (m.Name != "" && member == m.Name) {
				ids = append(ids, repo.ID)
				break
			}
		}
	}
	return ids
}

func (s *Server) reviewAvailable(cfg *config.Config, m *memberSession) bool {
	return cfg.CodeReview.Enabled && len(authorizedRepoIDs(cfg, m)) > 0
}

// reviewSection is embedded in the my-usage ?section=review payload.
func (s *Server) reviewSection(ctx context.Context, cfg *config.Config, m *memberSession) map[string]any {
	repoIDs := authorizedRepoIDs(cfg, m)
	out := map[string]any{
		"available": cfg.CodeReview.Enabled && len(repoIDs) > 0,
		"enabled":   cfg.CodeReview.Enabled,
		"repoCount": len(repoIDs),
		"items":     []any{},
		"unread":    0,
		"pending":   0,
	}
	if !out["available"].(bool) {
		return out
	}
	rows, err := s.reviewRuns(ctx, repoIDs, 20)
	if err != nil {
		out["error"] = "读取评审记录失败"
		return out
	}
	lastSeen := ""
	if prefs, err := s.getMemberNotify(ctx, m.Key); err == nil {
		lastSeen = prefs.LastSeenReviewAt
	}
	unread := 0
	items := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		if lastSeen == "" || r.CreatedAt > lastSeen {
			unread++
		}
		items = append(items, reviewRunPayload(r))
	}
	if pending, err := s.reviewPendingCount(ctx, repoIDs); err == nil {
		out["pending"] = pending
	}
	out["items"] = items
	out["unread"] = unread
	out["lastSeenAt"] = lastSeen
	out["note"] = "只展示我能查看的仓库；失败/超时/取消的评审不显示"
	return out
}

func reviewRunPayload(r reviewRunRow) map[string]any {
	return map[string]any{
		"id":            r.ID,
		"repoId":        r.RepoID,
		"repoName":      r.RepoName,
		"branch":        r.Branch,
		"trigger":       r.Trigger,
		"triggerLabel":  review.TriggerLabels[r.Trigger],
		"status":        r.Status,
		"statusLabel":   review.StatusLabel(review.Status(r.Status)),
		"commentsCount": r.CommentsCount,
		"filesReviewed": r.FilesReviewed,
		"createdAt":     r.CreatedAt,
		"resolved":      r.Resolved,
		"resolvedBy":    r.ResolvedBy,
	}
}

func (s *Server) handleMyReviewList(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	if !cfg.CodeReview.Enabled {
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "items": []any{}, "unread": 0})
		return
	}
	repoIDs := authorizedRepoIDs(cfg, m)
	if len(repoIDs) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"available": false, "items": []any{}, "unread": 0})
		return
	}
	limit := parseIntDefault(r.URL.Query().Get("limit"), 20)
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := s.reviewRuns(r.Context(), repoIDs, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取评审记录失败")
		return
	}
	lastSeen := ""
	if prefs, err := s.getMemberNotify(r.Context(), m.Key); err == nil {
		lastSeen = prefs.LastSeenReviewAt
	}
	unread := 0
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		if lastSeen == "" || row.CreatedAt > lastSeen {
			unread++
		}
		items = append(items, reviewRunPayload(row))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available":  true,
		"items":      items,
		"unread":     unread,
		"lastSeenAt": lastSeen,
		"repoCount":  len(repoIDs),
	})
}

func (s *Server) handleMyReviewRun(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	repoIDs := authorizedRepoIDs(cfg, m)
	rawID := strings.TrimSpace(r.URL.Query().Get("id"))
	id, ok := parseID(rawID)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_id", "评审 id 不合法")
		return
	}
	row, comments, found, err := s.reviewRunDetail(r.Context(), repoIDs, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取评审记录失败")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "评审记录不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"item":     reviewRunPayload(row),
		"comments": comments,
	})
}

func (s *Server) handleMyReviewResolve(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	ctx := r.Context()
	var body struct {
		ID       int64 `json:"id"`
		Resolved *bool `json:"resolved"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeActionError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if body.ID <= 0 {
		writeActionError(w, http.StatusBadRequest, "invalid_id", "评审 id 不合法")
		return
	}
	repoIDs := authorizedRepoIDs(cfg, m)
	if _, _, found, err := s.reviewRunDetail(ctx, repoIDs, body.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取评审记录失败")
		return
	} else if !found {
		writeError(w, http.StatusNotFound, "not_found", "评审记录不存在")
		return
	}
	resolved := true
	if body.Resolved != nil {
		resolved = *body.Resolved
	}
	at := isoMillis(time.Now())
	ok, err := s.resolveReviewRun(ctx, repoIDs, body.ID, resolved, m.Name, at)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "更新评审状态失败")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "评审记录不存在")
		return
	}
	s.audit(ctx, r, m, "member.review_resolve", intToString(body.ID), "resolved="+boolString(resolved))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": body.ID, "resolved": resolved})
}

func (s *Server) handleMyReviewDismiss(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	cfg := s.cfg.Current()
	ctx := r.Context()
	var body struct {
		ID        int64  `json:"id"`
		Dismissed *bool  `json:"dismissed"`
		Reason    string `json:"reason"`
	}
	if err := readJSON(w, r, &body); err != nil {
		writeActionError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	if body.ID <= 0 {
		writeActionError(w, http.StatusBadRequest, "invalid_id", "评论 id 不合法")
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if len([]rune(reason)) > 500 {
		writeActionError(w, http.StatusBadRequest, "reason_too_long", "理由不能超过 500 字")
		return
	}
	dismissed := true
	if body.Dismissed != nil {
		dismissed = *body.Dismissed
	}
	if dismissed && reason == "" {
		writeActionError(w, http.StatusBadRequest, "reason_required", "请填写不用处理的理由")
		return
	}
	repoIDs := authorizedRepoIDs(cfg, m)
	at := isoMillis(time.Now())
	ok, err := s.dismissReviewComment(ctx, repoIDs, body.ID, dismissed, reason, m.Name, at)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "更新评论状态失败")
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "评论不存在")
		return
	}
	s.audit(ctx, r, m, "member.review_dismiss", intToString(body.ID), "dismissed="+boolString(dismissed))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": body.ID, "dismissed": dismissed})
}

func boolString(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
