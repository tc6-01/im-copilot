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

	"golang.org/x/sync/errgroup"

	"im-copilot/internal/channel"
	"im-copilot/internal/config"
	"im-copilot/internal/executor"
	"im-copilot/internal/llm"
	"im-copilot/internal/model"
	"im-copilot/internal/notify"
	"im-copilot/internal/report"
	"im-copilot/internal/sanitize"
	"im-copilot/internal/sink"
	"im-copilot/internal/store"
)

type SSEEvent struct {
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}

type WarnConfirmationError struct {
	Hits []model.SanitizeHit `json:"hits"`
}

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

func New(
	cfg *config.Config,
	st *store.Store,
	chs map[string]channel.Adapter,
	execs map[string]executor.Plugin,
	sinks map[string]sink.ReportSink,
	llmClient llm.Client,
	scanner *sanitize.Scanner,
	notifier *notify.Notifier,
	dataDir string,
	logger *slog.Logger,
) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		cfg:       cfg,
		store:     st,
		channels:  chs,
		executors: execs,
		sinks:     sinks,
		llm:       llmClient,
		scanner:   scanner,
		notifier:  notifier,
		dataDir:   dataDir,
		logger:    logger,
		selfIDs:   make(map[string]string),
		workQueue: make(chan string, 128),
		sseSubs:   make(map[chan SSEEvent]struct{}),
	}
}

func (e *Engine) DataDir() string { return e.dataDir }

func (e *Engine) SubscribeSSE() (<-chan SSEEvent, func()) {
	ch := make(chan SSEEvent, 32)
	e.sseMu.Lock()
	e.sseSubs[ch] = struct{}{}
	e.sseMu.Unlock()
	return ch, func() {
		e.sseMu.Lock()
		delete(e.sseSubs, ch)
		e.sseMu.Unlock()
	}
}

func (e *Engine) emit(eventType string, payload any) {
	ev := SSEEvent{Type: eventType, Payload: payload}
	e.sseMu.Lock()
	defer e.sseMu.Unlock()
	for ch := range e.sseSubs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (e *Engine) Run(ctx context.Context) error {
	for id, ch := range e.channels {
		if selfID, err := ch.SelfUserID(ctx); err == nil && selfID != "" {
			e.selfMu.Lock()
			e.selfIDs[id] = selfID
			e.selfMu.Unlock()
		}
	}

	e.recoverOnStartup(ctx)

	g, gctx := errgroup.WithContext(ctx)

	// 4 fixed worker goroutines to prevent CLI/LLM spikes.
	for i := 0; i < 4; i++ {
		g.Go(func() error {
			e.workerLoop(gctx)
			return nil
		})
	}

	// Debounce window claimer (1s tick).
	g.Go(func() error {
		e.debounceLoop(gctx)
		return nil
	})

	// Slow tracker + draft reaper (30s tick).
	g.Go(func() error {
		e.trackerLoop(gctx)
		return nil
	})

	// Health inspector (10m tick).
	g.Go(func() error {
		e.healthLoop(gctx)
		return nil
	})

	// Channel stream listeners.
	for id, ch := range e.channels {
		cid, adapter := id, ch
		g.Go(func() error {
			e.listenChannel(gctx, cid, adapter)
			return nil
		})
	}

	return g.Wait()
}

func (e *Engine) recoverOnStartup(ctx context.Context) {
	// 1. Resume in-flight tasks.
	inFlight, err := e.store.ListTasksByStates("TRIAGING", "DISPATCHING", "RUNNING")
	if err == nil {
		for _, t := range inFlight {
			switch t.State {
			case "TRIAGING", "DISPATCHING":
				if t.ExternalTaskID != "" {
					e.moveToTracking(ctx, t)
				} else {
					e.enqueue(t.ID)
				}
			case "RUNNING":
				e.moveToTracking(ctx, t)
			}
		}
	}
	// 2. Catch up missed mentions since last checkpoint for each channel.
	for cid := range e.channels {
		e.catchUpChannel(ctx, cid)
	}
}

func (e *Engine) listenChannel(ctx context.Context, channelID string, adapter channel.Adapter) {
	evCh := make(chan model.IMEvent, 64)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-evCh:
				e.HandleEvent(ctx, ev)
			}
		}
	}()

	backoff := time.Second
	first := true
	for {
		if ctx.Err() != nil {
			return
		}
		if !first {
			e.catchUpChannel(ctx, channelID)
		}
		first = false

		started := time.Now()
		err := adapter.SubscribeEvents(ctx, evCh)
		if ctx.Err() != nil {
			return
		}
		e.logger.Warn("channel stream stopped, reconnecting", "channel_id", channelID, "err", err, "backoff", backoff)
		if time.Since(started) > 2*time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
		}
	}
}

