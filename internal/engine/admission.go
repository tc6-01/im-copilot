package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"im-copilot/internal/admission"
	"im-copilot/internal/channel"
	"im-copilot/internal/config"
	"im-copilot/internal/llm"
	"im-copilot/internal/model"
)

// admissionStates are the states in which a task is held by the admission gate.
var admissionStates = []string{model.StateAwaitingInfo, model.StatePendingAdmission}

// enterAdmission is called from triage once a dispatch target is known. It returns false when
// no admission rule applies and the caller should dispatch directly.
func (e *Engine) enterAdmission(ctx context.Context, t *model.Task, route *config.Route, dispatch *config.IntentDispatch) bool {
	name, rule := e.cfg.EffectiveAdmission(route, dispatch)
	if rule == nil {
		return false
	}
	t.AdmissionRule = name
	t.AdmissionStatus = model.AdmissionChecking
	t.State = model.StateAdmissionChecking
	_ = e.store.SaveTask(t)
	e.emit("task_upserted", t)
	e.runAdmission(ctx, t, route, "initial")
	return true
}

// runAdmission performs one AI admission round for a task in ADMISSION_CHECKING and applies the decision.
func (e *Engine) runAdmission(ctx context.Context, t *model.Task, route *config.Route, trigger string) {
	rule, ok := e.cfg.AdmissionRuleByName(t.AdmissionRule)
	if !ok {
		// Rule removed from config after the task entered the gate: do not strand the task.
		e.logger.Warn("admission rule no longer configured, releasing task", "task_id", t.ID, "rule", t.AdmissionRule)
		e.release(ctx, t, model.StateAdmissionChecking, model.AdmissionPassed, "system", "准入规则已从配置中移除，自动放行")
		return
	}

	pending, _ := e.store.ListPendingSupplements(t.ID)
	if trigger == "" {
		trigger = "recheck"
		for _, p := range pending {
			if p.Source == "manual" {
				trigger = "manual_supplement"
			} else if trigger != "manual_supplement" {
				trigger = "supplement"
			}
		}
	}
	if t.AdmissionRound > 0 {
		// New information arrived: an unsent reminder listing old gaps is now stale.
		if n, _ := e.store.SupersedePendingDraftsOfKind(t.ID, "admission"); n > 0 {
			e.emit("draft_upserted", map[string]any{"task_id": t.ID, "superseded": n})
		}
	}
	round := t.AdmissionRound + 1

	corpus := t.AggregatedText
	for _, m := range t.Context {
		if m.IsFollow {
			corpus += "\n" + m.Text
		}
	}
	sups := make([]llm.AdmissionSupplement, 0, len(pending))
	for _, p := range pending {
		corpus += "\n" + p.Text
		sups = append(sups, llm.AdmissionSupplement{ID: p.ID, Sender: fallbackStr(p.SenderName, p.SenderID), Text: p.Text, Source: p.Source})
	}
	pre := admission.Precheck(rule, corpus, t.Attachments)

	var res *llm.AdmissionResult
	var llmErr error
	if !admission.AllRequiredSatisfied(rule, pre) {
		checker, ok := e.llm.(llm.AdmissionChecker)
		if !ok {
			llmErr = errors.New("llm client does not implement CheckAdmission")
		} else {
			var prevMissing []string
			if t.AdmissionLast != nil {
				prevMissing = t.AdmissionLast.Missing
			}
			r, err := checker.CheckAdmission(ctx, llm.AdmissionInput{
				RuleName: t.AdmissionRule, RuleDescription: rule.Description, Items: admission.Specs(rule),
				ChatName: t.ChatName, Intent: t.Intent, Summary: t.Summary, AskerName: fallbackStr(t.SenderName, t.SenderID),
				Question: t.AggregatedText, Context: t.Context, Supplements: sups, Attachments: t.Attachments,
				PreSatisfied: pre, Round: round, PreviousMissing: prevMissing,
			})
			if err != nil {
				llmErr = err
				e.logger.Warn("admission llm check degraded", "task_id", t.ID, "err", err)
			} else {
				res = &r
			}
		}
	}
	chk := admission.Finalize(t.AdmissionRule, rule, pre, res, llmErr, round, trigger, t.SenderName)

	// Merge related supplements into the task context; isolate unrelated ones (anti-mismatch).
	unrelated := map[string]bool{}
	for _, id := range chk.UnrelatedSupplementIDs {
		unrelated[id] = true
	}
	var mergedIDs, ignoredIDs []string
	var detach []*model.AdmissionEvent
	for _, p := range pending {
		if unrelated[p.ID] {
			ignoredIDs = append(ignoredIDs, p.ID)
			if p.Source == "mention" && p.RawEvent != nil {
				detach = append(detach, p)
			}
			continue
		}
		mergedIDs = append(mergedIDs, p.ID)
		who := fallbackStr(p.SenderName, p.SenderID)
		t.AggregatedText = strings.TrimSpace(t.AggregatedText + fmt.Sprintf("\n【补充 · %s】%s", who, p.Text))
	}

	chk.Decision = admission.Decide(rule, chk, t.AdmissionAsks)
	t.AdmissionRound = round
	t.AdmissionLast = &chk
	_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "check", Source: "system", Check: &chk})
	_ = e.store.MarkSupplements(mergedIDs, "merged")
	_ = e.store.MarkSupplements(ignoredIDs, "ignored")
	for _, p := range detach {
		if nt, err := e.store.DetachSupplementAsNewTask(p.ID, t.RouteName, e.debounceWindowMs(), e.debounceMaxWaitMs()); err == nil {
			e.emit("task_upserted", nt)
		}
	}

	now := time.Now().UnixMilli()
	switch chk.Decision {
	case admission.DecisionDispatch:
		e.release(ctx, t, model.StateAdmissionChecking, model.AdmissionPassed, "system", "AI 准入校验通过，自动派单")
		return
	case admission.DecisionConfirm:
		t.State = model.StatePendingAdmission
		t.AdmissionStatus = model.AdmissionPassed
		if chk.Confidence < rule.MinConfidence {
			t.AdmissionStatus = model.AdmissionNeedsHuman
		}
		t.NextPollAtMs = 0
		if ok, _ := e.store.SaveTaskIfState(t, model.StateAdmissionChecking); ok {
			e.emit("task_upserted", t)
			e.notifier.Notify(t.ChatID, "准入通过待放行 · "+chatLabel(t), t.Summary)
		}
	case admission.DecisionAsk:
		t.State = model.StateAwaitingInfo
		t.AdmissionStatus = model.AdmissionMissing
		t.AdmissionAsks++
		if t.AwaitingCursorMs == 0 {
			// Follow-ups up to the debounce expiry were already merged during triage.
			t.AwaitingCursorMs = min(t.DebounceExpireMs, now)
		}
		t.NextPollAtMs = now + int64(rule.PollIntervalSec)*1000
		if t.AdmissionDeadlineMs == 0 {
			t.AdmissionDeadlineMs = now + int64(rule.TimeoutMin)*60*1000
		}
		if ok, _ := e.store.SaveTaskIfState(t, model.StateAdmissionChecking); !ok {
			return
		}
		d := e.createReminderDraft(t, route, chk.Question)
		if d != nil && rule.AskMode == "auto" {
			if _, err := e.SendDraft(ctx, d.ID, d.CurrentText, false); err != nil {
				// Sanitize warnings or channel errors: keep the draft for human confirmation.
				e.logger.Info("auto admission reminder kept for review", "task_id", t.ID, "err", err)
				e.notifier.Notify(t.ChatID, "缺项提醒待确认 · "+chatLabel(t), chk.Question)
			}
		} else if d != nil {
			e.notifier.Notify(t.ChatID, "缺项提醒待确认 · "+chatLabel(t), chk.Question)
		}
		e.emit("task_upserted", t)
	case admission.DecisionHandoff:
		t.State = model.StatePendingAdmission
		t.AdmissionStatus = model.AdmissionNeedsHuman
		t.NextPollAtMs = 0
		if ok, _ := e.store.SaveTaskIfState(t, model.StateAdmissionChecking); !ok {
			return
		}
		reason := fmt.Sprintf("已追问 %d 轮仍缺：%s", t.AdmissionAsks, strings.Join(labelsOf(chk), "、"))
		if chk.Degraded {
			reason = chk.Reason
			e.createReminderDraft(t, route, chk.Question)
		}
		_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "handoff", Source: "system", Text: reason})
		e.emit("task_upserted", t)
		e.notifier.Notify(t.ChatID, "准入需人工处理 · "+chatLabel(t), reason)
	}
	e.emit("admission_updated", map[string]any{"task_id": t.ID})
	e.requeueIfNewSupplements(t.ID)
}

