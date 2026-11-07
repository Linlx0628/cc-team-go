// Package review 代码评审子系统：持久队列、租约、git/OCR 子进程契约、游标状态机。
//
// 行为基准是旧版 Node 实现
// /Users/linlx/Project/AI Pro/CodingPlanCompare/token-monitor/lib/code-review.mjs
// 与 lib/code-review-ocr.mjs（逐行保真：状态字面量、游标推进规则、env allowlist、
// thinking<80 字符丢弃、coverage 五数组、续评循环）。
//
// 分布式改造点（refactor-plan/notes/03-code-review-mcp.md §9 D-01..D-16）：
//   - code_review_runs 即持久队列；租约 + 心跳，只回收过期租约（禁止全表 reapStale）
//   - 同仓库串行由「领取时探测同仓库活跃任务」保证
//   - 游标按 (repo_id, branch) CAS 更新；manual 补评不推进游标
//   - 预算、限额、幂等 delivery 落库
package review

import (
	"encoding/json"
	"time"
)

// Status is a run status. The literal strings are user-visible contract and are
// pinned by the old test suite; do not rename them.
type Status string

const (
	StatusQueued    Status = "queued"
	StatusSyncing   Status = "syncing"
	StatusRunning   Status = "running"
	StatusParsing   Status = "parsing"
	StatusSuccess   Status = "success"
	StatusWarnings  Status = "completed_with_warnings"
	StatusErrors    Status = "completed_with_errors"
	StatusPartial   Status = "partial"
	StatusSkipped   Status = "skipped"
	StatusFailed    Status = "failed"
	StatusTimeout   Status = "timeout"
	StatusCanceled  Status = "canceled"
	statusUnknownOK Status = "completed_with_errors"
)

// TerminalOK are the terminal statuses that advance the repo cursor.
// skipped is included on purpose: "no new commits" is a valid progress state.
// canceled/failed/timeout are not: the range was not reviewed.
var TerminalOK = map[Status]bool{
	StatusSuccess:  true,
	StatusWarnings: true,
	StatusErrors:   true,
	StatusPartial:  true,
	StatusSkipped:  true,
}

// Terminal is every terminal status (superset of TerminalOK).
var Terminal = map[Status]bool{
	StatusSuccess:  true,
	StatusWarnings: true,
	StatusErrors:   true,
	StatusPartial:  true,
	StatusSkipped:  true,
	StatusFailed:   true,
	StatusTimeout:  true,
	StatusCanceled: true,
}

// ActiveStatuses are non-terminal statuses (the queue/lease universe).
var ActiveStatuses = []Status{StatusQueued, StatusSyncing, StatusRunning, StatusParsing}

// DegradedStatuses are terminal but "done with warnings"; display-layer signal.
var DegradedStatuses = map[Status]bool{
	StatusWarnings: true,
	StatusErrors:   true,
	StatusPartial:  true,
}

// MemberHiddenStatuses are hidden from the member view: these never produced a
// review result. Deliberately NOT the same set as TerminalOK (visibility is a
// display contract; cursor advancement is a scope contract).
var MemberHiddenStatuses = map[Status]bool{
	StatusFailed:   true,
	StatusTimeout:  true,
	StatusCanceled: true,
}

// IsTerminal reports whether s is a terminal status.
func IsTerminal(s Status) bool { return Terminal[s] }

// IsTerminalOK reports whether s advances the repo cursor.
func IsTerminalOK(s Status) bool { return TerminalOK[s] }

// IsActive reports whether s is a non-terminal (in-flight) status.
func IsActive(s Status) bool {
	switch s {
	case StatusQueued, StatusSyncing, StatusRunning, StatusParsing:
		return true
	}
	return false
}

// MemberVisible reports whether the member-facing views may show this status.
func MemberVisible(s Status) bool { return !MemberHiddenStatuses[s] }

// Trigger values, user-visible via labels.
const (
	TriggerManual   = "manual"
	TriggerSchedule = "schedule"
	TriggerAPI      = "api"
	TriggerMCP      = "mcp"
	TriggerWebhook  = "webhook"
)

// TriggerLabels are the Chinese labels used by the admin UI.
var TriggerLabels = map[string]string{
	TriggerManual:   "手动",
	TriggerSchedule: "定时",
	TriggerAPI:      "API",
	TriggerMCP:      "MCP",
	TriggerWebhook:  "推送",
}

// StatusLabels are the Chinese labels used by the admin UI and report HTML.
var StatusLabels = map[Status]string{
	StatusSuccess:  "完成",
	StatusWarnings: "完成(有警告)",
	StatusErrors:   "完成(有错误)",
	StatusPartial:  "部分完成",
	StatusFailed:   "失败",
	StatusTimeout:  "超时",
	StatusCanceled: "已取消",
	StatusSkipped:  "已跳过",
	StatusQueued:   "排队中",
	StatusSyncing:  "同步中",
	StatusRunning:  "评审中",
	StatusParsing:  "解析中",
}