func (e *Engine) catchUpChannel(ctx context.Context, channelID string) {
	adapter, ok := e.channels[channelID]
	if !ok {
		return
	}
	cp, has := e.store.GetCheckpoint(channelID)
	if !has || cp.LastEventAtMs <= 0 {
		return
	}
	now := time.Now().UnixMilli()
	since := cp.LastEventAtMs - 60_000
	if minSince := now - 24*3600*1000; since < minSince {
		since = minSince
	}
	for _, chatID := range e.cfg.WhitelistedChats(channelID) {
		events, err := adapter.ListMentionsSince(ctx, chatID, since)
		if err != nil {
			e.logger.Warn("catch-up list mentions failed", "channel_id", channelID, "chat_id", chatID, "err", err)
			continue
		}
		for _, ev := range events {
			e.HandleEvent(ctx, ev)
		}
	}
}

// HandleEvent ingests a single normalized IMEvent (also callable directly in tests).
func (e *Engine) HandleEvent(ctx context.Context, ev model.IMEvent) {
	if ev.IdempotencyKey == "" {
		ev.IdempotencyKey = fmt.Sprintf("%s:%s:%s", ev.ChannelID, ev.ChatID, ev.MessageID)
	}
	if e.store.IsOutboundEcho(ev.ChannelID, ev.MessageID) {
		return
	}

	e.selfMu.RLock()
	selfID := e.selfIDs[ev.ChannelID]
	e.selfMu.RUnlock()

	filterOutcome := "accepted"
	routeName := ""
	if selfID != "" && ev.Sender.UserID == selfID {
		filterOutcome = "filtered_self"
	} else if r, ok := e.cfg.MatchRoute(ev.ChannelID, ev.ChatID); !ok {
		filterOutcome = "filtered_non_whitelist"
	} else {
		routeName = r.Name
	}

	// Only enrich whitelist-accepted events to avoid unnecessary CLI calls.
	if filterOutcome == "accepted" {
		if ch, ok := e.channels[ev.ChannelID]; ok {
			if ev.ChatName == "" {
				if cached := e.store.GetCachedChatName(ev.ChannelID, ev.ChatID); cached != "" {
					ev.ChatName = cached
				} else if resolved := ch.ResolveChatName(ctx, ev.ChatID); resolved != "" {
					ev.ChatName = resolved
					e.store.CacheChatName(ev.ChannelID, ev.ChatID, resolved)
				}
			} else {
				e.store.CacheChatName(ev.ChannelID, ev.ChatID, ev.ChatName)
			}
			attachDir := filepath.Join(e.dataDir, "attachments", ev.MessageID)
			ch.EnrichEvent(ctx, &ev, attachDir)
		}
	}

	windowMs := int64(e.cfg.Defaults.DebounceWindowSec) * 1000
	maxWaitMs := int64(e.cfg.Defaults.DebounceMaxWaitSec) * 1000
	task, dup, err := e.store.AcceptOrFilterEvent(ev, filterOutcome, routeName, windowMs, maxWaitMs)
	if err != nil {
		e.logger.Error("accept event failed", "idempotency_key", ev.IdempotencyKey, "err", err)
		return
	}
	if dup || task == nil {
		return
	}
	e.logger.Info("event accepted into task",
		"idempotency_key", ev.IdempotencyKey,
		"channel_id", ev.ChannelID,
		"chat_id", ev.ChatID,
		"task_id", task.ID,
		"state", task.State,
	)
	e.emit("task_upserted", task)
}

func (e *Engine) debounceLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.FlushReadyAggregations()
		}
	}
}

func (e *Engine) FlushReadyAggregations() {
	tasks, err := e.store.ClaimReadyAggregatingTasks(time.Now().UnixMilli())
	if err != nil {
		return
	}
	for _, t := range tasks {
		e.enqueue(t.ID)
	}
}

func (e *Engine) enqueue(taskID string) {
	select {
	case e.workQueue <- taskID:
	default:
		go func() { e.workQueue <- taskID }()
	}
}