func (e *Engine) createReminderDraft(t *model.Task, route *config.Route, question string) *model.Draft {
	if strings.TrimSpace(question) == "" {
		return nil
	}
	hits := e.scanner.Scan(route.SanitizeProfile, question)
	d, err := e.store.SaveTaskAndCreateDraft(t, "admission", question, route.SanitizeProfile, hits, e.cfg.Defaults.DraftExpireHours)
	if err != nil {
		e.logger.Warn("create admission draft failed", "task_id", t.ID, "err", err)
		return nil
	}
	_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "reminder_drafted", Source: "system", Text: question})
	e.emit("draft_upserted", d)
	return d
}

// requeueIfNewSupplements handles supplements that arrived while a check was in flight.
func (e *Engine) requeueIfNewSupplements(taskID string) {
	pending, _ := e.store.ListPendingSupplements(taskID)
	if len(pending) == 0 {
		return
	}
	if ok, _ := e.store.TransitionState(taskID, admissionStates, model.StateAdmissionChecking); ok {
		e.enqueue(taskID)
	}
}

// release moves a gated task to DISPATCHING (compare-and-set on fromState) and runs dispatch.
func (e *Engine) release(ctx context.Context, t *model.Task, fromState, status, actor, note string) bool {
	route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
	if !ok {
		return false
	}
	e.foldPendingSupplements(t)
	t.State = model.StateDispatching
	t.AdmissionStatus = status
	t.NextPollAtMs = 0
	saved, err := e.store.SaveTaskIfState(t, fromState)
	if err != nil || !saved {
		return false
	}
	if n, _ := e.store.SupersedePendingDraftsOfKind(t.ID, "admission"); n > 0 {
		e.emit("draft_upserted", map[string]any{"task_id": t.ID, "superseded": n})
	}
	_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "released", Source: actor, Text: note})
	e.emit("task_upserted", t)
	e.emit("admission_updated", map[string]any{"task_id": t.ID})
	e.dispatchAndRun(ctx, t, route, false)
	return true
}

