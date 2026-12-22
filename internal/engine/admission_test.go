package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"im-copilot/internal/channel"
	"im-copilot/internal/config"
	"im-copilot/internal/engine"
	"im-copilot/internal/executor"
	"im-copilot/internal/llm"
	"im-copilot/internal/model"
	"im-copilot/internal/notify"
	"im-copilot/internal/sanitize"
	"im-copilot/internal/server"
	"im-copilot/internal/sink"
	"im-copilot/internal/store"
)

// admissionLLM extends fakeLLM with a scripted CheckAdmission.
type admissionLLM struct {
	fakeLLM
	mu     sync.Mutex
	inputs []llm.AdmissionInput
	fn     func(in llm.AdmissionInput) llm.AdmissionResult
}

func (a *admissionLLM) CheckAdmission(_ context.Context, in llm.AdmissionInput) (llm.AdmissionResult, error) {
	a.mu.Lock()
	a.inputs = append(a.inputs, in)
	a.mu.Unlock()
	return a.fn(in), nil
}

// keywordVerdict marks an item satisfied when any of its keywords appears in question+supplements.
func keywordVerdict(in llm.AdmissionInput, kw map[string]string, unrelatedIf string) llm.AdmissionResult {
	corpus := in.Question
	var unrelated []string
	for _, s := range in.Supplements {
		if unrelatedIf != "" && strings.Contains(s.Text, unrelatedIf) {
			unrelated = append(unrelated, s.ID)
			continue
		}
		corpus += "\n" + s.Text
	}
	res := llm.AdmissionResult{Confidence: 0.9, UnrelatedSupplementIDs: unrelated, Passed: true}
	for _, it := range in.Items {
		st, ev := "missing", ""
		if k, ok := kw[it.Key]; ok && strings.Contains(corpus, k) {
			st, ev = "satisfied", k
		}
		if pre, ok := in.PreSatisfied[it.Key]; ok {
			st, ev = "satisfied", pre
		}
		if st != "satisfied" && it.Required {
			res.Passed = false
		}
		res.Items = append(res.Items, llm.AdmissionItemVerdict{Key: it.Key, Status: st, Evidence: ev})
	}
	if !res.Passed {
		res.Question = "麻烦补充一下缺失的信息～"
	}
	return res
}