func (e *Engine) workerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case taskID := <-e.workQueue:
			e.ProcessTask(ctx, taskID)
		}
	}
}

// ProcessTask runs triage, dispatch, fast polling, optional report publishing, and draft generation.
func (e *Engine) ProcessTask(ctx context.Context, taskID string) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return
	}
	route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
	if !ok {
		return
	}

	if t.State == "TRIAGING" {
		// 1. Fetch pre-context and follow-up messages during the debounce window.
		if ch, ok := e.channels[t.ChannelID]; ok {
			msgs, ferr := ch.FetchContext(ctx, channel.FetchContextParams{
				ChatID:          t.ChatID,
				ThreadID:        t.ThreadID,
				AnchorMessageID: t.AnchorMessageID,
				AnchorTimeMs:    t.DebounceFirstMs,
				BeforeLimit:     e.cfg.Defaults.ContextBeforeLimit,
				AfterUntilMs:    t.DebounceExpireMs,
				FollowSenderID:  t.SenderID,
			})
			if ferr == nil {
				t.Context = msgs
				var followTexts []string
				for _, m := range msgs {
					if m.IsFollow && strings.TrimSpace(m.Text) != "" && !strings.Contains(t.AggregatedText, strings.TrimSpace(m.Text)) {
						followTexts = append(followTexts, strings.TrimSpace(m.Text))
					}
				}
				if len(followTexts) > 0 {
					t.AggregatedText = strings.TrimSpace(t.AggregatedText + "\n" + strings.Join(followTexts, "\n"))
				}
			}
		}

		// 2. LLM Triage (tool-free).
		allowed := make([]string, 0, len(route.IntentDispatch))
		for _, d := range route.IntentDispatch {
			allowed = append(allowed, d.Intent)
		}
		tr, terr := e.llm.Triage(ctx, t.ChatName, t.AggregatedText, t.Context, allowed)
		if terr != nil {
			e.logger.Warn("llm triage degraded to manual", "task_id", t.ID, "err", terr)
		}
		t.Intent = tr.Intent
		t.IntentConfidence = tr.Confidence
		t.Summary = tr.Summary
		t.Keywords = tr.Keywords

		if tr.Intent == "no_action" {
			t.State = "AUTO_IGNORED"
			_ = e.store.SaveTask(t)
			e.emit("task_upserted", t)
			return
		}

		dispatch, hasDispatch := route.FindDispatch(tr.Intent)
		if !hasDispatch || tr.Confidence < e.cfg.Defaults.TriageMinConfidence {
			t.State = "MANUAL"
			t.ReportMode = e.cfg.EffectiveReportOutput(route, nil).Mode
			d, derr := e.store.SaveTaskAndCreateDraft(t, "manual", "", route.SanitizeProfile, nil, e.cfg.Defaults.DraftExpireHours)
			if derr == nil {
				e.emit("draft_upserted", d)
				e.notifier.Notify(t.ChatID, "待人工回复 · "+chatLabel(t), t.Summary)
			}
			return
		}

		t.ExecutorID = dispatch.Executor
		t.TargetAgent = dispatch.TargetAgent
		t.DispatchMode = dispatch.Mode
		ro := e.cfg.EffectiveReportOutput(route, dispatch)
		t.ReportMode = ro.Mode
		t.ReportSinkID = ro.Sink
		t.State = "DISPATCHING"
		_ = e.store.SaveTask(t)
		e.emit("task_upserted", t)
	}

	if t.State == "DISPATCHING" {
		e.dispatchAndRun(ctx, t, route, false)
	}
}

