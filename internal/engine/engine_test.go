package engine_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

// --- Fakes ---

type fakeChannel struct {
	id         string
	followMsgs []model.ContextMessage
	sendResult channel.SendResult
	sentTexts  []string
	fetchFn    func(p channel.FetchContextParams) []model.ContextMessage
	mu         sync.Mutex
}

func (f *fakeChannel) AdapterType() string { return "fake" }
func (f *fakeChannel) ChannelID() string   { return f.id }
func (f *fakeChannel) Capabilities() channel.Capabilities {
	return channel.Capabilities{SupportsThreadReply: true, SupportsSendAsUser: true}
}
func (f *fakeChannel) SelfUserID(_ context.Context) (string, error) { return "u_self", nil }
func (f *fakeChannel) ResolveChatName(_ context.Context, _ string) string {
	return "客服技术支持群"
}
func (f *fakeChannel) EnrichEvent(_ context.Context, _ *model.IMEvent, _ string) {}
func (f *fakeChannel) SubscribeEvents(ctx context.Context, _ chan<- model.IMEvent) error {
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeChannel) FetchContext(_ context.Context, p channel.FetchContextParams) ([]model.ContextMessage, error) {
	f.mu.Lock()
	fn := f.fetchFn
	f.mu.Unlock()
	if fn != nil {
		return fn(p), nil
	}
	return f.followMsgs, nil
}
func (f *fakeChannel) ListMentionsSince(_ context.Context, _ string, _ int64) ([]model.IMEvent, error) {
	return nil, nil
}
func (f *fakeChannel) SendMessage(_ context.Context, p channel.SendParams) channel.SendResult {
	if !p.Approval.ValidFor(p.Text) {
		return channel.SendResult{Status: channel.DeliveryRejected, ErrReason: "INVALID_APPROVAL"}
	}
	f.mu.Lock()
	f.sentTexts = append(f.sentTexts, p.Text)
	res := f.sendResult
	f.mu.Unlock()
	if res.Status == "" {
		res = channel.SendResult{Status: channel.DeliveryConfirmed, MessageID: "sent_msg_1", SentAtMs: time.Now().UnixMilli()}
	}
	return res
}
func (f *fakeChannel) Health(_ context.Context) model.HealthStatus {
	return model.HealthStatus{OK: true}
}

type fakeExecutor struct {
	mu          sync.Mutex
	createCount int
	lastCreate  executor.CreateParams
	status      executor.TaskStatus
}

func (f *fakeExecutor) AdapterType() string { return "multica-mcp" }
func (f *fakeExecutor) ExecutorID() string  { return "multica_internal" }
func (f *fakeExecutor) SearchTasks(_ context.Context, _ executor.SearchParams) ([]model.CandidateTask, error) {
	return nil, nil
}
func (f *fakeExecutor) CreateTask(_ context.Context, p executor.CreateParams) (executor.CreatedTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCount++
	f.lastCreate = p
	return executor.CreatedTask{TaskID: "SUP-128", TaskURL: "https://app.multica.internal/issues/SUP-128"}, nil
}
func (f *fakeExecutor) AppendToTask(_ context.Context, _ executor.AppendParams) error { return nil }
func (f *fakeExecutor) GetTaskStatus(_ context.Context, _ string) (executor.TaskStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status, nil
}
func (f *fakeExecutor) Health(_ context.Context) model.HealthStatus {
	return model.HealthStatus{OK: true}
}

type fakeSink struct {
	mu      sync.Mutex
	calls   int
	lastReq sink.PublishRequest
	failErr error
}

func (s *fakeSink) AdapterType() string { return "feishu-doc" }
func (s *fakeSink) SinkID() string      { return "feishu_doc" }
func (s *fakeSink) Publish(_ context.Context, req sink.PublishRequest) (sink.PublishResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.lastReq = req
	if s.failErr != nil {
		return sink.PublishResult{}, s.failErr
	}
	return sink.PublishResult{DocID: "doc_abc", URL: "https://docs.feishu.cn/docx/doc_abc", Title: req.Report.Title}, nil
}
func (s *fakeSink) Health(_ context.Context) model.HealthStatus { return model.HealthStatus{OK: true} }

type fakeLLM struct {
	triageRes llm.TriageResult
}

func (f *fakeLLM) Triage(_ context.Context, _, _ string, _ []model.ContextMessage, _ []string) (llm.TriageResult, error) {
	return f.triageRes, nil
}
func (f *fakeLLM) Dedup(_ context.Context, _, _ string, _ []model.CandidateTask) (llm.DedupResult, error) {
	return llm.DedupResult{Decision: "create"}, nil
}
func (f *fakeLLM) Rewrite(_ context.Context, kind, _, l3Summary, _, reportURL, taskURL string, _ []model.ReferenceItem, _ string) (string, error) {
	if kind == "interim" {
		return "收到，已转后台排查（工单：" + taskURL + "），有结论我同步群里。", nil
	}
	out := "排查结论：" + l3Summary
	if reportURL != "" {
		out += "\n详细排查过程见：" + reportURL
	}
	return out, nil
}
func (f *fakeLLM) Health(_ context.Context) model.HealthStatus { return model.HealthStatus{OK: true} }