// PollAwaitingSupplements pulls non-mention follow-up messages from the asker and handles timeouts.
func (e *Engine) PollAwaitingSupplements(ctx context.Context) {
	now := time.Now().UnixMilli()
	tasks, err := e.store.ListAwaitingDue(now)
	if err != nil {
		return
	}
	for _, t := range tasks {
		route, ok := e.cfg.MatchRoute(t.ChannelID, t.ChatID)
		if !ok {
			continue
		}
		rule, ok := e.cfg.AdmissionRuleByName(t.AdmissionRule)
		if !ok {
			rule = &config.AdmissionRule{PollIntervalSec: 30, OnTimeout: "manual"}
		}
		if t.AdmissionDeadlineMs > 0 && now >= t.AdmissionDeadlineMs {
			e.handleAdmissionTimeout(ctx, t, route, rule)
			continue
		}
		e.pollSupplementsOnce(ctx, t, rule, now)
	}
}

func (e *Engine) pollSupplementsOnce(ctx context.Context, t *model.Task, rule *config.AdmissionRule, now int64) {
	cursor := t.AwaitingCursorMs
	if cursor <= 0 {
		cursor = t.DebounceExpireMs
	}
	inserted := 0
	if ch, ok := e.channels[t.ChannelID]; ok && now > cursor {
		msgs, err := ch.FetchContext(ctx, channel.FetchContextParams{
			ChatID: t.ChatID, ThreadID: t.ThreadID, AnchorMessageID: t.AnchorMessageID,
			AnchorTimeMs: cursor, BeforeLimit: 1, AfterUntilMs: now, FollowSenderID: t.SenderID,
		})
		if err != nil {
			e.logger.Warn("poll admission supplements failed", "task_id", t.ID, "err", err)
		} else {
			e.selfMu.RLock()
			selfID := e.selfIDs[t.ChannelID]
			e.selfMu.RUnlock()
			var sups []model.AdmissionEvent
			for _, m := range msgs {
				if !m.IsFollow || strings.TrimSpace(m.Text) == "" || m.MessageID == t.AnchorMessageID {
					continue
				}
				if m.CreatedAt > 0 && m.CreatedAt <= cursor {
					continue
				}
				if (selfID != "" && m.Sender.UserID == selfID) || e.store.IsOutboundEcho(t.ChannelID, m.MessageID) {
					continue
				}
				if m.Sender.UserID != "" && m.Sender.UserID != t.SenderID {
					continue
				}
				sups = append(sups, model.AdmissionEvent{
					Source: "poll", MessageID: m.MessageID, SenderID: m.Sender.UserID,
					SenderName: fallbackStr(m.Sender.Name, t.SenderName), Text: m.Text, CreatedAtMs: m.CreatedAt,
				})
			}
			inserted, _ = e.store.AddSupplements(t.ID, sups)
		}
	}
	t.AwaitingCursorMs = now
	t.NextPollAtMs = now + int64(rule.PollIntervalSec)*1000
	if inserted > 0 {
		t.State = model.StateAdmissionChecking
		t.AdmissionStatus = model.AdmissionChecking
	}
	if ok, _ := e.store.SaveTaskIfState(t, model.StateAwaitingInfo); ok && inserted > 0 {
		e.emit("task_upserted", t)
		e.enqueue(t.ID)
	}
}