func (e *Engine) dispatchAndRun(ctx context.Context, t *model.Task, route *config.Route, forceCreate bool) {
	execPlugin, ok := e.executors[t.ExecutorID]
	if !ok {
		e.failTask(ctx, t, route, "unregistered executor "+t.ExecutorID)
		return
	}

	var extID, extURL string
	if !forceCreate {
		candidates := e.collectDedupCandidates(ctx, t, execPlugin)
		dedupRes, _ := e.llm.Dedup(ctx, t.Summary, t.AggregatedText, candidates)
		if dedupRes.Decision == "append" && dedupRes.TaskID != "" {
			err := e.retryExecutor(ctx, func() error {
				return execPlugin.AppendToTask(ctx, executor.AppendParams{
					TaskID:         dedupRes.TaskID,
					Content:        buildAppendBody(t),
					IdempotencyKey: t.ID,
					AttachmentPath: e.absAttachmentPaths(t),
				})
			})
			if err == nil {
				t.DedupDecision = "append"
				extID = dedupRes.TaskID
				for _, c := range candidates {
					if c.TaskID == extID {
						extURL = c.TaskURL
						break
					}
				}
			}
		}
	}

	if extID == "" {
		var created executor.CreatedTask
		err := e.retryExecutor(ctx, func() error {
			var cerr error
			created, cerr = execPlugin.CreateTask(ctx, executor.CreateParams{
				TargetAgent:    t.TargetAgent,
				Title:          fallbackStr(t.Summary, "技术支持问题"),
				Description:    buildCreateBody(t),
				AttachmentPath: e.absAttachmentPaths(t),
				Metadata: map[string]string{
					"im_copilot_chat":    t.ChannelID + ":" + t.ChatID,
					"im_copilot_task_id": t.ID,
				},
			})
			return cerr
		})
		if err != nil {
			e.failTask(ctx, t, route, err.Error())
			return
		}
		if forceCreate {
			t.DedupDecision = "manual_recreated"
		} else {
			t.DedupDecision = "create"
		}
		extID = created.TaskID
		extURL = created.TaskURL
	}

	t.ExternalTaskID = extID
	t.ExternalTaskURL = extURL
	t.State = "RUNNING"
	_ = e.store.SaveTask(t)
	e.emit("task_upserted", t)

	if t.DispatchMode == "fast" {
		// Fast 45s timer starts strictly after L3 CreateTask / AppendToTask succeeds.
		deadline := time.Now().Add(time.Duration(e.cfg.Defaults.FastTaskTimeoutSec) * time.Second)
		pollInterval := time.Duration(e.cfg.Defaults.FastPollIntervalSec) * time.Second
		for time.Now().Before(deadline) {
			st, err := execPlugin.GetTaskStatus(ctx, t.ExternalTaskID)
			if err == nil {
				if st.NativeURL != "" {
					t.ExternalTaskURL = st.NativeURL
				}
				switch st.State {
				case executor.StateCompleted:
					e.completeTaskWithStatus(ctx, t, route, st)
					return
				case executor.StateFailed, executor.StateCancelled:
					e.failTask(ctx, t, route, "executor returned "+string(st.State))
					return
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pollInterval):
			}
		}
		e.logger.Info("fast task timed out, degrading to slow tracking", "task_id", t.ID, "external_task_id", t.ExternalTaskID)
	}

	// Slow mode or fast task timeout -> emit interim draft and enter TRACKING.
	e.moveToTracking(ctx, t)
}

func (e *Engine) moveToTracking(ctx context.Context, t *model.Task) {
	route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
	if !ok {
		return
	}
	now := time.Now().UnixMilli()
	t.State = "TRACKING"
	t.NextPollAtMs = now + int64(e.cfg.Defaults.SlowPollIntervalSec)*1000
	if t.TrackDeadlineMs == 0 {
		t.TrackDeadlineMs = now + int64(e.cfg.Defaults.SlowTrackMaxHours)*3600*1000
	}

	if e.store.HasAnyDraft(t.ID) {
		_ = e.store.SaveTask(t)
		e.emit("task_upserted", t)
		return
	}

	taskURL := ""
	if route.InterimWithTaskURL != nil && *route.InterimWithTaskURL {
		taskURL = t.ExternalTaskURL
	}
	text, _ := e.llm.Rewrite(ctx, "interim", t.AggregatedText, "", "", "", taskURL, nil, route.SanitizeProfile)
	hits := e.scanner.Scan(route.SanitizeProfile, text)
	d, err := e.store.SaveTaskAndCreateDraft(t, "interim", text, route.SanitizeProfile, hits, e.cfg.Defaults.DraftExpireHours)
	if err == nil {
		e.emit("draft_upserted", d)
		e.notifier.Notify(t.ChatID, "过渡草稿待审核 · "+chatLabel(t), t.Summary)
	}
}

