package member

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/notifier"
	"cc-team-go/internal/store"
)

// This file ports the member notification surface:
//
//	GET  /api/my-notify             channel preferences (plaintext echo)
//	POST /api/my-notify[/save]      persist preferences
//	POST /api/my-notify/test        send a test notification
//	GET  /api/my-notifications      published notices (+poll=1 / id=)
//	POST /api/my-notifications/read mark notices read
//	POST /api/my-review/seen        clear the review badge

var notifyStringFields = []string{
	"feishuWebhook", "dingtalkWebhook", "wecomWebhook", "serverchanSendKey",
	"barkDeviceKey", "barkServer", "email",
}

// notifyPrefsPayload wraps the stored row in the legacy response shape.
func (s *Server) notifyPrefsPayload(ctx context.Context, cfg *config.Config, m *memberSession) map[string]any {
	row, err := s.getMemberNotify(ctx, m.Key)
	if err != nil {
		s.log.Warn("read member notify", "error", err)
		row = memberNotifyRow{Enabled: true}
	}
	return map[string]any{
		"prefs":   notifyPrefsMap(row),
		"hasSmtp": strings.TrimSpace(cfg.Notifier.SMTPHost) != "",
	}
}

func notifyPrefsMap(row memberNotifyRow) map[string]any {
	return map[string]any{
		"enabled":           row.Enabled,
		"feishuWebhook":     row.FeishuWebhook,
		"dingtalkWebhook":   row.DingtalkWebhook,
		"wecomWebhook":      row.WecomWebhook,
		"serverchanSendKey": row.ServerchanSendKey,
		"barkDeviceKey":     row.BarkDeviceKey,
		"barkServer":        row.BarkServer,
		"email":             row.Email,
	}
}

func (s *Server) handleMyNotifyGet(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	writeJSON(w, http.StatusOK, s.notifyPrefsPayload(r.Context(), s.cfg.Current(), m))
}

// handleMyNotifySave merges the request body into the preference row.
//
// Field semantics: absent = keep the stored value, JSON null = clear, a JSON
// string (including "") = set that value. This lets both the legacy form
// (empty input clears) and the newer client (null clears) work unchanged.
func (s *Server) handleMyNotifySave(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	ctx := r.Context()
	cfg := s.cfg.Current()
	body, err := readRawJSON(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_body", err.Error())
		return
	}
	row, err := s.getMemberNotify(ctx, m.Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取通知设置失败")
		return
	}
	applyNotifyFields(&row, body)
	row.UpdatedAt = isoMillis(time.Now())
	if err := s.upsertMemberNotify(ctx, m.Key, row); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "保存通知设置失败")
		return
	}
	s.audit(ctx, r, m, "member.notify_save", m.Key, "")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"prefs":   notifyPrefsMap(row),
		"hasSmtp": strings.TrimSpace(cfg.Notifier.SMTPHost) != "",
	})
}

func applyNotifyFields(row *memberNotifyRow, body map[string]json.RawMessage) {
	if raw, ok := body["enabled"]; ok && !isJSONNull(raw) {
		var v bool
		if json.Unmarshal(raw, &v) == nil {
			row.Enabled = v
		}
	}
	set := func(name string, dst *string) {
		raw, ok := body[name]
		if !ok {
			return
		}
		if isJSONNull(raw) {
			*dst = ""
			return
		}
		var v string
		if json.Unmarshal(raw, &v) == nil {
			*dst = strings.TrimSpace(v)
		}
	}
	set("feishuWebhook", &row.FeishuWebhook)
	set("dingtalkWebhook", &row.DingtalkWebhook)
	set("wecomWebhook", &row.WecomWebhook)
	set("serverchanSendKey", &row.ServerchanSendKey)
	set("barkDeviceKey", &row.BarkDeviceKey)
	set("barkServer", &row.BarkServer)
	set("email", &row.Email)
}

func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// handleMyNotifyTest sends a test message through the member's channels. The
// email channel uses the global SMTP transport but the member's own address.
func (s *Server) handleMyNotifyTest(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	ctx := r.Context()
	cfg := s.cfg.Current()
	var body struct {
		Channel string `json:"channel"`
	}
	if r.Body != nil {
		_ = readJSON(w, r, &body)
	}
	row, err := s.getMemberNotify(ctx, m.Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取通知设置失败")
		return
	}
	// Persist whatever the caller just saved so the test uses the same values.
	channel := strings.TrimSpace(body.Channel)
	if channel != "" {
		if !isKnownChannel(channel) {
			writeError(w, http.StatusBadRequest, "unknown_channel", "未知的通知渠道: "+channel)
			return
		}
	}
	nc := memberNotifierConfig(cfg, row, channel)
	results := []map[string]any{}
	if channel != "" && !channelConfigured(row, cfg, channel) {
		results = append(results, map[string]any{"channel": channel, "ok": false, "error": "该通知渠道尚未配置"})
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "results": results, "prefs": notifyPrefsMap(row)})
		return
	}
	n := notifier.New(func() config.NotifierConfig { return nc }, nil, s.log)
	res := n.SendTest(ctx)
	for _, name := range res.Sent {
		results = append(results, map[string]any{"channel": name, "ok": true})
	}
	for name, msg := range res.Errors {
		results = append(results, map[string]any{"channel": name, "ok": false, "error": msg})
	}
	ok := len(res.Errors) == 0 && len(res.Sent) > 0
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "results": results, "prefs": notifyPrefsMap(row)})
}