func (e *Engine) handleAdmissionTimeout(ctx context.Context, t *model.Task, route *config.Route, rule *config.AdmissionRule) {
	note := fmt.Sprintf("等待补充超时（%d 分钟）", rule.TimeoutMin)
	switch rule.OnTimeout {
	case "dispatch":
		if e.release(ctx, t, model.StateAwaitingInfo, model.AdmissionTimeout, "system", note+"，按配置带缺项派单") {
			return
		}
	case "close":
		t.State = model.StateClosed
		t.AdmissionStatus = model.AdmissionTimeout
		t.NextPollAtMs = 0
		if ok, _ := e.store.SaveTaskIfState(t, model.StateAwaitingInfo); ok {
			_, _ = e.store.SupersedePendingDraftsOfKind(t.ID, "admission")
			_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "timeout", Source: "system", Text: note + "，按配置关闭"})
			e.emit("task_upserted", t)
		}
	default:
		t.State = model.StatePendingAdmission
		t.AdmissionStatus = model.AdmissionTimeout
		t.NextPollAtMs = 0
		if ok, _ := e.store.SaveTaskIfState(t, model.StateAwaitingInfo); ok {
			_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "timeout", Source: "system", Text: note + "，转人工处理"})
			e.emit("task_upserted", t)
			e.notifier.Notify(t.ChatID, "补充超时待处理 · "+chatLabel(t), t.Summary)
		}
	}
}

// --- Human-in-the-loop admission actions ---

// ManualSupplement records context typed in by the operator and triggers a re-check.
func (e *Engine) ManualSupplement(taskID, text, operator string) (*model.Task, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("supplement text cannot be empty")
	}
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if t.State != model.StateAwaitingInfo && t.State != model.StatePendingAdmission && t.State != model.StateAdmissionChecking {
		return nil, fmt.Errorf("task in state %s is not held by the admission gate", t.State)
	}
	if _, err := e.store.AddSupplements(taskID, []model.AdmissionEvent{{
		Source: "manual", SenderName: fallbackStr(operator, "审视台人工补录"), Text: text,
	}}); err != nil {
		return nil, err
	}
	return e.Recheck(taskID)
}

// Recheck re-runs the AI admission check on the current context.
func (e *Engine) Recheck(taskID string) (*model.Task, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if t.State == model.StateAdmissionChecking {
		return t, nil // pending supplements are picked up after the in-flight check
	}
	if t.AdmissionRule == "" {
		return nil, errors.New("task has no admission rule")
	}
	ok, err := e.store.TransitionState(taskID, admissionStates, model.StateAdmissionChecking)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("task in state %s cannot be re-checked", t.State)
	}
	t.State = model.StateAdmissionChecking
	e.emit("task_upserted", t)
	e.enqueue(taskID)
	return t, nil
}

// ReleaseAdmission lets the operator dispatch a gated task: mode "approve" confirms an AI pass,
// mode "bypass" skips the gate even though items are missing.
func (e *Engine) ReleaseAdmission(ctx context.Context, taskID, mode, reason string) (*model.Task, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if t.State != model.StateAwaitingInfo && t.State != model.StatePendingAdmission {
		return nil, fmt.Errorf("task in state %s cannot be released", t.State)
	}
	status, note := model.AdmissionBypassed, "人工跳过准入，直接派单"
	if mode == "approve" {
		status, note = model.AdmissionPassed, "人工确认准入通过，放行派单"
	}
	if r := strings.TrimSpace(reason); r != "" {
		note += "：" + r
	}
	e.foldPendingSupplements(t)
	from := t.State
	// Claim synchronously (so the HTTP caller sees a consistent state); run dispatch in the background.
	t.State = model.StateDispatching
	t.AdmissionStatus = status
	t.NextPollAtMs = 0
	ok, err := e.store.SaveTaskIfState(t, from)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("task state changed concurrently, please refresh")
	}
	_, _ = e.store.SupersedePendingDraftsOfKind(t.ID, "admission")
	_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "released", Source: "human", Text: note})
	e.emit("task_upserted", t)
	e.emit("admission_updated", map[string]any{"task_id": t.ID})
	e.enqueue(t.ID)
	return t, nil
}

