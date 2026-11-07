// Package visionbridge converts images to text when the requested model is
// explicitly marked as not supporting multimodal input. It mirrors the legacy
// lib/vision-bridge.mjs: only this turn's fresh images earn a helper call, old
// replayed images degrade to placeholders, descriptions are cached by image
// hash, and a failed fresh image fails the request with an actionable 400.
package visionbridge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"cc-team-go/internal/config"
	"cc-team-go/internal/db"
	"cc-team-go/internal/gateway"
)

const (
	maxImages       = 8
	maxImageB64     = 12 * 1024 * 1024
	callTimeout     = 25 * time.Second
	totalBudget     = 35 * time.Second
	minCallBudget   = 8 * time.Second
	descMaxChars    = 1000
	helperFailLimit = 3
	helperCooldown  = 30 * time.Second
	cacheMaxRows    = 5000
	concurrency     = 4
)

const helperInstruction = "你是图片转述助手。你写的描述会替换掉这张图片本身，交给一个看不到图的语言模型，并且会被缓存复用——这是唯一一次机会，写漏的信息将永久丢失。请用简体中文按以下优先级转述：①图片类型与主体（截图／照片／图表／代码等）；②图中所有可见文字，原样抄录，不要改写或翻译；③布局、元素位置与控件状态（选中／报错／高亮等）；④配色与其他视觉特征。要求完整但紧凑，普通图片控制在 400 字以内，文字密集的截图最多 800 字。只输出描述本身，不要任何前后缀，不要解释你在做什么。"

// Service implements gateway.VisionBridge.
type Service struct {
	cfg     func() *config.Config
	db      *sql.DB
	dialect *db.Dialect
	client  *http.Client
	log     *slog.Logger

	mu     sync.Mutex
	health map[string]*helperHealth
}

type helperHealth struct {
	fails int
	until time.Time
}

// New builds a bridge service. A nil database disables the persistent cache.
func New(cfg func() *config.Config, sqlDB *sql.DB, dialect *db.Dialect, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		cfg:     cfg,
		db:      sqlDB,
		dialect: dialect,
		client:  &http.Client{},
		log:     log,
		health:  map[string]*helperHealth{},
	}
}

