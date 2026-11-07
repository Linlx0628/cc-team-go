package admin

import (
	"cc-team-go/internal/config"
	"cc-team-go/internal/review"
)

// reviewRunView is the camelCase HTTP shape of a review run. The review
// package keeps snake_case tags for the worker wire contract; the admin API
// (OpenAPI ReviewRun) is camelCase, so the transport shape is mapped here.
type reviewRunView struct {
	ID                 int64              `json:"id"`
	RepoID             string             `json:"repoId"`
	RepoName           string             `json:"repoName"`
	Repo               string             `json:"repo"` // legacy SPA alias for repoName
	Trigger            string             `json:"trigger"`
	TriggerLabel       string             `json:"triggerLabel"`
	Actor              string             `json:"actor,omitempty"`
	Branch             string             `json:"branch,omitempty"`
	FromCommit         string             `json:"fromCommit,omitempty"`
	ToCommit           string             `json:"toCommit,omitempty"`
	Commit             string             `json:"commit,omitempty"` // legacy SPA alias for toCommit
	RangeMode          string             `json:"rangeMode,omitempty"`
	RangeSource        string             `json:"rangeSource,omitempty"`
	RangeNote          string             `json:"rangeNote,omitempty"`
	CommitsCount       int                `json:"commitsCount"`
	Status             string             `json:"status"`
	StatusLabel        string             `json:"statusLabel"`
	ExitCode           *int64             `json:"exitCode,omitempty"`
	Error              string             `json:"error,omitempty"`
	ErrorClass         string             `json:"errorClass,omitempty"`
	Note               string             `json:"note,omitempty"`
	FilesReviewed      int                `json:"filesReviewed"`
	CommentsCount      int                `json:"commentsCount"`
	Comments           int                `json:"comments"` // legacy SPA alias
	DismissedCount     int                `json:"dismissedCount,omitempty"`
	DroppedComments    int                `json:"droppedComments"`
	UnreviewedCount    int                `json:"unreviewedCount"`
	CoverageIncomplete bool               `json:"coverageIncomplete,omitempty"`
	StandardVersion    string             `json:"standardVersion,omitempty"`
	InputTokens        int64              `json:"inputTokens"`
	OutputTokens       int64              `json:"outputTokens"`
	CacheReadTokens    int64              `json:"cacheReadTokens"`
	CacheWriteTokens   int64              `json:"cacheWriteTokens"`
	ElapsedMs          *int64             `json:"elapsedMs,omitempty"`
	DurationMs         int64              `json:"durationMs"`
	AttributedRequests int64              `json:"attributedRequests"`
	AttributedInput    int64              `json:"attributedInput"`
	AttributedOutput   int64              `json:"attributedOutput"`
	OCRModel           string             `json:"ocrModel,omitempty"`
	OCRProvider        string             `json:"ocrProvider,omitempty"`
	SessionID          string             `json:"sessionId,omitempty"`
	AuthorName         string             `json:"authorName,omitempty"`
	AuthorEmail        string             `json:"authorEmail,omitempty"`
	PusherEmail        string             `json:"pusherEmail,omitempty"`
	CursorAdvanced     bool               `json:"cursorAdvanced"`
	Notified           bool               `json:"notified"`
	Resolved           bool               `json:"resolved"`
	ResolvedAt         string             `json:"resolvedAt,omitempty"`
	ResolvedBy         string             `json:"resolvedBy,omitempty"`
	DeliveryID         string             `json:"deliveryId,omitempty"`
	AutoResume         *review.AutoResume `json:"autoResume,omitempty"`
	Coverage           *review.Coverage   `json:"coverage,omitempty"`
	CreatedAt          string             `json:"createdAt,omitempty"`
	StartedAt          string             `json:"startedAt,omitempty"`
	FinishedAt         string             `json:"finishedAt,omitempty"`
}