// CloseTask ends a task from the console (e.g. question withdrawn), superseding open drafts.
func (e *Engine) CloseTask(taskID, reason string) (*model.Task, error) {
	t, err := e.store.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	from := t.State
	if from == model.StateClosed {
		return t, nil
	}
	t.State = model.StateClosed
	t.NextPollAtMs = 0
	ok, err := e.store.SaveTaskIfState(t, from)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("task state changed concurrently, please refresh")
	}
	_ = e.store.SupersedePendingDrafts(t.ID)
	if t.AdmissionRule != "" {
		_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: t.ID, Kind: "closed", Source: "human", Text: fallbackStr(reason, "人工关闭")})
	}
	e.emit("task_upserted", t)
	return t, nil
}

// onAdmissionReminderDelivered records the reminder in the timeline and remembers its IM message id
// so that quote-replies to it are matched back to this task.
func (e *Engine) onAdmissionReminderDelivered(d *model.Draft, messageID, how string) {
	if d == nil || d.Kind != "admission" {
		return
	}
	if messageID != "" {
		_ = e.store.SetReminderMessage(d.TaskID, messageID)
	}
	_ = e.store.AppendAdmissionEvent(&model.AdmissionEvent{TaskID: d.TaskID, Kind: "reminder_sent", Source: how, MessageID: messageID, Text: d.CurrentText})
	e.emit("admission_updated", map[string]any{"task_id": d.TaskID})
}

// DryRunAdmission evaluates a rule against arbitrary text without persisting anything (rule tuning).
func (e *Engine) DryRunAdmission(ctx context.Context, ruleName, text string) (model.AdmissionCheck, string, error) {
	rule, ok := e.cfg.AdmissionRuleByName(ruleName)
	if !ok {
		return model.AdmissionCheck{}, "", fmt.Errorf("admission rule %q not found", ruleName)
	}
	pre := admission.Precheck(rule, text, nil)
	var res *llm.AdmissionResult
	var llmErr error
	if !admission.AllRequiredSatisfied(rule, pre) {
		if checker, ok := e.llm.(llm.AdmissionChecker); ok {
			r, err := checker.CheckAdmission(ctx, llm.AdmissionInput{
				RuleName: ruleName, RuleDescription: rule.Description, Items: admission.Specs(rule),
				Question: text, PreSatisfied: pre, Round: 1, AskerName: "提问人",
			})
			if err == nil {
				res = &r
			} else {
				llmErr = err
			}
		} else {
			llmErr = errors.New("llm client does not implement CheckAdmission")
		}
	}
	chk := admission.Finalize(ruleName, rule, pre, res, llmErr, 1, "dry_run", "")
	chk.Decision = admission.Decide(rule, chk, 0)
	return chk, chk.Decision, nil
}

// foldPendingSupplements merges not-yet-checked supplements into the dispatched context.
func (e *Engine) foldPendingSupplements(t *model.Task) {
	pending, _ := e.store.ListPendingSupplements(t.ID)
	if len(pending) == 0 {
		return
	}
	var ids []string
	for _, p := range pending {
		ids = append(ids, p.ID)
		t.AggregatedText = strings.TrimSpace(t.AggregatedText + fmt.Sprintf("\n【补充 · %s】%s", fallbackStr(p.SenderName, p.SenderID), p.Text))
	}
	_ = e.store.MarkSupplements(ids, "merged")
}

func labelsOf(c model.AdmissionCheck) []string {
	var out []string
	for _, it := range c.Items {
		if it.Required && it.Status != model.ItemSatisfied {
			out = append(out, it.Label)
		}
	}
	return out
}

func (e *Engine) debounceWindowMs() int64  { return int64(e.cfg.Defaults.DebounceWindowSec) * 1000 }
func (e *Engine) debounceMaxWaitMs() int64 { return int64(e.cfg.Defaults.DebounceMaxWaitSec) * 1000 }