// StatusLabel returns the Chinese label for s (or the raw status).
func StatusLabel(s Status) string {
	if v, ok := StatusLabels[s]; ok {
		return v
	}
	return string(s)
}

// Run mirrors one code_review_runs row plus the distributed-queue columns.
// JSON tags keep the old snake_case wire contract (the admin SPA reads these).
type Run struct {
	ID            int64  `json:"id"`
	RepoID        string `json:"repo_id"`
	RepoName      string `json:"repo_name"`
	Trigger       string `json:"trigger"`
	Actor         string `json:"actor"`
	Branch        string `json:"branch"`
	FromCommit    string `json:"from_commit"`
	ToCommit      string `json:"to_commit"`
	RangeMode     string `json:"range_mode"`
	RangeSource   string `json:"range_source"`
	RangeNote     string `json:"range_note"`
	CommitsCount  int    `json:"commits_count"`
	Status        Status `json:"status"`
	ExitCode      *int64 `json:"exit_code"`
	Error         string `json:"error"`
	ErrorClass    string `json:"error_class"`
	Note          string `json:"note"`
	FilesReviewed int    `json:"files_reviewed"`
	CommentsCount int    `json:"comments_count"`
	DroppedCount  int    `json:"dropped_comments"`
	Unreviewed    int    `json:"unreviewed_count"`
	StandardVer   string `json:"standard_version"`

	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	ElapsedMs        *int64 `json:"elapsed_ms"`

	AttributedRequests int64 `json:"attributed_requests"`
	AttributedInput    int64 `json:"attributed_input"`
	AttributedOutput   int64 `json:"attributed_output"`

	OCRModel    string `json:"ocr_model"`
	OCRProvider string `json:"ocr_provider"`
	SessionID   string `json:"session_id"`

	WarningsJSON   string `json:"warnings_json"`
	FilesJSON      string `json:"files_json"`
	ToolCallsJSON  string `json:"tool_calls_json"`
	CommitsJSON    string `json:"commits_json,omitempty"`
	CoverageJSON   string `json:"coverage_json,omitempty"`
	AutoResumeJSON string `json:"auto_resume_json,omitempty"`
	RawPath        string `json:"raw_path"`

	CursorAdvanced bool   `json:"cursor_advanced"`
	Notified       bool   `json:"notified"`
	Resolved       bool   `json:"resolved"`
	ResolvedAt     string `json:"resolved_at"`
	ResolvedBy     string `json:"resolved_by"`

	AuthorName  string `json:"author_name"`
	AuthorEmail string `json:"author_email"`
	PusherEmail string `json:"pusher_email"`

	CreatedAt  string `json:"created_at"`
	StartedAt  string `json:"started_at"`
	FinishedAt string `json:"finished_at"`

	// Distributed queue columns (0003_review migration).
	LeaseOwner      string `json:"lease_owner,omitempty"`
	LeaseUntilMs    *int64 `json:"lease_until_ms,omitempty"`
	HeartbeatAtMs   *int64 `json:"heartbeat_at_ms,omitempty"`
	Attempt         int    `json:"attempt"`
	CancelRequested bool   `json:"cancel_requested"`
	DeliveryID      string `json:"delivery_id,omitempty"`

	// Display-layer computed fields (old decorateRun/listRuns contract).
	DismissedCount     int         `json:"dismissed_count,omitempty"`
	CoverageIncomplete bool        `json:"coverageIncomplete,omitempty"`
	AutoResume         *AutoResume `json:"autoResume"`
	Coverage           *Coverage   `json:"coverage,omitempty"`
}

// Comment mirrors one code_review_comments row.
type Comment struct {
	ID             int64  `json:"id"`
	RunID          int64  `json:"run_id"`
	RepoID         string `json:"repo_id"`
	Idx            int    `json:"idx"`
	Path           string `json:"path"`
	StartLine      *int64 `json:"start_line"`
	EndLine        *int64 `json:"end_line"`
	Content        string `json:"content"`
	ExistingCode   string `json:"existing_code"`
	SuggestionCode string `json:"suggestion_code"`
	Thinking       string `json:"thinking"`
	Truncated      bool   `json:"truncated"`
	Dismissed      bool   `json:"dismissed"`
	DismissedAt    string `json:"dismissed_at"`
	DismissedBy    string `json:"dismissed_by"`
	DismissReason  string `json:"dismiss_reason"`
}

