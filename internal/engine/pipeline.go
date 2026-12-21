package engine

import (
	"context"
	"strings"
	"time"

	"im-copilot/internal/channel"
	"im-copilot/internal/config"
	"im-copilot/internal/executor"
	"im-copilot/internal/model"
)

func (e *Engine) ProcessTask(ctx context.Context, taskID string) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return
	}
	route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
	if !ok {
		return
	}

	if t.State == model.StateTriaging {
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
			t.State = model.StateAutoIgnored
			_ = e.store.SaveTask(t)
			e.emit("task_upserted", t)
			return
		}

		dispatch, hasDispatch := route.FindDispatch(tr.Intent)
		if !hasDispatch || tr.Confidence < e.cfg.Defaults.TriageMinConfidence {
			t.State = model.StateManual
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

		// 3. Admission gate: verify the question carries the context the executor needs.
		if e.enterAdmission(ctx, t, route, dispatch) {
			return
		}
		t.State = model.StateDispatching
		_ = e.store.SaveTask(t)
		e.emit("task_upserted", t)
	}

	if t.State == model.StateAdmissionChecking {
		e.runAdmission(ctx, t, route, "")
		return
	}

	if t.State == model.StateDispatching {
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
	t.State = model.StateRunning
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
	t.State = model.StateTracking
	t.NextPollAtMs = now + int64(e.cfg.Defaults.SlowPollIntervalSec)*1000
	if t.TrackDeadlineMs == 0 {
		t.TrackDeadlineMs = now + int64(e.cfg.Defaults.SlowTrackMaxHours)*3600*1000
	}

	if e.store.HasReplyDraft(t.ID) {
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
	t.State = model.StateResolved
	t.NextPollAtMs = 0
	d, err := e.store.SaveTaskAndCreateDraft(t, "final", text, route.SanitizeProfile, hits, e.cfg.Defaults.DraftExpireHours)
	if err == nil {
		e.emit("draft_upserted", d)
		e.notifier.Notify(t.ChatID, "结论草稿待审核 · "+chatLabel(t), t.Summary)
	}
}

func (e *Engine) failTask(ctx context.Context, t *model.Task, route *config.Route, reason string) {
	t.State = model.StateFailed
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
