// Package notifier fans out operator notifications to the configured channels
// (Feishu, DingTalk, WeCom, ServerChan, Bark and SMTP) and de-duplicates
// incidents so a flapping upstream produces one alert per interval.
//
// The legacy Node implementation kept no queue: a notification is best-effort,
// in-process and shared by the admin API and the background workers. This port
// keeps the same contract while allowing the de-duplication window to live in
// the shared state store (memory for lite, Redis for multi-instance).
package notifier

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/state"
)

// Event kinds. They only influence de-duplication and recovery gating; callers
// are free to use arbitrary strings for one-off notifications.
const (
	KindTest        = "test"
	KindIncident    = "incident"
	KindRecovery    = "recovery"
	KindQuota       = "quota"
	KindCodeReview  = "code-review"
	KindCheckIn     = "check-in"
	KindProduction  = "production"
	defaultInterval = 5 * time.Minute
)

// Event is one notification. Title/Text/URL are rendered per channel.
type Event struct {
	Kind      string
	Title     string
	Text      string
	URL       string
	DedupeKey string
	DedupeTTL time.Duration
	// Force bypasses the enabled flag (used by the settings "send test" button
	// so operators can verify a channel before turning automation on).
	Force bool
}

// Result reports what happened to one Event.
type Result struct {
	Skipped bool
	Sent    []string
	Errors  map[string]string
}

// Err aggregates per-channel failures. A partially delivered notification is
// still an error from the caller's point of view.
func (r Result) Err() error {
	if len(r.Errors) == 0 {
		return nil
	}
	parts := make([]string, 0, len(r.Errors))
	for name, msg := range r.Errors {
		parts = append(parts, name+": "+msg)
	}
	return errors.New(strings.Join(parts, "; "))
}

// Notifier dispatches Events. It is safe for concurrent use.
type Notifier struct {
	cfg    func() config.NotifierConfig
	store  state.Store
	client *http.Client
	log    *slog.Logger
	now    func() time.Time

	mu     sync.Mutex
	recent map[string]time.Time
}

// New builds a Notifier. cfg is a provider so live settings changes take
// effect without rebuilding the process; store may be nil (in-process
// de-duplication is then used).
func New(cfg func() config.NotifierConfig, store state.Store, log *slog.Logger) *Notifier {
	if log == nil {
		log = slog.Default()
	}
	return &Notifier{
		cfg:    cfg,
		store:  store,
		client: &http.Client{Timeout: 10 * time.Second},
		log:    log,
		now:    time.Now,
		recent: make(map[string]time.Time),
	}
}

// Enabled reports whether automation notifications are switched on.
func (n *Notifier) Enabled() bool { return n.cfg().Enabled }

// SendTest delivers a test message, bypassing the enabled flag and de-dupe.
func (n *Notifier) SendTest(ctx context.Context) Result {
	return n.Notify(ctx, Event{
		Kind:  KindTest,
		Title: "CC Team 测试通知",
		Text:  "如果你收到这条消息，说明通知渠道配置正确。",
		Force: true,
	})
}

// Notify renders and delivers ev to every configured channel concurrently.
func (n *Notifier) Notify(ctx context.Context, ev Event) Result {
	c := n.cfg()
	if !c.Enabled && !ev.Force {
		return Result{Skipped: true}
	}
	if ev.Kind == KindRecovery && !c.NotifyRecovery && !ev.Force {
		return Result{Skipped: true}
	}
	if ev.Title == "" {
		ev.Title = "CC Team 通知"
	}
	if n.shouldSkip(ctx, c, ev) {
		return Result{Skipped: true}
	}

	senders := n.channels(c)
	if len(senders) == 0 {
		return Result{Errors: map[string]string{"*": "未配置任何通知渠道"}}
	}

	msg := message{title: ev.Title, text: ev.Text, url: ev.URL}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		result = Result{Errors: map[string]string{}}
	)
	for _, s := range senders {
		s := s
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.send(ctx, n.client, msg); err != nil {
				n.log.Warn("notifier channel failed", "channel", s.name, "error", err)
				mu.Lock()
				result.Errors[s.name] = err.Error()
				mu.Unlock()
				return
			}
			mu.Lock()
			result.Sent = append(result.Sent, s.name)
			mu.Unlock()
		}()
	}
	wg.Wait()
	return result
}

// shouldSkip applies the incident de-duplication window. It marks the key as
// seen when it returns false so concurrent callers race benignly.
func (n *Notifier) shouldSkip(ctx context.Context, c config.NotifierConfig, ev Event) bool {
	key := strings.TrimSpace(ev.DedupeKey)
	if key == "" {
		if ev.Kind == KindIncident || ev.Kind == KindRecovery {
			key = "min:" + ev.Kind
		} else {
			return false
		}
	}
	ttl := ev.DedupeTTL
	if ttl <= 0 {
		if c.MinIntervalSeconds > 0 {
			ttl = time.Duration(c.MinIntervalSeconds) * time.Second
		} else {
			ttl = defaultInterval
		}
	}
	storeKey := "notify:dedupe:" + key
	if n.store != nil {
		if _, ok := n.store.Get(ctx, storeKey); ok {
			return true
		}
		n.store.Set(ctx, storeKey, "1", ttl)
		return false
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	now := n.now()
	for k, until := range n.recent {
		if now.After(until) {
			delete(n.recent, k)
		}
	}
	if until, ok := n.recent[key]; ok && now.Before(until) {
		return true
	}
	n.recent[key] = now.Add(ttl)
	return false
}

// message is the channel-neutral rendering of an Event.
type message struct {
	title string
	text  string
	url   string
}

// body is the plain-text rendering used by every channel except SMTP, which
// builds its own headers around the same body.
func (m message) body() string {
	var b strings.Builder
	b.WriteString(m.title)
	if m.text != "" {
		b.WriteString("\n")
		b.WriteString(m.text)
	}
	if m.url != "" {
		b.WriteString("\n")
		b.WriteString(m.url)
	}
	return b.String()
}

// truncate cuts s to at most n runes (channels have different size limits).
func truncate(s string, n int) string {
	if n <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// fmtErr is a tiny helper that keeps channel error strings actionable.
func fmtErr(format string, args ...any) error { return fmt.Errorf(format, args...) }