func runView(run *review.Run) reviewRunView {
	if run == nil {
		return reviewRunView{}
	}
	v := reviewRunView{
		ID:                 run.ID,
		RepoID:             run.RepoID,
		RepoName:           run.RepoName,
		Repo:               run.RepoName,
		Trigger:            run.Trigger,
		TriggerLabel:       review.TriggerLabels[run.Trigger],
		Actor:              run.Actor,
		Branch:             run.Branch,
		FromCommit:         run.FromCommit,
		ToCommit:           run.ToCommit,
		Commit:             run.ToCommit,
		RangeMode:          run.RangeMode,
		RangeSource:        run.RangeSource,
		RangeNote:          run.RangeNote,
		CommitsCount:       run.CommitsCount,
		Status:             string(run.Status),
		StatusLabel:        review.StatusLabel(run.Status),
		ExitCode:           run.ExitCode,
		Error:              run.Error,
		ErrorClass:         run.ErrorClass,
		Note:               run.Note,
		FilesReviewed:      run.FilesReviewed,
		CommentsCount:      run.CommentsCount,
		Comments:           run.CommentsCount,
		DismissedCount:     run.DismissedCount,
		DroppedComments:    run.DroppedCount,
		UnreviewedCount:    run.Unreviewed,
		CoverageIncomplete: run.CoverageIncomplete,
		StandardVersion:    run.StandardVer,
		InputTokens:        run.InputTokens,
		OutputTokens:       run.OutputTokens,
		CacheReadTokens:    run.CacheReadTokens,
		CacheWriteTokens:   run.CacheWriteTokens,
		ElapsedMs:          run.ElapsedMs,
		AttributedRequests: run.AttributedRequests,
		AttributedInput:    run.AttributedInput,
		AttributedOutput:   run.AttributedOutput,
		OCRModel:           run.OCRModel,
		OCRProvider:        run.OCRProvider,
		SessionID:          run.SessionID,
		AuthorName:         run.AuthorName,
		AuthorEmail:        run.AuthorEmail,
		PusherEmail:        run.PusherEmail,
		CursorAdvanced:     run.CursorAdvanced,
		Notified:           run.Notified,
		Resolved:           run.Resolved,
		ResolvedAt:         run.ResolvedAt,
		ResolvedBy:         run.ResolvedBy,
		DeliveryID:         run.DeliveryID,
		AutoResume:         run.AutoResume,
		Coverage:           run.Coverage,
		CreatedAt:          run.CreatedAt,
		StartedAt:          run.StartedAt,
		FinishedAt:         run.FinishedAt,
	}
	if run.ElapsedMs != nil {
		v.DurationMs = *run.ElapsedMs
	}
	return v
}

func runViews(runs []review.Run) []reviewRunView {
	out := make([]reviewRunView, 0, len(runs))
	for i := range runs {
		out = append(out, runView(&runs[i]))
	}
	return out
}

// reviewCommentView is the camelCase transport shape of one finding.
type reviewCommentView struct {
	ID             int64  `json:"id"`
	RunID          int64  `json:"runId"`
	RepoID         string `json:"repoId"`
	Idx            int    `json:"idx"`
	Path           string `json:"path"`
	StartLine      *int64 `json:"startLine,omitempty"`
	EndLine        *int64 `json:"endLine,omitempty"`
	Content        string `json:"content"`
	ExistingCode   string `json:"existingCode,omitempty"`
	SuggestionCode string `json:"suggestionCode,omitempty"`
	Thinking       string `json:"thinking,omitempty"`
	Truncated      bool   `json:"truncated,omitempty"`
	Dismissed      bool   `json:"dismissed"`
	DismissedAt    string `json:"dismissedAt,omitempty"`
	DismissedBy    string `json:"dismissedBy,omitempty"`
	DismissReason  string `json:"dismissReason,omitempty"`
}