// Bridge rewrites the request body, replacing image blocks with descriptions.
// A nil body means the request is unchanged (no images / native multimodal).
func (s *Service) Bridge(ctx context.Context, cand *gateway.Candidate, model string, body []byte) ([]byte, error) {
	if cand == nil || cand.Profile == nil || len(body) == 0 {
		return nil, nil
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, nil
	}
	protocol := strings.ToLower(string(cand.Profile.Protocol))
	if protocol != "responses" {
		protocol = "anthropic"
	}
	images := extractImages(protocol, parsed)
	if len(images) == 0 {
		return nil, nil
	}

	// Resolve the helper route: global imageBridge.profile wins; otherwise the
	// member's own profile.
	cfg := s.config()
	helperProfile, helperModel, viaGlobal := s.resolveHelperRoute(cfg, cand.Profile)
	if helperProfile == nil || helperModel == "" {
		return nil, fmt.Errorf("模型 %q 未标记为原生支持图片，且方案未配置任何可参与图片识别的辅助模型（请在别名中勾选至少一个支持多模态的模型）", model)
	}
	helperKey := firstRealKey(helperProfile, cfg)
	if helperKey == "" {
		return nil, fmt.Errorf("图片识别方案 %q 没有可用的真实 Key", helperProfile.Name)
	}
	helperProto := strings.ToLower(string(helperProfile.Protocol))
	if helperProto != "responses" {
		helperProto = "anthropic"
	}

	// Cache hits and placeholders first.
	type result struct {
		text        string
		placeholder bool
		failed      bool
		reason      string
		hit         bool
	}
	results := make([]result, len(images))
	pending := make([]int, 0, len(images))
	for i, img := range images {
		if img.tooLarge {
			results[i] = result{text: fmt.Sprintf("（图片过大 %.1fMB，超过网关识别上限，未识别）", float64(len(img.b64))/1024/1024), placeholder: true}
			continue
		}
		if cached := s.cacheGet(ctx, img.hash); cached != "" {
			results[i] = result{text: cached, hit: true}
			continue
		}
		pending = append(pending, i)
	}
	queue := make([]int, 0, len(pending))
	for _, i := range pending {
		if images[i].fresh {
			queue = append(queue, i)
		} else {
			results[i] = result{text: "（历史图片本轮未识别；如需分析请重新发送该图）", placeholder: true}
		}
	}
	sort.Slice(queue, func(a, b int) bool { return queue[a] > queue[b] })
	if len(queue) > maxImages {
		for _, i := range queue[maxImages:] {
			results[i] = result{text: fmt.Sprintf("（本轮图片过多，超过网关单次识别上限 %d 张，此张本轮未识别；请分批发送）", maxImages), placeholder: true}
		}
		queue = queue[:maxImages]
	}

	deadline := time.Now().Add(totalBudget)
	var wg sync.WaitGroup
	sem := make(chan struct{}, concurrency)
	var mu sync.Mutex
	for _, idx := range queue {
		i := idx
		wg.Add(1)
		go func() {
			defer wg.Done()
			left := time.Until(deadline)
			if left < minCallBudget {
				mu.Lock()
				results[i] = result{failed: true, reason: fmt.Sprintf("网关图片识别预算 %ds 已用尽，剩余时间不足以再识别一张", int(totalBudget.Seconds()))}
				mu.Unlock()
				return
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			timeout := callTimeout
			if left < timeout {
				timeout = left
			}
			text, err := s.describeImage(ctx, helperProfile, helperKey, helperProto, helperModel, images[i], timeout)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				results[i] = result{failed: true, reason: err.Error()}
				return
			}
			results[i] = result{text: text}
			s.cacheSet(ctx, images[i].hash, text)
			s.log.Info("图片桥接：新图转述完成", "profile", helperProfile.Name, "model", helperModel, "chars", len(text))
		}()
	}
	wg.Wait()

	freshFails := make([]string, 0)
	for i, img := range images {
		r := results[i]
		text := r.text
		if r.failed {
			freshFails = append(freshFails, r.reason)
			text = "（图片识别失败：" + r.reason + "）"
		}
		img.replace("[图片内容] " + text)
	}
	if len(freshFails) > 0 {
		label := fmt.Sprintf("方案「%s」的辅助模型 %s", cand.Profile.Name, helperModel)
		if viaGlobal {
			label = fmt.Sprintf("图片识别方案「%s」的辅助模型 %s", helperProfile.Name, helperModel)
		}
		fix := "可在设置页把辅助模型换成真正支持视觉的模型"
		if reRejected(freshFails[0]) {
			fix = "请管理员在设置页「全局配置 → 图片识别专用方案」选择一个带通用端点的方案"
		}
		return nil, fmt.Errorf("图片识别失败：%s 没能转述本轮新贴的 %d 张图片（原因：%s）。%s", label, len(freshFails), freshFails[0], fix)
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func reRejected(reason string) bool {
	return strings.Contains(reason, "辅助模型返回 401") || strings.Contains(reason, "辅助模型返回 403") ||
		strings.Contains(reason, "辅助模型返回 405") || strings.Contains(reason, "辅助模型返回 5")
}

func (s *Service) config() *config.Config {
	if s.cfg == nil {
		return config.Default()
	}
	if c := s.cfg(); c != nil {
		return c
	}
	return config.Default()
}

// resolveHelperRoute picks the helper profile + model.
func (s *Service) resolveHelperRoute(cfg *config.Config, member *config.Profile) (*config.Profile, string, bool) {
	if name := strings.TrimSpace(cfg.ImageBridge.Profile); name != "" {
		if p := findProfile(cfg, name); p != nil {
			if m := helperModelFor(p); m != "" {
				return p, m, true
			}
		}
	}
	return member, helperModelFor(member), false
}

func helperModelFor(p *config.Profile) string {
	if p == nil {
		return ""
	}
	if m := strings.TrimSpace(p.ImageBridge.Model); m != "" {
		return m
	}
	keys := make([]string, 0, len(p.ModelAliases))
	for alias := range p.ModelAliases {
		keys = append(keys, alias)
	}
	sort.Strings(keys)
	for _, alias := range keys {
		if v, ok := p.ModelMultimodal[alias]; ok && !v {
			continue
		}
		if target := strings.TrimSpace(p.ModelAliases[alias]); target != "" {
			return target
		}
	}
	return ""
}

func findProfile(cfg *config.Config, name string) *config.Profile {
	if p, ok := cfg.Profiles[name]; ok {
		return p
	}
	for _, p := range cfg.Profiles {
		if p.Name == name || p.Suffix == name {
			return p
		}
	}
	return nil
}

func firstRealKey(p *config.Profile, cfg *config.Config) string {
	keys := make([]string, 0, len(p.Users))
	for k := range p.Users {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		u := p.Users[k]
		if u == nil || u.Disabled || strings.TrimSpace(u.Key) == "" {
			continue
		}
		if member, ok := cfg.Users[k]; ok && member != nil && member.Disabled {
			continue
		}
		return u.Key
	}
	return ""
}

func (s *Service) cacheGet(ctx context.Context, hash string) string {
	if s.db == nil {
		return ""
	}
	var text string
	row := s.db.QueryRowContext(ctx, s.rebind("SELECT text FROM image_bridge_cache WHERE hash = ?"), hash)
	if err := row.Scan(&text); err != nil {
		return ""
	}
	return text
}

func (s *Service) cacheSet(ctx context.Context, hash, text string) {
	if s.db == nil {
		return
	}
	now := time.Now().UnixMilli()
	var q string
	switch s.dialectName() {
	case "mysql":
		q = "INSERT INTO image_bridge_cache (hash, text, ts) VALUES (?, ?, ?) ON DUPLICATE KEY UPDATE text = VALUES(text), ts = VALUES(ts)"
	default:
		q = "INSERT INTO image_bridge_cache (hash, text, ts) VALUES (?, ?, ?) ON CONFLICT (hash) DO UPDATE SET text = excluded.text, ts = excluded.ts"
	}
	if _, err := s.db.ExecContext(ctx, s.rebind(q), hash, text, now); err != nil {
		s.log.Warn("图片桥接：缓存写入失败", "err", err)
		return
	}
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM image_bridge_cache").Scan(&n); err == nil && n > cacheMaxRows {
		var threshold int64
		row := s.db.QueryRowContext(ctx, s.rebind("SELECT ts FROM image_bridge_cache ORDER BY ts DESC LIMIT 1 OFFSET ?"), cacheMaxRows-1)
		if err := row.Scan(&threshold); err == nil {
			_, _ = s.db.ExecContext(ctx, s.rebind("DELETE FROM image_bridge_cache WHERE ts < ?"), threshold)
		}
	}
}

func (s *Service) rebind(q string) string {
	if s.dialect == nil {
		return q
	}
	return s.dialect.Rebind(q)
}

func (s *Service) dialectName() string {
	if s.dialect == nil {
		return "sqlite"
	}
	return s.dialect.Name()
}

func imageHash(b64 string) string {
	sum := sha256.Sum256([]byte(b64))
	return hex.EncodeToString(sum[:])
}

func clampDescription(text string) string {
	s := strings.TrimSpace(text)
	if len(s) <= descMaxChars {
		return s
	}
	cut := s[:descMaxChars]
	stop := -1
	for _, mark := range []string{"。", "；", "\n", ". "} {
		if idx := strings.LastIndex(cut, mark); idx > stop {
			stop = idx
		}
	}
	body := cut
	if stop > int(float64(descMaxChars)*0.6) {
		body = cut[:stop+1]
	}
	return body + "…（描述过长，已截断）"
}