func admissionConfig(t *testing.T, maxRounds int) *config.Config {
	t.Helper()
	raw := `
version: "1.2"
defaults:
  debounce_window_sec: 1
  debounce_max_wait_sec: 2
  slow_poll_interval_sec: 1
channels:
  dingtalk_main:
    adapter: "dingtalk-dws"
    enabled: true
    config: { app_secret: "sekret-value-should-not-leak" }
executors:
  multica_internal:
    adapter: "multica-mcp"
sanitize_profiles:
  strict:
    warn: [private_ip, secret]
admission_rules:
  incident:
    description: "故障排查最小信息"
    max_rounds: ` + itoa(maxRounds) + `
    items:
      - { key: version, label: "版本/环境", patterns: ['(?i)\bv\d+\.\d+'] }
      - { key: repro, label: "复现步骤", examples: ["打开文件 → 点导出"] }
      - { key: evidence, label: "报错截图或日志", satisfied_by_attachment: true }
routes:
  - name: "support"
    match:
      chats:
        - { channel: "dingtalk_main", chat_id: "cid_1" }
    sanitize_profile: "strict"
    admission_rule: "incident"
    intent_dispatch:
      - intent: "incident_debug"
        executor: "multica_internal"
        target_agent: "oncall-investigator"
        mode: "slow"
`
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

type admissionHarness struct {
	st  *store.Store
	eng *engine.Engine
	srv *server.Server
	ch  *fakeChannel
	ex  *fakeExecutor
	llm llm.Client
}

func newAdmissionHarness(t *testing.T, maxRounds int, lc llm.Client) *admissionHarness {
	t.Helper()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := admissionConfig(t, maxRounds)
	ch := &fakeChannel{id: "dingtalk_main"}
	ex := &fakeExecutor{status: executor.TaskStatus{State: executor.StateRunning}}
	scanner := sanitize.New(cfg.SanitizeProfiles)
	eng := engine.New(cfg, st,
		map[string]channel.Adapter{"dingtalk_main": ch},
		map[string]executor.Plugin{"multica_internal": ex},
		map[string]sink.ReportSink{}, lc, scanner, notify.New(false), dataDir, nil)
	srv, err := server.New("127.0.0.1:18890", eng, st, scanner)
	if err != nil {
		t.Fatal(err)
	}
	return &admissionHarness{st: st, eng: eng, srv: srv, ch: ch, ex: ex, llm: lc}
}

func (h *admissionHarness) call(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.ContentLength = int64(buf.Len())
	rr := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(rr, req)
	return rr
}

func (h *admissionHarness) firstTask(t *testing.T, text string) *model.Task {
	t.Helper()
	ctx := context.Background()
	h.eng.HandleEvent(ctx, model.IMEvent{
		ChannelID: "dingtalk_main", ChatID: "cid_1", MessageID: "msg_q1",
		Sender: model.Sender{UserID: "u_asker", Name: "张三"}, TriggerText: text, ReceivedAt: time.Now().UnixMilli(),
	})
	tasks, _ := h.st.ClaimReadyAggregatingTasks(time.Now().UnixMilli() + 60_000)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	h.eng.ProcessTask(ctx, tasks[0].ID)
	tk, _ := h.st.GetTask(tasks[0].ID)
	return tk
}

func pendingDraftsOfKind(st *store.Store, taskID, kind string) []*model.Draft {
	all, _ := st.ListDraftsByTask(taskID)
	var out []*model.Draft
	for _, d := range all {
		if d.Kind == kind && d.State == "PENDING_REVIEW" {
			out = append(out, d)
		}
	}
	return out
}

// Full loop: missing info → reminder sent → quote-reply supplement (mention) → still missing →
// non-mention supplement picked up by poller → passes → dispatched with merged context.
func TestAdmissionGateFullLoop(t *testing.T) {
	lc := &admissionLLM{fakeLLM: fakeLLM{triageRes: llm.TriageResult{Intent: "incident_debug", Confidence: 0.95, Summary: "上传报507", Keywords: []string{"507"}}}}
	lc.fn = func(in llm.AdmissionInput) llm.AdmissionResult {
		return keywordVerdict(in, map[string]string{"repro": "复现", "evidence": "日志"}, "")
	}
	h := newAdmissionHarness(t, 2, lc)
	ctx := context.Background()

	tk := h.firstTask(t, "@我 企业空间上传报 507")
	if tk.State != model.StateAwaitingInfo || tk.AdmissionStatus != model.AdmissionMissing || tk.AdmissionAsks != 1 {
		t.Fatalf("expected AWAITING_INFO/missing/asks=1, got %s/%s/%d", tk.State, tk.AdmissionStatus, tk.AdmissionAsks)
	}
	if h.ex.createCount != 0 {
		t.Fatal("executor must not be called before admission passes")
	}
	if got := strings.Join(tk.AdmissionLast.Missing, ","); got != "version,repro,evidence" {
		t.Fatalf("missing = %s", got)
	}
	reminders := pendingDraftsOfKind(h.st, tk.ID, "admission")
	if len(reminders) != 1 {
		t.Fatalf("expected 1 pending admission reminder draft, got %d", len(reminders))
	}

	// Operator confirms and sends the reminder to the group.
	rr := h.call(t, http.MethodPost, "/api/drafts/"+reminders[0].ID+"/send", map[string]any{"text": reminders[0].CurrentText})
	if rr.Code != http.StatusOK {
		t.Fatalf("send reminder: %d %s", rr.Code, rr.Body.String())
	}
	tk, _ = h.st.GetTask(tk.ID)
	if tk.ReminderMessageID != "sent_msg_1" || tk.State != model.StateAwaitingInfo {
		t.Fatalf("reminder message not recorded / task left gate: %+v", tk)
	}

	// A colleague quote-replies to the reminder with @mention: version + repro, still no logs.
	h.eng.HandleEvent(ctx, model.IMEvent{
		ChannelID: "dingtalk_main", ChatID: "cid_1", MessageID: "msg_s1", QuotedMessageID: "sent_msg_1",
		Sender: model.Sender{UserID: "u_colleague", Name: "李四"}, TriggerText: "@我 版本 v1.8，复现：空间里上传 20MB 文件", ReceivedAt: time.Now().UnixMilli(),
	})
	tk, _ = h.st.GetTask(tk.ID)
	if tk.State != model.StateAdmissionChecking {
		t.Fatalf("quote-reply should claim the awaiting task for re-check, got %s", tk.State)
	}
	if n, _ := h.st.ListTasks(store.TaskFilter{}); len(n) != 1 {
		t.Fatalf("supplement must not open a new task, got %d tasks", len(n))
	}
	h.eng.ProcessTask(ctx, tk.ID)
	tk, _ = h.st.GetTask(tk.ID)
	if tk.State != model.StateAwaitingInfo || tk.AdmissionAsks != 2 || strings.Join(tk.AdmissionLast.Missing, ",") != "evidence" {
		t.Fatalf("round 2 should only miss evidence, got state=%s asks=%d last=%+v", tk.State, tk.AdmissionAsks, tk.AdmissionLast)
	}
	if lc.inputs[len(lc.inputs)-1].Round != 2 || len(lc.inputs[len(lc.inputs)-1].PreviousMissing) != 3 {
		t.Fatalf("round-2 LLM input should carry round and previous missing: %+v", lc.inputs[len(lc.inputs)-1])
	}
	if len(pendingDraftsOfKind(h.st, tk.ID, "admission")) != 1 {
		t.Fatal("expected a fresh round-2 reminder draft")
	}

	// The asker posts the log without @mention; the poller picks it up.
	h.ch.mu.Lock()
	h.ch.fetchFn = func(p channel.FetchContextParams) []model.ContextMessage {
		if p.FollowSenderID != "u_asker" {
			t.Errorf("poller must follow the asker only, got %q", p.FollowSenderID)
		}
		return []model.ContextMessage{
			{MessageID: "msg_other", Sender: model.Sender{UserID: "u_x", Name: "路人"}, Text: "日志我也有", CreatedAt: time.Now().UnixMilli() + 5, IsFollow: true},
			{MessageID: "msg_s2", Sender: model.Sender{UserID: "u_asker", Name: "张三"}, Text: "日志：ERR_QUOTA exceeded", CreatedAt: time.Now().UnixMilli() + 5, IsFollow: true},
		}
	}
	h.ch.mu.Unlock()
	tk.NextPollAtMs = time.Now().UnixMilli() - 1
	_ = h.st.SaveTask(tk)
	h.eng.PollAwaitingSupplements(ctx)
	h.eng.PollAwaitingSupplements(ctx) // idempotent: same message must not be added twice
	tk, _ = h.st.GetTask(tk.ID)
	if tk.State != model.StateAdmissionChecking {
		t.Fatalf("poller should claim task for re-check, got %s", tk.State)
	}
	h.eng.ProcessTask(ctx, tk.ID)

	tk, _ = h.st.GetTask(tk.ID)
	if tk.State != model.StateTracking || tk.AdmissionStatus != model.AdmissionPassed || h.ex.createCount != 1 {
		t.Fatalf("expected dispatched (TRACKING/passed/1 create), got %s/%s/%d", tk.State, tk.AdmissionStatus, h.ex.createCount)
	}
	desc := h.ex.lastCreate.Description
	for _, want := range []string{"### 准入校验", "复现：空间里上传 20MB 文件", "ERR_QUOTA", "✅ 报错截图或日志"} {
		if !strings.Contains(desc, want) {
			t.Fatalf("dispatched description missing %q:\n%s", want, desc)
		}
	}
	if strings.Contains(desc, "日志我也有") {
		t.Fatal("messages from other senders must not be merged by the poller")
	}
	if len(pendingDraftsOfKind(h.st, tk.ID, "admission")) != 0 {
		t.Fatal("stale reminder draft must be superseded after release")
	}
	// Earlier admission reminders are questions, not replies: the slow task still gets its interim draft.
	if len(pendingDraftsOfKind(h.st, tk.ID, "interim")) != 1 {
		t.Fatal("slow task released from the admission gate must still produce an interim draft")
	}

	events, _ := h.st.ListAdmissionEvents(tk.ID)
	var kinds []string
	supplements := 0
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		if e.Kind == "supplement" {
			supplements++
			if e.Status != "merged" {
				t.Fatalf("supplement %s should be merged, got %s", e.MessageID, e.Status)
			}
		}
	}
	if supplements != 2 || kinds[len(kinds)-1] != "released" {
		t.Fatalf("unexpected timeline: %v", kinds)
	}

	// Task detail API exposes the checklist and timeline.
	rr = h.call(t, http.MethodGet, "/api/tasks/"+tk.ID, nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"admission_events"`) || !strings.Contains(rr.Body.String(), `"reminder_sent"`) {
		t.Fatalf("task detail: %d %s", rr.Code, rr.Body.String())
	}
}

// Anti-mismatch + human fallback: an unrelated @mention from the asker is detached into a new task,
// max_rounds exhaustion hands off to a human, and "bypass" dispatches with what we have.
func TestAdmissionUnrelatedDetachHandoffAndBypass(t *testing.T) {
	lc := &admissionLLM{fakeLLM: fakeLLM{triageRes: llm.TriageResult{Intent: "incident_debug", Confidence: 0.95, Summary: "导出失败"}}}
	lc.fn = func(in llm.AdmissionInput) llm.AdmissionResult {
		return keywordVerdict(in, map[string]string{"repro": "复现", "evidence": "日志"}, "打印机")
	}
	h := newAdmissionHarness(t, 1, lc)
	ctx := context.Background()

	tk := h.firstTask(t, "@我 v1.8 导出 PDF 失败")
	if tk.State != model.StateAwaitingInfo {
		t.Fatalf("expected AWAITING_INFO, got %s", tk.State)
	}
	if it := tk.AdmissionLast.Items[0]; it.Status != model.ItemSatisfied || it.Source != "pattern" {
		t.Fatalf("version should be satisfied by regex fast path: %+v", it)
	}

	h.eng.HandleEvent(ctx, model.IMEvent{
		ChannelID: "dingtalk_main", ChatID: "cid_1", MessageID: "msg_new_q",
		Sender: model.Sender{UserID: "u_asker", Name: "张三"}, TriggerText: "@我 另外问下打印机怎么连", ReceivedAt: time.Now().UnixMilli(),
	})
	h.eng.ProcessTask(ctx, tk.ID)
	tk, _ = h.st.GetTask(tk.ID)
	if tk.State != model.StatePendingAdmission || tk.AdmissionStatus != model.AdmissionNeedsHuman {
		t.Fatalf("max_rounds=1 exhausted should hand off, got %s/%s", tk.State, tk.AdmissionStatus)
	}
	if strings.Contains(tk.AggregatedText, "打印机") {
		t.Fatal("unrelated supplement must not be merged")
	}
	agg, _ := h.st.ListTasksByStates(model.StateAggregating)
	if len(agg) != 1 || !strings.Contains(agg[0].AggregatedText, "打印机") {
		t.Fatalf("unrelated mention should be detached into a new task, got %+v", agg)
	}

	rr := h.call(t, http.MethodGet, "/api/tasks?bucket=admission", nil)
	var list struct {
		Tasks  []map[string]any `json:"tasks"`
		Counts map[string]int   `json:"counts"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &list)
	if list.Counts["admission"] != 1 || len(list.Tasks) != 1 || list.Tasks[0]["missing_labels"] == nil {
		t.Fatalf("inbox admission bucket: %s", rr.Body.String())
	}

	rr = h.call(t, http.MethodPost, "/api/tasks/"+tk.ID+"/admission/release", map[string]any{"mode": "bypass", "reason": "客户紧急"})
	if rr.Code != http.StatusOK {
		t.Fatalf("bypass: %d %s", rr.Code, rr.Body.String())
	}
	rr = h.call(t, http.MethodPost, "/api/tasks/"+tk.ID+"/admission/release", map[string]any{"mode": "bypass"})
	if rr.Code != http.StatusConflict {
		t.Fatalf("second release must conflict, got %d", rr.Code)
	}
	h.eng.ProcessTask(ctx, tk.ID)
	tk, _ = h.st.GetTask(tk.ID)
	if tk.State != model.StateTracking || tk.AdmissionStatus != model.AdmissionBypassed || h.ex.createCount != 1 {
		t.Fatalf("bypass should dispatch, got %s/%s/%d", tk.State, tk.AdmissionStatus, h.ex.createCount)
	}
	if !strings.Contains(h.ex.lastCreate.Description, "人工跳过准入") || !strings.Contains(h.ex.lastCreate.Description, "❌ 复现步骤") {
		t.Fatalf("dispatch body should flag bypass and missing items:\n%s", h.ex.lastCreate.Description)
	}
}