func commentView(c *review.Comment) reviewCommentView {
	if c == nil {
		return reviewCommentView{}
	}
	return reviewCommentView{
		ID:             c.ID,
		RunID:          c.RunID,
		RepoID:         c.RepoID,
		Idx:            c.Idx,
		Path:           c.Path,
		StartLine:      c.StartLine,
		EndLine:        c.EndLine,
		Content:        c.Content,
		ExistingCode:   c.ExistingCode,
		SuggestionCode: c.SuggestionCode,
		Thinking:       c.Thinking,
		Truncated:      c.Truncated,
		Dismissed:      c.Dismissed,
		DismissedAt:    c.DismissedAt,
		DismissedBy:    c.DismissedBy,
		DismissReason:  c.DismissReason,
	}
}

func commentViews(comments []review.Comment) []reviewCommentView {
	out := make([]reviewCommentView, 0, len(comments))
	for i := range comments {
		out = append(out, commentView(&comments[i]))
	}
	return out
}

// reviewScheduleView / reviewOverridesView mirror config shapes but keep the
// JSON contract explicit (credential masking happens in reviewRepoView).
type reviewScheduleView struct {
	Mode          string `json:"mode"`
	IntervalHours int    `json:"intervalHours"`
	At            string `json:"at"`
	Weekdays      []int  `json:"weekdays"`
}

type reviewOverridesView struct {
	Exclude          []string `json:"exclude,omitempty"`
	Background       string   `json:"background,omitempty"`
	TimeoutMinutes   int      `json:"timeoutMinutes,omitempty"`
	ColdStartCommits int      `json:"coldStartCommits,omitempty"`
}

// reviewRepoView is the credential-masked admin representation of a repo.
type reviewRepoView struct {
	ID          string              `json:"id"`
	Name        string              `json:"name"`
	Source      string              `json:"source"`
	URL         string              `json:"url"`
	LocalPath   string              `json:"localPath,omitempty"`
	Branch      string              `json:"branch"`
	AuthType    string              `json:"authType"`
	Username    string              `json:"username,omitempty"`
	Credential  string              `json:"credential,omitempty"`
	Enabled     bool                `json:"enabled"`
	APITrigger  bool                `json:"apiTrigger"`
	PushTrigger bool                `json:"pushTrigger"`
	Members     []string            `json:"members"`
	Schedule    reviewScheduleView  `json:"schedule"`
	Overrides   reviewOverridesView `json:"overrides"`
	CreatedAt   string              `json:"createdAt,omitempty"`
	UpdatedAt   string              `json:"updatedAt,omitempty"`
}

func repoView(r *config.ReviewRepo) reviewRepoView {
	if r == nil {
		return reviewRepoView{}
	}
	members := r.Members
	if members == nil {
		members = []string{}
	}
	credential := ""
	if r.Credential != "" {
		credential = maskSecret(r.Credential)
	}
	return reviewRepoView{
		ID:          r.ID,
		Name:        r.Name,
		Source:      r.Source,
		URL:         r.URL,
		LocalPath:   r.LocalPath,
		Branch:      r.Branch,
		AuthType:    r.AuthType,
		Username:    r.Username,
		Credential:  credential,
		Enabled:     r.Enabled,
		APITrigger:  r.APITrigger,
		PushTrigger: r.PushTrigger,
		Members:     append([]string(nil), members...),
		Schedule: reviewScheduleView{
			Mode:          r.Schedule.Mode,
			IntervalHours: r.Schedule.IntervalHours,
			At:            r.Schedule.At,
			Weekdays:      append([]int(nil), r.Schedule.Weekdays...),
		},
		Overrides: reviewOverridesView{
			Exclude:          append([]string(nil), r.Overrides.Exclude...),
			TimeoutMinutes:   intOrZero(r.Overrides.TimeoutMinutes),
			ColdStartCommits: intOrZero(r.Overrides.ColdStartCommits),
		},
		CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt,
	}
}

func intOrZero(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}