func isKnownChannel(name string) bool {
	switch name {
	case "feishu", "dingtalk", "wecom", "serverchan", "bark", "email":
		return true
	}
	return false
}

func channelConfigured(row memberNotifyRow, cfg *config.Config, channel string) bool {
	switch channel {
	case "feishu":
		return row.FeishuWebhook != ""
	case "dingtalk":
		return row.DingtalkWebhook != ""
	case "wecom":
		return row.WecomWebhook != ""
	case "serverchan":
		return row.ServerchanSendKey != ""
	case "bark":
		return row.BarkDeviceKey != ""
	case "email":
		return row.Email != "" && cfg.Notifier.SMTPHost != ""
	}
	return false
}

// memberNotifierConfig overlays the member preferences on the global config and
// blanks every channel except the requested one.
func memberNotifierConfig(cfg *config.Config, row memberNotifyRow, only string) config.NotifierConfig {
	nc := cfg.Notifier
	nc.Enabled = true
	nc.FeishuWebhook = row.FeishuWebhook
	nc.DingtalkWebhook = row.DingtalkWebhook
	nc.WecomWebhook = row.WecomWebhook
	nc.ServerchanSendKey = row.ServerchanSendKey
	nc.BarkDeviceKey = row.BarkDeviceKey
	nc.BarkServer = row.BarkServer
	nc.SMTPTo = row.Email
	if only != "" {
		if only != "feishu" {
			nc.FeishuWebhook = ""
		}
		if only != "dingtalk" {
			nc.DingtalkWebhook = ""
		}
		if only != "wecom" {
			nc.WecomWebhook = ""
		}
		if only != "serverchan" {
			nc.ServerchanSendKey = ""
		}
		if only != "bark" {
			nc.BarkDeviceKey = ""
		}
		if only != "email" {
			nc.SMTPTo = ""
		}
	}
	return nc
}

// --- notifications --------------------------------------------------------

func (s *Server) handleMyNotifications(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	ctx := r.Context()
	rows, unread, err := s.visibleNotifications(ctx, m.Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取通知失败")
		return
	}
	if rawID := strings.TrimSpace(r.URL.Query().Get("id")); rawID != "" {
		id, ok := parseID(rawID)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_id", "通知 id 不合法")
			return
		}
		for _, n := range rows {
			if n.ID == id {
				writeJSON(w, http.StatusOK, map[string]any{"item": n, "unread": unread})
				return
			}
		}
		writeError(w, http.StatusNotFound, "not_found", "通知不存在")
		return
	}
	poll := r.URL.Query().Get("poll") == "1"
	items := rows
	if poll {
		// Polling only needs the unread badge and the titles; strip the bodies
		// to keep the 60s request small.
		slim := make([]notificationRow, 0, len(rows))
		for _, n := range rows {
			n.Content = ""
			slim = append(slim, n)
		}
		items = slim
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "unread": unread})
}

func (s *Server) handleMyNotificationsRead(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	ctx := r.Context()
	var body struct {
		IDs []int64 `json:"ids"`
		All bool    `json:"all"`
	}
	if r.Body != nil {
		_ = readJSON(w, r, &body)
	}
	rows, _, err := s.visibleNotifications(ctx, m.Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "读取通知失败")
		return
	}
	target := map[int64]bool{}
	if body.All || len(body.IDs) == 0 {
		for _, n := range rows {
			if !n.Read {
				target[n.ID] = true
			}
		}
	} else {
		visible := map[int64]bool{}
		for _, n := range rows {
			visible[n.ID] = true
		}
		for _, id := range body.IDs {
			if visible[id] {
				target[id] = true
			}
		}
	}
	at := isoMillis(time.Now())
	marked := 0
	for id := range target {
		if err := s.insertNotificationRead(ctx, id, m.Key, at); err != nil {
			s.log.Warn("mark notification read", "id", id, "error", err)
			continue
		}
		marked++
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "marked": marked, "readAt": at})
}

func parseID(raw string) (int64, bool) {
	var id int64
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, false
		}
		id = id*10 + int64(c-'0')
	}
	return id, id > 0
}

// --- review seen ----------------------------------------------------------

// handleMyReviewSeen clears the member's review badge. Legacy semantics: no id
// means "mark everything as seen"; with an id the run must be visible first.
func (s *Server) handleMyReviewSeen(w http.ResponseWriter, r *http.Request) {
	m := memberOf(r)
	ctx := r.Context()
	cfg := s.cfg.Current()
	var body struct {
		ID *int64 `json:"id"`
	}
	if r.Body != nil {
		_ = readJSON(w, r, &body)
	}
	if body.ID != nil {
		repoIDs := authorizedRepoIDs(cfg, m)
		_, _, ok, err := s.reviewRunDetail(ctx, repoIDs, *body.ID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal", "读取评审记录失败")
			return
		}
		if !ok {
			writeError(w, http.StatusNotFound, "not_found", "评审记录不存在")
			return
		}
	}
	at := isoMillis(time.Now())
	if err := s.touchReviewSeen(ctx, m.Key, at); err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "更新已读状态失败")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "seenAt": at})
}

// unused imports guard
var _ = store.MemberPreference{}
