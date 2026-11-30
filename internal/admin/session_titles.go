package admin

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// 会话名来自客户端本机会话文件（可选能力）：
//   - Claude Code: ~/.claude/projects/<cwd-slug>/<session-uuid>.jsonl 的最后一条 ai-title
//   - Codex: ~/.codex/{sessions/**,archived_sessions} 的 rollout 文件名 + 首条用户消息
//
// 读不到就返回空，绝不影响列表本身。根目录可用 CC_CLAUDE_PROJECTS_DIR / CC_CODEX_DIR 覆盖。
const (
	titlesTailChunk     = 64 * 1024
	titlesCodexHead     = 512 * 1024
	titlesCodexMax      = 48
	titlesCodexSegments = 3
	titlesIndexTTL      = 60 * time.Second
)

var (
	sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	codexRolloutPat  = regexp.MustCompile(`^rollout-.*?([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)
)

type titleFile struct {
	file  string
	name  string
	size  int64
	mtime int64
}

type sessionTitles struct {
	claudeRoot string
	codexRoot  string
	now        func() time.Time
	log        *slog.Logger

	mu      sync.Mutex
	builtAt time.Time
	claude  map[string]titleFile
	codex   map[string][]titleFile
	cache   map[string]*string
}

func newSessionTitles(log *slog.Logger) *sessionTitles {
	home, _ := os.UserHomeDir()
	claudeRoot := strings.TrimSpace(os.Getenv("CC_CLAUDE_PROJECTS_DIR"))
	if claudeRoot == "" && home != "" {
		claudeRoot = filepath.Join(home, ".claude", "projects")
	}
	codexRoot := strings.TrimSpace(os.Getenv("CC_CODEX_DIR"))
	if codexRoot == "" && home != "" {
		codexRoot = filepath.Join(home, ".codex")
	}
	if log == nil {
		log = slog.Default()
	}
	return &sessionTitles{claudeRoot: claudeRoot, codexRoot: codexRoot, now: time.Now, log: log, cache: map[string]*string{}}
}

func (t *sessionTitles) dirsAvailable() bool {
	if t.claudeRoot != "" {
		if st, err := os.Stat(t.claudeRoot); err == nil && st.IsDir() {
			return true
		}
	}
	if t.codexRoot != "" {
		if st, err := os.Stat(t.codexRoot); err == nil && st.IsDir() {
			return true
		}
	}
	return false
}

// Lookup 返回 原始会话标识 → 标题。查不到的不入表（与旧版语义一致）。
func (t *sessionTitles) Lookup(sessions []string) map[string]string {
	out := map[string]string{}
	if t == nil || len(sessions) == 0 || !t.dirsAvailable() {
		return out
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.builtAt.IsZero() || t.now().Sub(t.builtAt) > titlesIndexTTL {
		t.buildIndexLocked()
	}
	for _, sess := range sessions {
		id, hdr, ok := sessionLookupKey(sess)
		if !ok {
			continue
		}
		if cached, hit := t.cache[sess]; hit {
			if cached != nil {
				out[sess] = *cached
			}
			continue
		}
		title := ""
		if hdr && t.claude != nil {
			if f, ok := t.claude[id]; ok {
				title = lastAITitle(f.file, f.size)
			}
		}
		if title == "" && t.codex != nil {
			for _, seg := range t.codex[id][:minInt(len(t.codex[id]), titlesCodexSegments)] {
				if title = firstCodexMessage(seg.file); title != "" {
					break
				}
			}
		}
		if title == "" {
			t.cache[sess] = nil
			continue
		}
		v := title
		t.cache[sess] = &v
		out[sess] = title
	}
	return out
}

// sessionLookupKey 与旧版一致：hdr:<id> 两家都可能；pck:<id> 只对 Codex 是真键（仍可查）。
func sessionLookupKey(session string) (id string, hdr bool, ok bool) {
	i := strings.IndexByte(session, ':')
	if i <= 0 {
		return "", false, false
	}
	kind := session[:i]
	id = session[i+1:]
	if kind != "hdr" && kind != "pck" {
		return "", false, false
	}
	if !sessionIDPattern.MatchString(id) {
		return "", false, false
	}
	return id, kind == "hdr", true
}

func (t *sessionTitles) buildIndexLocked() {
	t.claude = map[string]titleFile{}
	t.codex = map[string][]titleFile{}
	t.cache = map[string]*string{}
	t.builtAt = t.now()

	if t.claudeRoot != "" {
		dirs, err := os.ReadDir(t.claudeRoot)
		if err == nil {
			for _, d := range dirs {
				if !d.IsDir() {
					continue
				}
				entries, err := os.ReadDir(filepath.Join(t.claudeRoot, d.Name()))
				if err != nil {
					continue
				}
				for _, e := range entries {
					name := e.Name()
					if e.IsDir() || !strings.HasSuffix(name, ".jsonl") {
						continue
					}
					id := strings.TrimSuffix(name, ".jsonl")
					if !sessionIDPattern.MatchString(id) {
						continue
					}
					full := filepath.Join(t.claudeRoot, d.Name(), name)
					st, err := e.Info()
					if err != nil {
						continue
					}
					prev, exists := t.claude[id]
					if !exists || prev.mtime < st.ModTime().UnixMilli() {
						t.claude[id] = titleFile{file: full, size: st.Size(), mtime: st.ModTime().UnixMilli()}
					}
				}
			}
		}
	}

	if t.codexRoot != "" {
		var visit func(dir string, depth int)
		visit = func(dir string, depth int) {
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, e := range entries {
				full := filepath.Join(dir, e.Name())
				if e.IsDir() {
					if depth > 0 {
						visit(full, depth-1)
					}
					continue
				}
				m := codexRolloutPat.FindStringSubmatch(e.Name())
				if m == nil {
					continue
				}
				st, err := e.Info()
				if err != nil {
					continue
				}
				t.codex[m[1]] = append(t.codex[m[1]], titleFile{file: full, name: e.Name(), size: st.Size(), mtime: st.ModTime().UnixMilli()})
			}
		}
		visit(filepath.Join(t.codexRoot, "sessions"), 3)
		visit(filepath.Join(t.codexRoot, "archived_sessions"), 0)
		for id, list := range t.codex {
			if len(list) < 2 {
				continue
			}
			sort.Slice(list, func(i, j int) bool { return list[i].name < list[j].name })
			if len(list) > titlesCodexSegments {
				t.codex[id] = list[:titlesCodexSegments]
			}
		}
	}
}

func lastAITitle(file string, size int64) string {
	if file == "" || size <= 0 {
		return ""
	}
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	span := int64(minInt(int(titlesTailChunk), int(size)))
	for {
		buf := make([]byte, span)
		n, err := f.ReadAt(buf, size-span)
		if err != nil && err != io.EOF {
			return ""
		}
		if title := lastTitleLine(string(buf[:n])); title != "" {
			return title
		}
		if span >= size {
			return ""
		}
		span *= 2
		if span > size {
			span = size
		}
	}
}

func lastTitleLine(text string) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.Contains(line, `"ai-title"`) {
			continue
		}
		var v struct {
			Type    string `json:"type"`
			AITitle string `json:"aiTitle"`
		}
		if json.Unmarshal([]byte(line), &v) != nil {
			continue
		}
		if v.Type == "ai-title" {
			if t := strings.TrimSpace(v.AITitle); t != "" {
				return t
			}
		}
	}
	return ""
}

func firstCodexMessage(file string) string {
	f, err := os.Open(file)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, titlesCodexHead)
	n, _ := io.ReadFull(f, buf)
	return firstUserLine(string(buf[:n]))
}

var codexInjectPrefixes = []string{
	"# AGENTS.md instructions",
	"<environment_context>",
	"<user_instructions>",
	"# Files mentioned by the user",
}

func firstUserLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if !strings.Contains(line, `"response_item"`) {
			continue
		}
		var v struct {
			Type    string `json:"type"`
			Payload struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &v) != nil {
			continue
		}
		if v.Type != "response_item" || v.Payload.Type != "message" || v.Payload.Role != "user" {
			continue
		}
		var sb strings.Builder
		for _, c := range v.Payload.Content {
			sb.WriteString(c.Text)
		}
		msg := strings.TrimSpace(sb.String())
		if msg == "" || hasAnyPrefix(msg, codexInjectPrefixes) {
			continue
		}
		flat := strings.Join(strings.Fields(msg), " ")
		if r := []rune(flat); len(r) > titlesCodexMax {
			return string(r[:titlesCodexMax]) + "…"
		}
		return flat
	}
	return ""
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
