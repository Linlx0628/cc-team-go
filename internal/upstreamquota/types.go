package upstreamquota

import (
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"cc-team-go/internal/config"
)

// ErrNotFound 表示请求的 provider / site 不在已知目录里。
var ErrNotFound = errors.New("upstreamquota: 平台不存在")

// ErrNotImplemented 表示该平台（或站点抓取）尚未移植。
var ErrNotImplemented = errors.New("upstreamquota: 尚未实现")

// Status 是一个平台（或站点）的额度快照。
//
// Error 非空表示本次查询失败；若之前成功过，Used/Total/Remaining 等保留上次的值并置
// Stale=true。MaskedKey 是脱敏后的凭据，任何字段都不会出现完整 Key。
type Status struct {
	Key        string `json:"key"`
	Label      string `json:"label"`
	Group      string `json:"group"`
	Bucket     string `json:"bucket"` // plan | balance；面板只按这两桶分段
	Provider   string `json:"provider"`
	Credential string `json:"credential,omitempty"` // apiKey | accessKey | none
	Kind       string `json:"kind"`                 // provider | site
	// SiteKey 是站点型平台（Sub2API / NewAPI）的站点 key；普通平台为空。
	SiteKey string `json:"siteKey,omitempty"`

	Enabled      bool `json:"enabled"`
	Configured   bool `json:"configured"`
	ManualOnly   bool `json:"manualOnly"`
	Experimental bool `json:"experimental"`
	OK           bool `json:"ok"`
	Stale        bool `json:"stale"`
	FromCache    bool `json:"fromCache"`
	Alert        bool `json:"alert"`

	Source    string `json:"source"` // keySource：auto / profile / member / inline
	CredLabel string `json:"credLabel"`
	MaskedKey string `json:"maskedKey"`

	Used      float64 `json:"used"`
	Total     float64 `json:"total"`
	Remaining float64 `json:"remaining"`
	Percent   float64 `json:"percent"`
	Unit      string  `json:"unit"`
	Currency  string  `json:"currency"`
	Plan      string  `json:"plan"`

	ResetsAt  time.Time `json:"resetsAt"`
	UpdatedAt time.Time `json:"updatedAt"`

	Error    string   `json:"error"`
	Warnings []string `json:"warnings,omitempty"`
	Items    []Item   `json:"items,omitempty"`

	LatencyMS  int64  `json:"latencyMs"`
	ConsoleURL string `json:"consoleUrl,omitempty"`
	DocsURL    string `json:"docsUrl,omitempty"`
	Note       string `json:"note,omitempty"`

	// Raw 可选细节（控制台入口 / 配置状态 / 套餐信息），给前端展示。
	Raw map[string]any `json:"raw,omitempty"`
}

// Summary 是一次快照的计数汇总（面板顶部的「已配置 / 正常 / 告警」）。
type Summary struct {
	Total        int `json:"total"`
	Configured   int `json:"configured"`
	OK           int `json:"ok"`
	Failed       int `json:"failed"`
	Alerts       int `json:"alerts"`
	Unconfigured int `json:"unconfigured"`
	AlertPercent int `json:"alertPercent"`
}

// Item 是一个平台内部的一条额度明细（余额、某个套餐窗口、某张代金券）。
// 金额字段用指针以区分「没有该字段」与 0。
type Item struct {
	ID        string     `json:"id"`
	Label     string     `json:"label"`
	Kind      string     `json:"kind"` // balance | quota
	Used      *float64   `json:"used"`
	Total     *float64   `json:"total"`
	Remaining *float64   `json:"remaining"`
	Percent   *float64   `json:"percent"`
	Unit      string     `json:"unit,omitempty"`
	ResetsAt  *time.Time `json:"resetsAt,omitempty"`
	Note      string     `json:"note,omitempty"`

	Available *bool `json:"available,omitempty"`
	// Plan 表示这是套餐窗口（GLM Coding Plan 的 token 窗口），前端会圈成一块。
	Plan bool `json:"plan,omitempty"`
	// Voucher 表示这是代金券而不是余额。
	Voucher bool `json:"voucher,omitempty"`
}

// Snapshot 是一次整体查询的结果，Providers / Sites 的顺序稳定。
type Snapshot struct {
	Enabled      bool      `json:"enabled"`
	AlertPercent int       `json:"alertPercent"`
	Providers    []Status  `json:"providers"`
	Sites        []Status  `json:"sites"`
	Summary      Summary   `json:"summary"`
	FetchedAt    time.Time `json:"fetchedAt"`
	CacheSeconds int       `json:"cacheSeconds"`
}

// Deps 是 Service 的依赖。Config 会按需调用以拿到最新配置（含 profiles）。
type Deps struct {
	HTTPClient *http.Client          // 可为 nil；默认 http.Client{}，单请求超时由 config.timeoutMs 控制
	Config     func() *config.Config // 可为 nil（等价于空配置）
	Logger     *slog.Logger          // 可为 nil
}

// Service 是上游额度查询服务，可并发使用。
type Service struct {
	client *http.Client
	cfgFn  func() *config.Config
	log    *slog.Logger

	now func() time.Time

	lastAutoAt time.Time

	mu      sync.Mutex
	cache   map[string]*cacheEntry
	flights map[string]*flight
}

type cacheEntry struct {
	at     time.Time
	status Status
}

// flight 让同一 key 的并发查询只打一次上游。
type flight struct {
	done chan struct{}
	st   Status
}
