package admin

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/review"
)

type webhookProject struct {
	GitHTTPURL string `json:"git_http_url"`
	CloneURL   string `json:"clone_url"`
	HTMLURL    string `json:"html_url"`
	URL        string `json:"url"`
}

type webhookPusher struct {
	Name     string `json:"name"`
	Username string `json:"username"`
	Email    string `json:"email"`
}

type webhookPushPayload struct {
	Ref        string          `json:"ref"`
	After      string          `json:"after"`
	Deleted    bool            `json:"deleted"`
	RefType    string          `json:"ref_type"`
	Project    *webhookProject `json:"project"`
	Repository *webhookProject `json:"repository"`
	URL        string          `json:"url"`

	Pusher    *webhookPusher `json:"pusher"`
	User      *webhookPusher `json:"user"`
	UserName  string         `json:"user_name"`
	UserEmail string         `json:"user_email"`
}

// handleWebhook handles GitHub/GitLab/Gitee push callbacks. Authentication is a
// shared secret (HMAC for GitHub, static token for GitLab/Gitee); no admin
// session or CSRF is involved. Ignored events always answer 200 so the Git
// hosting side does not disable the hook.
func (rr *reviewRoutes) handleWebhook(w http.ResponseWriter, r *http.Request) {
	raw, err := readBody(w, r, 2<<20)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body too large")
		return
	}
	cfg := rr.s.cfg.Current()
	githubEvent := strings.TrimSpace(r.Header.Get("X-GitHub-Event"))
	gitlabEvent := strings.TrimSpace(r.Header.Get("X-Gitlab-Event"))
	giteeEvent := strings.TrimSpace(r.Header.Get("X-Gitee-Event"))
	if githubEvent == "" && gitlabEvent == "" && giteeEvent == "" {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"缺少平台事件头(X-GitHub-Event/X-Gitlab-Event/X-Gitee-Event)")
		return
	}
	secret := strings.TrimSpace(cfg.CodeReview.WebhookSecret)
	if secret == "" {
		writeError(w, http.StatusForbidden, "webhook_not_configured", "Webhook 未配置")
		return
	}
	switch {
	case githubEvent != "":
		if !verifyGitHubSignature(secret, raw,
			r.Header.Get("X-Hub-Signature-256"), r.Header.Get("X-Hub-Signature")) {
			writeError(w, http.StatusForbidden, "webhook_signature_invalid", "密钥不匹配")
			return
		}
	case gitlabEvent != "":
		if !secureEqual(strings.TrimSpace(r.Header.Get("X-Gitlab-Token")), secret) {
			writeError(w, http.StatusForbidden, "webhook_signature_invalid", "密钥不匹配")
			return
		}
	default:
		if !secureEqual(strings.TrimSpace(r.Header.Get("X-Gitee-Token")), secret) {
			writeError(w, http.StatusForbidden, "webhook_signature_invalid", "密钥不匹配")
			return
		}
	}
	eventName := githubEvent
	if eventName == "" {
		eventName = gitlabEvent
	}
	if eventName == "" {
		eventName = giteeEvent
	}
	if !strings.HasPrefix(strings.ToLower(eventName), "push") {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "event"})
		return
	}
	var body webhookPushPayload
	if err := json.Unmarshal(raw, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "payload 不是合法 JSON")
		return
	}
	if strings.HasPrefix(body.Ref, "refs/tags/") {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "tag"})
		return
	}
	if body.Deleted || isZeroSHA(body.After) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "branch-delete"})
		return
	}
	branch := strings.TrimPrefix(body.Ref, "refs/heads/")
	if branch == body.Ref || branch == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "ref"})
		return
	}
	if !review.IsValidBranch(branch) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "branch", "branch": trimMaxRunes(branch, 60)})
		return
	}
	svc, ok := rr.reviewReady(w)
	if !ok {
		return
	}
	candidates := body.repoURLKeys()
	matched := matchWebhookRepos(cfg, candidates)
	if len(matched) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "repo"})
		return
	}
	if !cfg.CodeReview.Enabled {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ignored": "disabled"})
		return
	}
	pusherName, pusherEmail := body.pusherInfo()
	deliveryID := strings.TrimSpace(firstHeader(r, "X-GitHub-Delivery", "X-Gitlab-Event-UUID", "X-Gitee-Delivery"))
	debounceSeconds := cfg.CodeReview.WebhookDebounceSeconds

	type webhookResult struct {
		RepoID  string `json:"repoId"`
		RunID   int64  `json:"runId,omitempty"`
		Deduped bool   `json:"deduped,omitempty"`
		Skipped bool   `json:"skipped,omitempty"`
		Note    string `json:"note,omitempty"`
		Ignored string `json:"ignored,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	results := make([]webhookResult, 0, len(matched))
	triggered := false
	for _, repo := range matched {
		res := webhookResult{RepoID: repo.ID}
		if !repo.Enabled {
			res.Ignored = "disabled"
			results = append(results, res)
			continue
		}
		if !repo.PushTrigger {
			res.Ignored = "push-off"
			results = append(results, res)
			continue
		}
		repoBranch := repo.Branch
		if repoBranch == "" {
			repoBranch = "main"
		}
		if branch != repoBranch {
			res.Ignored = "branch"
			res.Note = "expect=" + repoBranch
			results = append(results, res)
			continue
		}
		if rr.debounced(repo.ID, debounceSeconds) {
			res.Ignored = "debounced"
			results = append(results, res)
			continue
		}
		actor := "推送:" + pusherName
		if pusherName == "" {
			actor = "推送:未知"
		}
		enq, err := svc.Enqueue(r.Context(), repo.ID, review.EnqueueOptions{
			Trigger:     review.TriggerWebhook,
			Actor:       actor,
			Branch:      branch,
			PusherEmail: pusherEmail,
			DeliveryID:  deliveryID,
		})
		if err != nil {
			if status, _ := reviewErrorStatus(err); status == http.StatusConflict {
				res.Ignored = "disabled"
			} else {
				res.Error = err.Error()
			}
			results = append(results, res)
			continue
		}
		res.RunID = enq.RunID
		res.Deduped = enq.Deduped
		res.Skipped = enq.Skipped
		res.Note = enq.Note
		triggered = true
		results = append(results, res)
		rr.s.auditEvent(r, "code-review.webhook.trigger", repo.ID, pusherName+" "+branch)
	}
	if !triggered {
		// Nothing was enqueued: keep the Git platform happy with 200.
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "triggered": false, "results": results})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "triggered": true, "results": results})
}

func (rr *reviewRoutes) debounced(repoID string, windowSeconds int) bool {
	if windowSeconds <= 0 {
		return false
	}
	now := time.Now()
	rr.mu.Lock()
	defer rr.mu.Unlock()
	if last, ok := rr.lastPush[repoID]; ok && now.Sub(last) < time.Duration(windowSeconds)*time.Second {
		return true
	}
	rr.lastPush[repoID] = now
	return false
}

// verifyGitHubSignature checks X-Hub-Signature-256 first, then the legacy sha1
// header. Both are HMACs over the *raw* body bytes.
func verifyGitHubSignature(secret string, body []byte, signature256, signature1 string) bool {
	if strings.HasPrefix(signature256, "sha256=") {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = mac.Write(body)
		return secureEqual(strings.TrimPrefix(signature256, "sha256="), hex.EncodeToString(mac.Sum(nil)))
	}
	if strings.HasPrefix(signature1, "sha1=") {
		mac := hmac.New(sha1.New, []byte(secret))
		_, _ = mac.Write(body)
		return secureEqual(strings.TrimPrefix(signature1, "sha1="), hex.EncodeToString(mac.Sum(nil)))
	}
	return false
}

func secureEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func isZeroSHA(sha string) bool {
	if len(sha) < 7 {
		return false
	}
	for _, ch := range sha {
		if ch != '0' {
			return false
		}
	}
	return true
}

func firstHeader(r *http.Request, names ...string) string {
	for _, name := range names {
		if v := r.Header.Get(name); v != "" {
			return v
		}
	}
	return ""
}

// matchWebhookRepos matches the callback's repository URL against the remote
// whitelist. The URL key ignores scheme/credentials/port/.git suffix and only
// lowercases the host (the path keeps its case, like the old JS implementation).
func matchWebhookRepos(cfg *config.Config, candidates map[string]bool) []*config.ReviewRepo {
	var out []*config.ReviewRepo
	for _, repo := range cfg.CodeReview.Repos {
		if repo == nil || repo.Source != "remote" || strings.TrimSpace(repo.URL) == "" {
			continue
		}
		if candidates[normalizeRepoURLKey(repo.URL)] {
			out = append(out, repo)
		}
	}
	return out
}

func (b webhookPushPayload) repoURLKeys() map[string]bool {
	raw := []string{b.URL}
	for _, p := range []*webhookProject{b.Project, b.Repository} {
		if p == nil {
			continue
		}
		raw = append(raw, p.GitHTTPURL, p.CloneURL, p.HTMLURL, p.URL)
	}
	out := map[string]bool{}
	for _, v := range raw {
		if key := normalizeRepoURLKey(v); key != "" {
			out[key] = true
		}
	}
	return out
}

func (b webhookPushPayload) pusherInfo() (string, string) {
	name, email := "", ""
	if b.Pusher != nil {
		name, email = b.Pusher.Name, b.Pusher.Email
	}
	if name == "" && b.Pusher != nil {
		name = b.Pusher.Username
	}
	if email == "" && b.User != nil {
		email = b.User.Email
	}
	if name == "" {
		name = b.UserName
	}
	if email == "" {
		email = b.UserEmail
	}
	return trimMaxRunes(strings.TrimSpace(name), 120), trimMaxRunes(strings.TrimSpace(email), 200)
}

// normalizeRepoURLKey reduces git URLs to "host/path" so an https URL, an ssh
// URL and a scp-style git@ URL for the same repository compare equal.
func normalizeRepoURLKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "git@") || (strings.Contains(s, "@") && !strings.Contains(s, "://") && strings.Contains(s, ":")) {
		rest := s
		if i := strings.Index(rest, "@"); i >= 0 {
			rest = rest[i+1:]
		}
		host, path, ok := strings.Cut(rest, ":")
		if !ok {
			return ""
		}
		return hostPathKey(host, path)
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	return hostPathKey(u.Hostname(), u.Path)
}

func hostPathKey(host, path string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	path = strings.TrimSuffix(strings.TrimSpace(path), "/")
	path = strings.TrimSuffix(path, ".git")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if host == "" {
		return ""
	}
	return host + path
}