// RepoState mirrors one code_review_repo_state row (primary key repo_id+branch).
type RepoState struct {
	RepoID              string `json:"repo_id"`
	Branch              string `json:"branch"`
	LastCommit          string `json:"last_commit"`
	LastRunID           *int64 `json:"last_run_id"`
	LastRunAt           string `json:"last_run_at"`
	LastStatus          string `json:"last_status"`
	ConsecutiveFailures int    `json:"consecutive_failures"`
	QueuedAt            string `json:"queued_at"`
	UpdatedAt           string `json:"updated_at"`
}

// Coverage is the parsed manifest.coverage block of an OCR report. It is the
// only authoritative answer to "how much was actually reviewed".
type Coverage struct {
	Selected       int              `json:"selected"`
	Completed      int              `json:"completed"`
	Reused         int              `json:"reused"`
	Failed         int              `json:"failed"`
	Waived         int              `json:"waived"`
	ByClass        map[string]int   `json:"byClass"`
	Reasons        map[string]int   `json:"reasons"`
	Sample         []CoverageSample `json:"sample"`
	CompletedPaths []string         `json:"completedPaths"`
	BudgetExceeded bool             `json:"budgetExceeded"`
	TerminalState  string           `json:"terminalState"`
	EngineMessage  string           `json:"engineMessage"`
	OCRVersion     string           `json:"ocrVersion"`
	BudgetNotice   string           `json:"budgetNotice"`
}

// CoverageSample is one unreviewed-file sample entry (max 10 per run).
type CoverageSample struct {
	Path           string `json:"path"`
	Classification string `json:"classification"`
	Reason         string `json:"reason"`
}

// AutoResume is the auto-resume plan/trace persisted as auto_resume_json and
// exposed on run detail (detail contract: distinguish "disabled" from "ran N
// rounds" from "not needed").
type AutoResume struct {
	Rounds     int    `json:"rounds"`
	Reused     int    `json:"reused"`
	Pending    int    `json:"pending"`
	Configured int    `json:"configured,omitempty"`
	Max        int    `json:"max,omitempty"`
	Stopped    string `json:"stopped"`
}

// ToolCalls is the normalized OCR tool-call statistics.
type ToolCalls struct {
	Total   int            `json:"total"`
	ByTool  map[string]int `json:"byTool"`
	Failure int            `json:"failure"`
}

// LLMInfo is the engine/model attribution block of a report.
type LLMInfo struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// OCRComment is one raw comment object from the engine report.
type OCRComment struct {
	Path           string `json:"path"`
	StartLine      *int64 `json:"start_line"`
	EndLine        *int64 `json:"end_line"`
	Content        string `json:"content"`
	ExistingCode   string `json:"existing_code"`
	SuggestionCode string `json:"suggestion_code"`
	Thinking       string `json:"thinking"`
}

// Report is the parsed OCR report (see readReport in the old code).
type Report struct {
	Raw             json.RawMessage
	Status          Status
	Summary         Summary
	Comments        []OCRComment
	DroppedComments int
	FilterSkipped   bool
	Warnings        []json.RawMessage
	LLM             LLMInfo
	SessionID       string
	Message         string
	Files           []string
	ToolCalls       *ToolCalls
	Coverage        *Coverage
	AutoResume      *AutoResume
}

// Summary is the report summary block. Tokens are summed across resume rounds.
type Summary struct {
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	CacheReadTokens  int64  `json:"cache_read_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
	Elapsed          string `json:"elapsed"`
	FilesReviewed    int    `json:"files_reviewed"`
	BudgetExceeded   bool   `json:"budget_exceeded"`
}

// Range is the resolved review range ("which commits does this run cover").
type Range struct {
	Mode   string // "range" | "single"
	From   string
	To     string
	Source string // "cursor" | "cold" | "rewritten" | "manual"
	Note   string
}

// CommitsList is the capped commit list persisted in commits_json.
type CommitsList struct {
	Total int           `json:"total"`
	List  []CommitBrief `json:"list"`
}

// CommitBrief is one commit entry.
type CommitBrief struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	At      string `json:"at"`
}

// Author is the commit author resolved from git for notification targeting.
type Author struct {
	Name  string
	Email string
}

// Clock is the time source (overridable in tests).
type Clock func() time.Time

// EnqueueOptions controls one enqueue call.
type EnqueueOptions struct {
	Trigger     string
	Actor       string
	From        string
	To          string
	Dedupe      bool
	Branch      string
	PusherEmail string
	DeliveryID  string
}

// EnqueueResult is returned by Service.Enqueue.
type EnqueueResult struct {
	RunID   int64
	Deduped bool
	Skipped bool
	Note    string
}
