package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"im-copilot/internal/admission"
	"im-copilot/internal/channel"
	"im-copilot/internal/config"
	"im-copilot/internal/executor"
	"im-copilot/internal/llm"
	"im-copilot/internal/model"
	"im-copilot/internal/notify"
	"im-copilot/internal/sanitize"
	"im-copilot/internal/sink"
	"im-copilot/internal/store"
)

func (e *WarnConfirmationError) Error() string {
	return fmt.Sprintf("sanitize warnings detected (%d hits), confirmation required", len(e.Hits))
}

type Engine struct {
	cfg       *config.Config
	store     *store.Store
	channels  map[string]channel.Adapter
	executors map[string]executor.Plugin
	sinks     map[string]sink.ReportSink
	llm       llm.Client
	scanner   *sanitize.Scanner
	notifier  *notify.Notifier
	dataDir   string
	logger    *slog.Logger

	selfIDs   map[string]string
	selfMu    sync.RWMutex
	workQueue chan string
	sseMu     sync.Mutex
	sseSubs   map[chan SSEEvent]struct{}
}

func (e *Engine) collectDedupCandidates(ctx context.Context, t *model.Task, execPlugin executor.Plugin) []model.CandidateTask {
	seen := make(map[string]bool)
	var out []model.CandidateTask

	if localTasks, err := e.store.ListRecentChatTasksWithExternal(t.ChannelID, t.ChatID, 24); err == nil {
		for _, lt := range localTasks {
			if lt.ID == t.ID || lt.ExternalTaskID == "" || seen[lt.ExternalTaskID] {
				continue
			}
			st := "running"
			if lt.State == model.StateResolved || lt.State == model.StateClosed || lt.State == model.StateFailed {
				st = "done"
			}
			seen[lt.ExternalTaskID] = true
			out = append(out, model.CandidateTask{
				TaskID:      lt.ExternalTaskID,
				TaskURL:     lt.ExternalTaskURL,
				Title:       lt.Summary,
				Summary:     lt.AggregatedText,
				Status:      st,
				CreatedAtMs: lt.CreatedAtMs,
			})
		}
	}

	if remote, err := execPlugin.SearchTasks(ctx, executor.SearchParams{
		ChannelID:   t.ChannelID,
		ChatID:      t.ChatID,
		Keywords:    t.Keywords,
		WithinHours: 24,
		Limit:       5,
	}); err == nil {
		for _, r := range remote {
			if seen[r.TaskID] {
				continue
			}
			seen[r.TaskID] = true
			out = append(out, r)
		}
	}
	return out
}

func (e *Engine) retryExecutor(ctx context.Context, fn func() error) error {
	backoffs := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	var err error
	for i := 0; i <= len(backoffs); i++ {
		err = fn()
		if err == nil {
			return nil
		}
		var exErr *executor.Error
		if !errors.As(err, &exErr) || !exErr.Retryable || i == len(backoffs) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoffs[i]):
		}
	}
	return err
}

func (e *Engine) absAttachmentPaths(t *model.Task) []string {
	var out []string
	for _, a := range t.Attachments {
		if a.LocalPath != "" {
			out = append(out, filepath.Join(e.dataDir, "attachments", a.LocalPath))
		}
	}
	return out
}

func buildCreateBody(t *model.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "- 来源渠道：%s\n- 来源群：%s (`%s`)\n- 提问人：%s\n\n### 原始问题\n%s\n",
		t.ChannelID, fallbackStr(t.ChatName, t.ChatID), t.ChatID, fallbackStr(t.SenderName, t.SenderID), t.AggregatedText)
	if len(t.Context) > 0 {
		b.WriteString("\n### 群聊上下文\n")
		for _, m := range t.Context {
			fmt.Fprintf(&b, "- %s: %s\n", fallbackStr(m.Sender.Name, m.Sender.UserID), m.Text)
		}
	}
	b.WriteString(admission.DispatchSection(t))
	return b.String()
}

func buildAppendBody(t *model.Task) string {
	b, _ := json.Marshal(t.Keywords)
	return fmt.Sprintf("群聊新增追问（提问人：%s，关键词：%s）：\n\n%s", fallbackStr(t.SenderName, t.SenderID), string(b), t.AggregatedText)
}

func chatLabel(t *model.Task) string {
	if t.ChatName != "" {
		return t.ChatName
	}
	return t.ChatID
}

func fallbackStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