// LLM without CheckAdmission (or outage) must never silently dispatch nor drop: hand off to a human,
// who can add context manually and re-check; config API must not leak adapter secrets.
func TestAdmissionDegradedManualSupplementAndConfigView(t *testing.T) {
	lc := &fakeLLM{triageRes: llm.TriageResult{Intent: "incident_debug", Confidence: 0.95, Summary: "报错"}}
	h := newAdmissionHarness(t, 2, lc)
	ctx := context.Background()

	tk := h.firstTask(t, "@我 报错了")
	if tk.State != model.StatePendingAdmission || !tk.AdmissionLast.Degraded {
		t.Fatalf("degraded check should hand off, got %s %+v", tk.State, tk.AdmissionLast)
	}
	if len(pendingDraftsOfKind(h.st, tk.ID, "admission")) != 1 {
		t.Fatal("degraded handoff should still prepare a template reminder")
	}

	// Manual supplement satisfying every item deterministically → re-check passes without the LLM.
	h.st.SaveTask(func() *model.Task { tk.Attachments = []model.Attachment{{Type: "image", Name: "err.png"}}; return tk }())
	rr := h.call(t, http.MethodPost, "/api/tasks/"+tk.ID+"/admission/supplement", map[string]any{"text": "环境 v1.8"})
	if rr.Code != http.StatusOK {
		t.Fatalf("manual supplement: %d %s", rr.Code, rr.Body.String())
	}
	h.eng.ProcessTask(ctx, tk.ID)
	tk, _ = h.st.GetTask(tk.ID)
	if tk.State != model.StatePendingAdmission { // repro still missing and LLM unavailable
		t.Fatalf("expected PENDING_ADMISSION, got %s", tk.State)
	}

	rr = h.call(t, http.MethodPost, "/api/admission/dry-run", map[string]any{"rule": "incident", "text": "v1.8"})
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"decision":"handoff"`) {
		t.Fatalf("dry-run: %d %s", rr.Code, rr.Body.String())
	}
	rr = h.call(t, http.MethodGet, "/api/config", nil)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "sekret-value") || !strings.Contains(rr.Body.String(), `"app_secret"`) {
		t.Fatalf("config view must list keys but not values: %s", rr.Body.String())
	}
	rr = h.call(t, http.MethodPost, "/api/tasks/"+tk.ID+"/close", map[string]any{"reason": "用户撤回"})
	if rr.Code != http.StatusOK {
		t.Fatalf("close: %d", rr.Code)
	}
	if len(pendingDraftsOfKind(h.st, tk.ID, "admission")) != 0 {
		t.Fatal("closing must supersede pending drafts")
	}
}

// A crash between claiming a task for re-check (ADMISSION_CHECKING) and finishing the check must
// not strand it: startup recovery re-enqueues the task and the pending supplement is evaluated.
func TestRecoverOnStartupResumesAdmissionChecking(t *testing.T) {
	lc := &admissionLLM{fakeLLM: fakeLLM{triageRes: llm.TriageResult{Intent: "incident_debug", Confidence: 0.95, Summary: "上传报507"}}}
	lc.fn = func(in llm.AdmissionInput) llm.AdmissionResult {
		return keywordVerdict(in, map[string]string{"repro": "复现", "evidence": "日志"}, "")
	}
	h := newAdmissionHarness(t, 2, lc)

	tk := h.firstTask(t, "@我 v1.8 上传一直报 507")
	if tk.State != model.StateAwaitingInfo {
		t.Fatalf("expected AWAITING_INFO, got %s", tk.State)
	}
	if n, err := h.st.AddSupplements(tk.ID, []model.AdmissionEvent{{Source: "manual", SenderName: "审视台", Text: "复现：上传 200MB 文件；日志 ERR_UPLOAD_507"}}); err != nil || n != 1 {
		t.Fatalf("add supplement: n=%d err=%v", n, err)
	}
	// Simulate the crash: the task was claimed for a re-check but never processed.
	if ok, err := h.st.TransitionState(tk.ID, []string{model.StateAwaitingInfo}, model.StateAdmissionChecking); err != nil || !ok {
		t.Fatalf("claim for re-check: ok=%v err=%v", ok, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = h.eng.Run(ctx) }()
	defer func() { cancel(); <-done }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		cur, _ := h.st.GetTask(tk.ID)
		if cur.State == model.StateTracking && cur.AdmissionStatus == model.AdmissionPassed && cur.ExternalTaskID != "" {
			if !strings.Contains(cur.AggregatedText, "ERR_UPLOAD_507") {
				t.Fatalf("supplement should be merged into the dispatched context: %q", cur.AggregatedText)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("task stranded after restart: state=%s admission=%s", cur.State, cur.AdmissionStatus)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