func testConfig(t *testing.T, reportMode string) *config.Config {
	t.Helper()
	raw := `
version: "1.2"
defaults:
  debounce_window_sec: 1
  debounce_max_wait_sec: 2
  fast_task_timeout_sec: 2
  fast_poll_interval_sec: 1
  slow_poll_interval_sec: 1
channels:
  dingtalk_main:
    adapter: "dingtalk-dws"
    enabled: true
executors:
  multica_internal:
    adapter: "multica-mcp"
report_sinks:
  feishu_doc:
    adapter: "feishu-doc"
    enabled: true
sanitize_profiles:
  strict:
    warn: [private_ip, secret]
    allow_hosts: ["app.multica.internal"]
routes:
  - name: "support"
    match:
      chats:
        - { channel: "dingtalk_main", chat_id: "cid_1" }
    sanitize_profile: "strict"
    interim_with_task_url: true
    report_output:
      mode: "` + reportMode + `"
      sink: "feishu_doc"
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

func TestEndToEndSlowTaskSupersedeReportSinkAndApproval(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := testConfig(t, "optional")
	ch := &fakeChannel{
		id: "dingtalk_main",
		followMsgs: []model.ContextMessage{
			{MessageID: "msg_follow", Sender: model.Sender{UserID: "u_1", Name: "张三"}, Text: "补充：20MB 的文件传不上去", IsFollow: true},
		},
	}
	ex := &fakeExecutor{status: executor.TaskStatus{State: executor.StateRunning}}
	sk := &fakeSink{}
	lc := &fakeLLM{triageRes: llm.TriageResult{Intent: "incident_debug", Confidence: 0.92, Summary: "上传报507", Keywords: []string{"507"}}}
	scanner := sanitize.New(cfg.SanitizeProfiles)

	eng := engine.New(cfg, st,
		map[string]channel.Adapter{"dingtalk_main": ch},
		map[string]executor.Plugin{"multica_internal": ex},
		map[string]sink.ReportSink{"feishu_doc": sk},
		lc, scanner, notify.New(false), dataDir, nil,
	)

	ctx := context.Background()
	ev := model.IMEvent{
		ChannelID:   "dingtalk_main",
		ChatID:      "cid_1",
		MessageID:   "msg_1",
		Sender:      model.Sender{UserID: "u_1", Name: "张三"},
		TriggerText: "@我 企业空间上传报 507",
		ReceivedAt:  time.Now().UnixMilli(),
	}
	// Duplicate delivery 3 times -> must create only 1 task.
	eng.HandleEvent(ctx, ev)
	eng.HandleEvent(ctx, ev)
	eng.HandleEvent(ctx, ev)

	// Force debounce window expiry & process task.
	time.Sleep(1100 * time.Millisecond)
	tasks, _ := st.ClaimReadyAggregatingTasks(time.Now().UnixMilli() + 5000)
	if len(tasks) != 1 {
		t.Fatalf("expected 1 deduplicated task, got %d", len(tasks))
	}
	eng.ProcessTask(ctx, tasks[0].ID)

	// Verify follow-up message was merged and 1 interim draft exists while task is TRACKING.
	tk, _ := st.GetTask(tasks[0].ID)
	if tk.State != "TRACKING" {
		t.Fatalf("expected TRACKING, got %s", tk.State)
	}
	if !strings.Contains(tk.AggregatedText, "20MB") {
		t.Fatalf("expected unmentioned follow-up merged, got: %s", tk.AggregatedText)
	}
	drafts, _ := st.ListDrafts("PENDING_REVIEW")
	if len(drafts) != 1 || drafts[0].Kind != "interim" {
		t.Fatalf("expected 1 pending interim draft, got %+v", drafts)
	}
	interimID := drafts[0].ID

	// Now L3 completes with structured steps; slow tracker produces final draft and SUPERSEDES unreviewed interim.
	ex.mu.Lock()
	ex.status = executor.TaskStatus{
		State:     executor.StateCompleted,
		RootCause: "回收站占满 10.1.2.3 节点配额",
		Summary:   "空间配额已满，清空回收站即可恢复",
		Steps: []model.InvestigationStep{
			{StepNo: 1, Action: "查日志", Source: "loki", Finding: "10.1.2.3 返回 ERR_QUOTA", Status: "anomaly"},
		},
	}
	ex.mu.Unlock()
	tk.NextPollAtMs = time.Now().UnixMilli() - 1000
	_ = st.SaveTask(tk)
	eng.PollDueSlowTasks(ctx)

	// Mode is "optional": sink must NOT have been called yet (process stays in-place!).
	if sk.calls != 0 {
		t.Fatalf("expected ReportSink untouched in optional mode, got %d calls", sk.calls)
	}
	oldInterim, _ := st.GetDraft(interimID)
	if oldInterim.State != "SUPERSEDED" {
		t.Fatalf("expected unreviewed interim draft SUPERSEDED, got %s", oldInterim.State)
	}

	pending, _ := st.ListDrafts("PENDING_REVIEW")
	if len(pending) != 1 || pending[0].Kind != "final" {
		t.Fatalf("expected 1 pending final draft, got %+v", pending)
	}

	// User opts in via API to publish report to feishu_doc -> verify redacted markdown & ExistingDocID update!
	srv, err := server.New("127.0.0.1:18890", eng, st, scanner)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+tk.ID+"/publish-report", bytes.NewBufferString(`{"sink_id":"feishu_doc"}`))
	rr := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("publish-report failed: %d %s", rr.Code, rr.Body.String())
	}
	if sk.calls != 1 || strings.Contains(sk.lastReq.Report.RenderedMarkdown, "10.1.2.3") {
		t.Fatalf("expected 1 sanitized report publish, calls=%d md=%s", sk.calls, sk.lastReq.Report.RenderedMarkdown)
	}

	// Send with private IP -> 409 WarnConfirmationRequired without confirm_warn.
	finalID := pending[0].ID
	sendBody, _ := json.Marshal(map[string]any{"text": "排查到 10.1.2.3 配额满了", "confirm_warn": false})
	rr2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr2, httptest.NewRequest(http.MethodPost, "/api/drafts/"+finalID+"/send", bytes.NewReader(sendBody)))
	if rr2.Code != http.StatusConflict {
		t.Fatalf("expected 409 sanitize confirmation, got %d %s", rr2.Code, rr2.Body.String())
	}

	// Confirm send -> SENT + task CLOSED + echo recorded.
	sendBody2, _ := json.Marshal(map[string]any{"text": "配额已满，清空回收站即可，过程见 https://docs.feishu.cn/docx/doc_abc", "confirm_warn": true})
	rr3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rr3, httptest.NewRequest(http.MethodPost, "/api/drafts/"+finalID+"/send", bytes.NewReader(sendBody2)))
	if rr3.Code != http.StatusOK {
		t.Fatalf("expected 200 send, got %d %s", rr3.Code, rr3.Body.String())
	}
	sentDraft, _ := st.GetDraft(finalID)
	if sentDraft.State != "SENT" || !sentDraft.Edited {
		t.Fatalf("expected SENT and Edited=true, got %+v", sentDraft)
	}
	closedTask, _ := st.GetTask(tk.ID)
	if closedTask.State != "CLOSED" {
		t.Fatalf("expected task CLOSED after all drafts resolved, got %s", closedTask.State)
	}
	if !st.IsOutboundEcho("dingtalk_main", "sent_msg_1") {
		t.Fatal("expected sent message recorded in outbound_echoes")
	}
}

func TestAutoReportSinkFailureDoesNotBlockFinalDraft(t *testing.T) {
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	cfg := testConfig(t, "auto")
	ch := &fakeChannel{id: "dingtalk_main"}
	ex := &fakeExecutor{status: executor.TaskStatus{State: executor.StateCompleted, Summary: "已定位原因"}}
	sk := &fakeSink{failErr: errors.New("cloud drive 503")}
	lc := &fakeLLM{triageRes: llm.TriageResult{Intent: "incident_debug", Confidence: 0.95, Summary: "报错"}}
	eng := engine.New(cfg, st,
		map[string]channel.Adapter{"dingtalk_main": ch},
		map[string]executor.Plugin{"multica_internal": ex},
		map[string]sink.ReportSink{"feishu_doc": sk},
		lc, sanitize.New(cfg.SanitizeProfiles), notify.New(false), dataDir, nil,
	)

	ctx := context.Background()
	eng.HandleEvent(ctx, model.IMEvent{
		ChannelID: "dingtalk_main", ChatID: "cid_1", MessageID: "msg_a",
		Sender: model.Sender{UserID: "u_1", Name: "李四"}, TriggerText: "@我 报错", ReceivedAt: time.Now().UnixMilli(),
	})
	tasks, _ := st.ClaimReadyAggregatingTasks(time.Now().UnixMilli() + 60_000)
	eng.ProcessTask(ctx, tasks[0].ID)

	tk, _ := st.GetTask(tasks[0].ID)
	tk.NextPollAtMs = time.Now().UnixMilli() - 1000
	_ = st.SaveTask(tk)
	eng.PollDueSlowTasks(ctx)

	// Despite ReportSink error, final draft MUST arrive and report_sink_error is recorded.
	tk, _ = st.GetTask(tasks[0].ID)
	if tk.ReportSinkError == "" || tk.State != "RESOLVED" {
		t.Fatalf("expected RESOLVED with recorded sink error, got state=%s err=%q", tk.State, tk.ReportSinkError)
	}
	drafts, _ := st.ListDrafts("PENDING_REVIEW")
	if len(drafts) != 1 || drafts[0].Kind != "final" {
		t.Fatalf("expected final draft despite sink failure, got %+v", drafts)
	}
}
