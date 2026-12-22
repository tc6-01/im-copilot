package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"im-copilot/internal/channel"
	"im-copilot/internal/model"
	"im-copilot/internal/report"
	"im-copilot/internal/sink"
)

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
		d.CurrentText = text
		e.onAdmissionReminderDelivered(d, res.MessageID, "send")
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
	d.CurrentText = text
	e.onAdmissionReminderDelivered(d, "", "copied")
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
	t.State = model.StateDispatching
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
	t.State = model.StateDispatching
	_ = e.store.SaveTask(t)
	go e.dispatchAndRun(context.Background(), t, route, true)
	return t, nil
}

func (e *Engine) StopTracking(taskID string) (*model.Task, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	t.State = model.StateClosed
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
