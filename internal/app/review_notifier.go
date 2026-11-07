package app

import (
	"context"
	"fmt"

	"cc-team-go/internal/notifier"
	"cc-team-go/internal/review"
)

// reviewNotifier adapts review events onto the multi-channel notifier.
type reviewNotifier struct{ n *notifier.Notifier }

func (r reviewNotifier) Notify(ctx context.Context, ev review.Event) {
	if r.n == nil {
		return
	}
	title := fmt.Sprintf("代码评审 #%d", ev.RunID)
	if ev.Repo.Name != "" {
		title += " · " + ev.Repo.Name
	}
	text := ""
	switch ev.Kind {
	case review.EventRun:
		text = fmt.Sprintf("状态：%s", ev.Status)
		if ev.Report != nil {
			text += fmt.Sprintf("\n问题数量：%d", len(ev.Report.Comments))
			if ev.Report.DroppedComments > 0 {
				text += fmt.Sprintf("（丢弃 %d）", ev.Report.DroppedComments)
			}
		}
		if ev.Author.Name != "" {
			text += "\n作者：" + ev.Author.Name
		}
		if ev.Branch != "" {
			text += "\n分支：" + ev.Branch
		}
		if ev.Mode != "" {
			text += "\n触发：" + ev.Mode
		}
	case review.EventFailure:
		text = fmt.Sprintf("评审失败：%s", ev.Message)
	case review.EventDiskFull:
		text = fmt.Sprintf("工作区磁盘不足：%s", ev.Message)
	case review.EventBudget:
		text = fmt.Sprintf("今日评审预算不足：%s", ev.Message)
	default:
		text = ev.Message
	}
	kind := notifier.KindCodeReview
	if ev.Kind == review.EventFailure || ev.Kind == review.EventBudget || ev.Kind == review.EventDiskFull {
		kind = notifier.KindIncident
	}
	r.n.Notify(ctx, notifier.Event{
		Kind:      kind,
		Title:     title,
		Text:      text,
		DedupeKey: fmt.Sprintf("review:run:%d:%s", ev.RunID, ev.Kind),
		DedupeTTL: 0,
	})
}