func (e *Engine) completeTaskWithStatus(ctx context.Context, t *model.Task, route *config.Route, st executor.TaskStatus) {
	t.L3Summary = st.Summary
	t.L3RootCause = st.RootCause
	t.L3Steps = st.Steps
	t.L3Limitations = st.Limitations
	t.L3References = st.References
	if st.NativeURL != "" {
		t.ExternalTaskURL = st.NativeURL
	}

	// Optional auto-publish of InvestigationReport via configured ReportSink.
	dispatch, _ := route.FindDispatch(t.Intent)
	ro := e.cfg.EffectiveReportOutput(route, dispatch)
	t.ReportMode = ro.Mode
	if ro.Mode == "auto" && ro.Sink != "" {
		if err := e.publishReportLocked(ctx, t, ro.Sink, ro.TargetFolder, route.SanitizeProfile); err != nil {
			// Sink error must NEVER block final draft generation.
			e.logger.Warn("auto publish report failed, keeping process in-place", "task_id", t.ID, "sink_id", ro.Sink, "err", err)
		}
	}

	// Build final draft (if ReportSink published a URL, include it; otherwise keep process in-place).
	taskURL := ""
	if route.InterimWithTaskURL != nil && *route.InterimWithTaskURL {
		taskURL = t.ExternalTaskURL
	}
	text, _ := e.llm.Rewrite(ctx, "final", t.AggregatedText, t.L3Summary, t.L3RootCause, t.ReportURL, taskURL, t.L3References, route.SanitizeProfile)
	hits := e.scanner.Scan(route.SanitizeProfile, text)
	t.State = "RESOLVED"
	t.NextPollAtMs = 0
	d, err := e.store.SaveTaskAndCreateDraft(t, "final", text, route.SanitizeProfile, hits, e.cfg.Defaults.DraftExpireHours)
	if err == nil {
		e.emit("draft_upserted", d)
		e.notifier.Notify(t.ChatID, "结论草稿待审核 · "+chatLabel(t), t.Summary)
	}
}

func (e *Engine) failTask(ctx context.Context, t *model.Task, route *config.Route, reason string) {
	t.State = "FAILED"
	t.LastError = reason
	t.NextPollAtMs = 0
	text, _ := e.llm.Rewrite(ctx, "failure", t.AggregatedText, "", "", "", t.ExternalTaskURL, nil, route.SanitizeProfile)
	hits := e.scanner.Scan(route.SanitizeProfile, text)
	d, err := e.store.SaveTaskAndCreateDraft(t, "failure", text, route.SanitizeProfile, hits, e.cfg.Defaults.DraftExpireHours)
	if err == nil {
		e.emit("draft_upserted", d)
		e.notifier.Notify(t.ChatID, "后台排查失败 · "+chatLabel(t), reason)
	}
}

func (e *Engine) trackerLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.PollDueSlowTasks(ctx)
			if n, err := e.store.ExpireStaleDrafts(time.Now().UnixMilli()); err == nil && n > 0 {
				e.emit("draft_upserted", map[string]any{"expired": n})
			}
		}
	}
}

func (e *Engine) PollDueSlowTasks(ctx context.Context) {
	now := time.Now().UnixMilli()
	tasks, err := e.store.ListDueTrackingTasks(now)
	if err != nil {
		return
	}
	for _, t := range tasks {
		route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
		if !ok {
			continue
		}
		if t.TrackDeadlineMs > 0 && now >= t.TrackDeadlineMs {
			e.failTask(ctx, t, route, "slow task tracking exceeded max hours")
			continue
		}
		execPlugin, ok := e.executors[t.ExecutorID]
		if !ok {
			continue
		}
		st, err := execPlugin.GetTaskStatus(ctx, t.ExternalTaskID)
		if err != nil {
			t.NextPollAtMs = now + int64(e.cfg.Defaults.SlowPollIntervalSec)*1000
			_ = e.store.SaveTask(t)
			continue
		}
		switch st.State {
		case executor.StateCompleted:
			e.completeTaskWithStatus(ctx, t, route, st)
		case executor.StateFailed, executor.StateCancelled:
			e.failTask(ctx, t, route, "slow task ended with "+string(st.State))
		default:
			t.NextPollAtMs = now + int64(e.cfg.Defaults.SlowPollIntervalSec)*1000
			_ = e.store.SaveTask(t)
		}
	}
}

func (e *Engine) healthLoop(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snap := e.HealthSnapshot(ctx)
			e.emit("health_changed", snap)
		}
	}
}

func (e *Engine) HealthSnapshot(ctx context.Context) map[string]any {
	chHealth := make(map[string]model.HealthStatus, len(e.channels))
	for id, ch := range e.channels {
		st := ch.Health(ctx)
		chHealth[id] = st
		recovered := e.store.UpdateChannelHealth(id, st.OK, st.Reason)
		if !st.OK {
			e.notifier.Notify("health:"+id, "渠道状态异常 · "+id, st.Reason)
		} else if recovered {
			go e.catchUpChannel(context.Background(), id)
		}
	}
	exHealth := make(map[string]model.HealthStatus, len(e.executors))
	for id, ex := range e.executors {
		exHealth[id] = ex.Health(ctx)
	}
	sinkHealth := make(map[string]model.HealthStatus, len(e.sinks))
	sinkList := make([]map[string]string, 0, len(e.sinks))
	for id, sk := range e.sinks {
		sinkHealth[id] = sk.Health(ctx)
		sinkList = append(sinkList, map[string]string{"id": id, "adapter": sk.AdapterType()})
	}
	checkpoints, _ := e.store.ListCheckpoints()
	return map[string]any{
		"channels":    chHealth,
		"executors":   exHealth,
		"sinks":       sinkHealth,
		"sink_list":   sinkList,
		"llm":         e.llm.Health(ctx),
		"checkpoints": checkpoints,
	}
}

// --- Human-in-the-Loop L4 Actions ---

func (e *Engine) SendDraft(ctx context.Context, draftID, text string, confirmWarn bool) (*model.Draft, error) {
	d, err := e.store.GetDraft(draftID)
	if err != nil {
		return nil, err
	}
	if d.Task == nil {
		return nil, errors.New("draft task missing")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("reply text cannot be empty")
	}

	hits := e.scanner.Scan(d.SanitizeProfile, text)
	if len(hits) > 0 && !confirmWarn {
		return nil, &WarnConfirmationError{Hits: hits}
	}

	approval := model.ApprovalRecord{
		DraftID:    draftID,
		ApprovedAt: time.Now().UnixMilli(),
		TextSha256: model.SHA256Hex(text),
	}
	sendingDraft, err := e.store.MarkDraftSending(draftID, text, hits, approval)
	if err != nil {
		return nil, err
	}
	e.emit("draft_upserted", sendingDraft)

	ch, ok := e.channels[d.Task.ChannelID]
	if !ok {
		_ = e.store.FinishDraftSend(draftID, "SEND_FAILED", "", "channel not registered", 0)
		return nil, fmt.Errorf("channel %s not registered", d.Task.ChannelID)
	}

	res := ch.SendMessage(ctx, channel.SendParams{
		ChatID:           d.Task.ChatID,
		ReplyToMessageID: d.Task.AnchorMessageID,
		ThreadID:         d.Task.ThreadID,
		Text:             text,
		Approval:         approval,
	})
	switch res.Status {
	case channel.DeliveryConfirmed:
		_ = e.store.RecordOutboundEcho(d.Task.ChannelID, res.MessageID)
		_ = e.store.FinishDraftSend(draftID, "SENT", res.MessageID, "", res.SentAtMs)
	case channel.DeliveryUnknown:
		_ = e.store.FinishDraftSend(draftID, "SEND_UNKNOWN", "", res.ErrReason, 0)
	default:
		_ = e.store.FinishDraftSend(draftID, "SEND_FAILED", "", res.ErrReason, 0)
	}

	updated, err := e.store.GetDraft(draftID)
	if err == nil {
		e.emit("draft_upserted", updated)
	}
	return updated, err
}

func (e *Engine) MarkDraftCopied(draftID, text string) (*model.Draft, error) {
	d, err := e.store.GetDraft(draftID)
	if err != nil {
		return nil, err
	}
	hits := e.scanner.Scan(d.SanitizeProfile, text)
	if err := e.store.MarkDraftCopied(draftID, text, hits); err != nil {
		return nil, err
	}
	updated, err := e.store.GetDraft(draftID)
	if err == nil {
		e.emit("draft_upserted", updated)
	}
	return updated, err
}

func (e *Engine) DismissDraft(draftID, reason string, stopTracking bool) (*model.Draft, error) {
	if err := e.store.DismissDraft(draftID, reason, stopTracking); err != nil {
		return nil, err
	}
	updated, err := e.store.GetDraft(draftID)
	if err == nil {
		e.emit("draft_upserted", updated)
	}
	return updated, err
}

func (e *Engine) ResolveUnknownDraft(draftID string, markSent bool) (*model.Draft, error) {
	if err := e.store.ResolveUnknownDraft(draftID, markSent); err != nil {
		return nil, err
	}
	updated, err := e.store.GetDraft(draftID)
	if err == nil {
		e.emit("draft_upserted", updated)
	}
	return updated, err
}

func (e *Engine) PromoteIgnoredTask(ctx context.Context, taskID, intent string) (*model.Task, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
	if !ok {
		return nil, errors.New("route not found for task")
	}
	dispatch, ok := route.FindDispatch(intent)
	if !ok {
		return nil, fmt.Errorf("intent %q is not configured on route %q", intent, route.Name)
	}
	t.Intent = intent
	t.IntentConfidence = 1.0
	t.ExecutorID = dispatch.Executor
	t.TargetAgent = dispatch.TargetAgent
	t.DispatchMode = dispatch.Mode
	ro := e.cfg.EffectiveReportOutput(route, dispatch)
	t.ReportMode = ro.Mode
	t.ReportSinkID = ro.Sink
	t.State = "DISPATCHING"
	if err := e.store.SaveTask(t); err != nil {
		return nil, err
	}
	e.emit("task_upserted", t)
	e.enqueue(t.ID)
	return t, nil
}

func (e *Engine) RecreateIssue(ctx context.Context, taskID string) (*model.Task, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
	if !ok {
		return nil, errors.New("route not found")
	}
	_ = e.store.SupersedePendingDrafts(t.ID)
	t.ExternalTaskID = ""
	t.ExternalTaskURL = ""
	t.State = "DISPATCHING"
	_ = e.store.SaveTask(t)
	go e.dispatchAndRun(context.Background(), t, route, true)
	return t, nil
}

func (e *Engine) StopTracking(taskID string) (*model.Task, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	t.State = "CLOSED"
	t.NextPollAtMs = 0
	if err := e.store.SaveTask(t); err != nil {
		return nil, err
	}
	e.emit("task_upserted", t)
	return t, nil
}

// PublishTaskReport publishes or updates the standardized InvestigationReport via a selected ReportSink.
func (e *Engine) PublishTaskReport(ctx context.Context, taskID, sinkID, targetFolder string) (sink.PublishResult, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return sink.PublishResult{}, err
	}
	route, _ := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
	sanitizeProfile := e.cfg.Defaults.SanitizeProfile
	if route != nil && route.SanitizeProfile != "" {
		sanitizeProfile = route.SanitizeProfile
	}
	if sinkID == "" {
		sinkID = t.ReportSinkID
	}
	if sinkID == "" {
		return sink.PublishResult{}, errors.New("no report_sink specified or configured")
	}
	if err := e.publishReportLocked(ctx, t, sinkID, targetFolder, sanitizeProfile); err != nil {
		return sink.PublishResult{}, err
	}
	_ = e.store.SaveTask(t)
	e.emit("task_upserted", t)
	return sink.PublishResult{DocID: t.ReportDocID, URL: t.ReportURL, Title: t.Summary}, nil
}

func (e *Engine) publishReportLocked(ctx context.Context, t *model.Task, sinkID, targetFolder, sanitizeProfile string) error {
	sk, ok := e.sinks[sinkID]
	if !ok {
		err := fmt.Errorf("report_sink %q not registered", sinkID)
		t.ReportSinkError = err.Error()
		return err
	}
	rep := report.Build(t, sanitizeProfile, e.scanner)
	existingDoc := ""
	if t.ReportSinkID == sinkID {
		existingDoc = t.ReportDocID
	}
	res, err := sk.Publish(ctx, sink.PublishRequest{
		ExistingDocID: existingDoc,
		TargetFolder:  targetFolder,
		Report:        rep,
	})
	if err != nil {
		t.ReportSinkError = err.Error()
		return err
	}
	t.ReportSinkID = sinkID
	t.ReportDocID = res.DocID
	t.ReportURL = res.URL
	t.ReportSinkError = ""
	return nil
}

// --- Helpers ---

func (e *Engine) collectDedupCandidates(ctx context.Context, t *model.Task, execPlugin executor.Plugin) []model.CandidateTask {
	seen := make(map[string]bool)
	var out []model.CandidateTask

	if localTasks, err := e.store.ListRecentChatTasksWithExternal(t.ChannelID, t.ChatID, 24); err == nil {
		for _, lt := range localTasks {
			if lt.ID == t.ID || lt.ExternalTaskID == "" || seen[lt.ExternalTaskID] {
				continue
			}
			st := "running"
			if lt.State == "RESOLVED" || lt.State == "CLOSED" || lt.State == "FAILED" {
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
