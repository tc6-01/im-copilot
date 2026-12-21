// Package demo runs the full engine + console against in-memory fakes (IM channel, executor, LLM,
// ReportSink) with seeded scenarios. It exists for local UI development, screenshots and
// onboarding: `im-copilot demo` needs no dws / lark-cli / multica / LLM credentials.
package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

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

const demoConfig = `
version: "1.3"
defaults:
  debounce_window_sec: 1
  debounce_max_wait_sec: 3
  fast_task_timeout_sec: 10
  fast_poll_interval_sec: 1
  slow_poll_interval_sec: 5
  sanitize_profile: "strict"
channels:
  dingtalk_main: { adapter: "dingtalk-dws", enabled: true, config: { ai_tag: "true" } }
  feishu_main: { adapter: "feishu-lark-cli", enabled: true, config: { self_open_id: "ou_demo_self" } }
executors:
  multica_internal: { adapter: "multica-cli", config: { profile: "internal", app_url: "https://multica.example.com/support" } }
report_sinks:
  feishu_doc_support: { adapter: "feishu-doc", enabled: true, config: { folder_token: "demo" } }
sanitize_profiles:
  strict:
    warn: [private_ip, secret, sql, stack_trace, internal_hostname, db_table]
    allow_hosts: ["multica.example.com", "shimo.im"]
  engineering:
    warn: [private_ip, secret]
admission_rules:
  incident_basic:
    description: "故障排查派单前的最小信息集"
    max_rounds: 2
    ask_mode: confirm
    on_pass: auto
    timeout_min: 120
    on_timeout: manual
    poll_interval_sec: 5
    items:
      - key: version
        label: "版本 / 环境"
        description: "产品版本号或部署环境（私有化客户名 / 公有云）"
        examples: ["co-1.8-delivery 私有化", "公有云 shimo.im"]
        patterns: ['(?i)\bco-\d\.\d+[\w-]*', '私有化|公有云']
      - key: repro
        label: "复现步骤"
        description: "从打开页面到出现问题的操作路径"
        examples: ["打开表格 → 文件 → 导出 PDF"]
      - key: evidence
        label: "报错截图 / 日志"
        description: "报错提示、错误码、trace_id 或截图"
        examples: ["截图，或错误码 ERR_EXPORT_TIMEOUT"]
        satisfied_by_attachment: true
        patterns: ['(?i)ERR_[A-Z_]+|trace_?id[=:]\s*\w+']
      - key: file_ref
        label: "文件 / 空间链接"
        description: "出问题的文件或空间链接，便于直接定位"
        required: false
  data_query_basic:
    description: "数据查询派单前需要明确对象与时间范围"
    max_rounds: 1
    on_pass: confirm
    items:
      - { key: target, label: "查询对象（链接 / ID）", description: "空间、文件或用户的链接或 ID", examples: ["https://shimo.im/space/xxxx"], patterns: ['https?://\S+'] }
      - { key: time_range, label: "时间范围", description: "需要统计的起止时间", examples: ["12-01 ~ 12-07"] }
routes:
  - name: "客服技术支持群"
    match:
      chats:
        - { channel: "dingtalk_main", chat_id: "cid_support" }
    sanitize_profile: "strict"
    interim_with_task_url: false
    admission_rule: "incident_basic"
    report_output: { mode: "optional", sink: "feishu_doc_support" }
    intent_dispatch:
      - { intent: "incident_debug", executor: "multica_internal", target_agent: "oncall-investigator", mode: "slow" }
      - { intent: "doc_consult", executor: "multica_internal", target_agent: "shimo-expert", mode: "fast", admission_rule: "none" }
      - { intent: "data_query", executor: "multica_internal", target_agent: "data-analyst", mode: "slow", admission_rule: "data_query_basic" }
  - name: "后端研发群"
    match:
      chats:
        - { channel: "feishu_main", chat_id: "oc_backend" }
    sanitize_profile: "engineering"
    intent_dispatch:
      - { intent: "incident_debug", executor: "multica_internal", target_agent: "oncall-investigator", mode: "slow", admission_rule: "incident_basic" }
      - { intent: "data_query", executor: "multica_internal", target_agent: "data-analyst", mode: "slow", admission_rule: "data_query_basic" }
`

var chatNames = map[string]string{"cid_support": "客服技术支持群", "oc_backend": "后端研发群"}

// ---- fake channel ----

type chatMsg struct {
	model.ContextMessage
	ChatID string
}

type fakeChannel struct {
	id   string
	mu   sync.Mutex
	msgs []chatMsg
	seq  int
}

func (f *fakeChannel) AdapterType() string { return "demo" }
func (f *fakeChannel) ChannelID() string   { return f.id }
func (f *fakeChannel) Capabilities() channel.Capabilities {
	return channel.Capabilities{SupportsThreadReply: true}
}
func (f *fakeChannel) SelfUserID(context.Context) (string, error)          { return "u_me", nil }
func (f *fakeChannel) ResolveChatName(_ context.Context, id string) string { return chatNames[id] }
func (f *fakeChannel) EnrichEvent(context.Context, *model.IMEvent, string) {}
func (f *fakeChannel) SubscribeEvents(ctx context.Context, _ chan<- model.IMEvent) error {
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeChannel) ListMentionsSince(context.Context, string, int64) ([]model.IMEvent, error) {
	return nil, nil
}
func (f *fakeChannel) Health(context.Context) model.HealthStatus { return model.HealthStatus{OK: true} }

func (f *fakeChannel) post(chatID string, s model.Sender, text string) model.ContextMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	m := model.ContextMessage{MessageID: fmt.Sprintf("%s_m%03d", f.id, f.seq), Sender: s, Text: text, CreatedAt: time.Now().UnixMilli()}
	f.msgs = append(f.msgs, chatMsg{ContextMessage: m, ChatID: chatID})
	return m
}

func (f *fakeChannel) FetchContext(_ context.Context, p channel.FetchContextParams) ([]model.ContextMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var before, after []model.ContextMessage
	for _, m := range f.msgs {
		if m.ChatID != p.ChatID || m.MessageID == p.AnchorMessageID {
			continue
		}
		if m.CreatedAt <= p.AnchorTimeMs {
			before = append(before, m.ContextMessage)
		} else if m.CreatedAt <= p.AfterUntilMs && m.Sender.UserID == p.FollowSenderID {
			fm := m.ContextMessage
			fm.IsFollow = true
			after = append(after, fm)
		}
	}
	if n := p.BeforeLimit; n > 0 && len(before) > n {
		before = before[len(before)-n:]
	}
	return append(before, after...), nil
}

func (f *fakeChannel) SendMessage(_ context.Context, p channel.SendParams) channel.SendResult {
	if !p.Approval.ValidFor(p.Text) {
		return channel.SendResult{Status: channel.DeliveryRejected, ErrReason: "INVALID_APPROVAL_RECORD"}
	}
	m := f.post(p.ChatID, model.Sender{UserID: "u_me", Name: "我"}, p.Text)
	return channel.SendResult{Status: channel.DeliveryConfirmed, MessageID: m.MessageID, SentAtMs: m.CreatedAt}
}

// ---- fake executor ----

type fakeTask struct {
	created time.Time
	title   string
	agent   string
}

type fakeExecutor struct {
	mu    sync.Mutex
	seq   int
	tasks map[string]*fakeTask
}

func (f *fakeExecutor) AdapterType() string { return "multica-cli" }
func (f *fakeExecutor) ExecutorID() string  { return "multica_internal" }
func (f *fakeExecutor) SearchTasks(context.Context, executor.SearchParams) ([]model.CandidateTask, error) {
	return nil, nil
}
func (f *fakeExecutor) AppendToTask(context.Context, executor.AppendParams) error { return nil }
func (f *fakeExecutor) Health(context.Context) model.HealthStatus {
	return model.HealthStatus{OK: true}
}

func (f *fakeExecutor) CreateTask(_ context.Context, p executor.CreateParams) (executor.CreatedTask, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("SUP-%d", 120+f.seq)
	f.tasks[id] = &fakeTask{created: time.Now(), title: p.Title, agent: p.TargetAgent}
	return executor.CreatedTask{TaskID: id, TaskURL: "https://multica.example.com/support/issues/" + id}, nil
}

func (f *fakeExecutor) GetTaskStatus(_ context.Context, id string) (executor.TaskStatus, error) {
	f.mu.Lock()
	t, ok := f.tasks[id]
	f.mu.Unlock()
	url := "https://multica.example.com/support/issues/" + id
	if !ok {
		return executor.TaskStatus{}, &executor.Error{Code: "NOT_FOUND", Message: id}
	}
	wait := 12 * time.Second
	if t.agent == "shimo-expert" {
		wait = 2 * time.Second
	}
	if time.Since(t.created) < wait {
		return executor.TaskStatus{State: executor.StateRunning, NativeURL: url}, nil
	}
	if t.agent == "shimo-expert" {
		return executor.TaskStatus{State: executor.StateCompleted, NativeURL: url,
			Summary: "在文档右上角「…」→「历史版本」中选择目标版本，点击「还原此版本」即可；还原会生成一个新版本，不会丢失当前内容。",
			Steps: []model.InvestigationStep{
				{StepNo: 1, Action: "search_docs: 历史版本 还原", Source: "help-center", Finding: "命中帮助中心《查看与还原历史版本》", Status: "ok"},
			},
			References: []model.ReferenceItem{{Title: "查看与还原历史版本", URL: "https://shimo.im/help/history"}},
		}, nil
	}
	return executor.TaskStatus{State: executor.StateCompleted, NativeURL: url,
		RootCause: "导出服务 svc-office-converter 在 10.12.3.45 节点上 PDF 渲染超时（大表格 > 5 万行）",
		Summary:   "导出超时是因为表格行数过大触发了 60s 渲染上限，已在 10.12.3.45 节点扩容渲染 worker；临时可按 sheet 分批导出。",
		Steps: []model.InvestigationStep{
			{StepNo: 1, Action: "clickvisual: trace_id=7f3a", Source: "clickvisual", Finding: "svc-office-converter 返回 ERR_EXPORT_TIMEOUT，耗时 60.2s", Status: "anomaly"},
			{StepNo: 2, Action: "kubectl top pod -l app=office-converter", Source: "k8s", Finding: "10.12.3.45 节点 converter CPU 持续 98%", Status: "anomaly"},
			{StepNo: 3, Action: "grep render_timeout config.yaml", Source: "repo", Finding: "render_timeout=60s，超过即中断", Status: "info"},
			{StepNo: 4, Action: "scale deployment office-converter --replicas=4", Source: "k8s", Finding: "扩容后同文件导出耗时 18s，恢复正常", Status: "ok"},
		},
		Limitations: "超大表格（>20 万行）仍建议分 sheet 导出。",
	}, nil
}

// ---- fake LLM (keyword heuristics, deterministic) ----

type fakeLLM struct{}

func (fakeLLM) Health(context.Context) model.HealthStatus { return model.HealthStatus{OK: true} }

func (fakeLLM) Triage(_ context.Context, _ string, q string, _ []model.ContextMessage, allowed []string) (llm.TriageResult, error) {
	has := func(re string) bool { return regexp.MustCompile(re).MatchString(q) }
	r := llm.TriageResult{Intent: "other", Confidence: 0.5}
	switch {
	case has(`谢谢|收到|辛苦`) && len([]rune(q)) < 16:
		r = llm.TriageResult{Intent: "no_action", Confidence: 0.95, Summary: "致谢"}
	case has(`统计|访问量|多少人|导出.*名单`):
		r = llm.TriageResult{Intent: "data_query", Confidence: 0.88, Summary: "空间访问量统计", Keywords: []string{"统计", "访问量"}}
	case has(`怎么|如何|在哪`) && !has(`报错|失败|507|异常`):
		r = llm.TriageResult{Intent: "doc_consult", Confidence: 0.9, Summary: brief(q), Keywords: []string{"文档"}}
	case has(`导出`):
		r = llm.TriageResult{Intent: "incident_debug", Confidence: 0.93, Summary: "导出 PDF 超时失败", Keywords: []string{"导出", "PDF"}}
	case has(`报错|失败|507|异常|打不开`):
		r = llm.TriageResult{Intent: "incident_debug", Confidence: 0.92, Summary: "企业空间上传报 507", Keywords: []string{"上传", "507"}}
	}
	return r, nil
}

func brief(q string) string {
	q = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(q), "@我"))
	for _, p := range []string{"另外顺便问下，", "另外顺便问下", "另外"} {
		q = strings.TrimPrefix(q, p)
	}
	r := []rune(strings.TrimSpace(q))
	if len(r) > 16 {
		r = r[:16]
	}
	return strings.TrimRight(string(r), "？?，,")
}

func (fakeLLM) Dedup(context.Context, string, string, []model.CandidateTask) (llm.DedupResult, error) {
	return llm.DedupResult{Decision: "create"}, nil
}

func (fakeLLM) Rewrite(_ context.Context, kind, _, l3Summary, _, reportURL, taskURL string, _ []model.ReferenceItem, _ string) (string, error) {
	switch kind {
	case "interim":
		return "收到，已转后台排查，有结论我同步群里。", nil
	case "failure":
		return "这个后台暂时没查出明确结论，我这边人工继续跟进一下。", nil
	}
	out := "查到了：" + l3Summary
	if reportURL != "" {
		out += "\n详细排查过程见：" + reportURL
	}
	return out, nil
}

var itemHeuristics = map[string]*regexp.Regexp{
	"version":    regexp.MustCompile(`(?i)co-\d|v\d+\.\d+|私有化|公有云|版本\s*[:：]?\s*\S+`),
	"repro":      regexp.MustCompile(`复现|步骤|→|->|点击|打开.*(点|再)`),
	"evidence":   regexp.MustCompile(`(?i)日志|截图|错误码|ERR_|trace`),
	"file_ref":   regexp.MustCompile(`https?://|文件\s*ID|guid`),
	"target":     regexp.MustCompile(`https?://|空间\s*ID`),
	"time_range": regexp.MustCompile(`上周|本周|昨天|\d+[-/.]\d+\s*[~至到-]|最近\s*\d+\s*天`),
}

func (fakeLLM) CheckAdmission(_ context.Context, in llm.AdmissionInput) (llm.AdmissionResult, error) {
	corpus := in.Question
	var unrelated []string
	for _, s := range in.Supplements {
		if regexp.MustCompile(`另外|顺便问`).MatchString(s.Text) {
			unrelated = append(unrelated, s.ID)
			continue
		}
		corpus += "\n" + s.Text
	}
	res := llm.AdmissionResult{Confidence: 0.86, Passed: true, UnrelatedSupplementIDs: unrelated, Reason: "按要素逐项比对原文"}
	for _, it := range in.Items {
		v := llm.AdmissionItemVerdict{Key: it.Key, Status: "missing"}
		if ev, ok := in.PreSatisfied[it.Key]; ok {
			v.Status, v.Evidence = "satisfied", ev
		} else if re := itemHeuristics[it.Key]; re != nil {
			if m := re.FindString(corpus); m != "" {
				v.Status, v.Evidence = "satisfied", excerpt(corpus, m)
			}
		}
		if it.Key == "version" && strings.Contains(corpus, "最新版") && v.Status == "missing" {
			v.Status, v.Evidence = "partial", "最新版"
		}
		if it.Required && v.Status != "satisfied" {
			res.Passed = false
		}
		res.Items = append(res.Items, v)
	}
	return res, nil // question left empty -> engine renders the deterministic template
}

func excerpt(corpus, m string) string {
	for _, line := range strings.Split(corpus, "\n") {
		if strings.Contains(line, m) {
			r := []rune(strings.TrimSpace(line))
			if len(r) > 36 {
				r = r[:36]
			}
			return string(r)
		}
	}
	return m
}

// ---- fake sink ----

type fakeSink struct{}

func (fakeSink) AdapterType() string                       { return "feishu-doc" }
func (fakeSink) SinkID() string                            { return "feishu_doc_support" }
func (fakeSink) Health(context.Context) model.HealthStatus { return model.HealthStatus{OK: true} }
func (fakeSink) Publish(_ context.Context, req sink.PublishRequest) (sink.PublishResult, error) {
	id := req.ExistingDocID
	if id == "" {
		id = "doxcn" + strings.ReplaceAll(req.Report.ReportID, "-", "")[:8]
	}
	return sink.PublishResult{DocID: id, URL: "https://feishu.example.com/docx/" + id, Title: req.Report.Title}, nil
}

// ---- runner ----

type Demo struct {
	eng      *engine.Engine
	channels map[string]*fakeChannel
	logger   *slog.Logger
	seq      int
	mu       sync.Mutex
}

// Run starts the demo console on listen and blocks until ctx is cancelled.
func Run(ctx context.Context, listen, dataDir string, logger *slog.Logger) error {
	if err := config.ValidateLoopbackListen(listen); err != nil {
		return err
	}
	cfg, err := config.Parse([]byte(demoConfig))
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(dataDir, "demo.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	d := &Demo{channels: map[string]*fakeChannel{"dingtalk_main": {id: "dingtalk_main"}, "feishu_main": {id: "feishu_main"}}, logger: logger}
	chs := map[string]channel.Adapter{}
	for id, c := range d.channels {
		chs[id] = c
	}
	scanner := sanitize.New(cfg.SanitizeProfiles)
	d.eng = engine.New(cfg, st, chs,
		map[string]executor.Plugin{"multica_internal": &fakeExecutor{tasks: map[string]*fakeTask{}}},
		map[string]sink.ReportSink{"feishu_doc_support": fakeSink{}},
		fakeLLM{}, scanner, notify.New(false), dataDir, logger)
	srv, err := server.New(listen, d.eng, st, scanner)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/demo/message", d.handleMessage)
	mux.Handle("/", srv.Handler())
	httpSrv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return d.eng.Run(gctx) })
	g.Go(func() error {
		go func() { <-gctx.Done(); _ = httpSrv.Shutdown(context.Background()) }()
		if err := httpSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	g.Go(func() error { d.seed(gctx, st); return nil })
	return g.Wait()
}

// Say posts a group message; mention=true delivers it as an @me event, otherwise it is only
// visible to context fetches (and the admission supplement poller).
func (d *Demo) Say(ctx context.Context, channelID, chatID string, s model.Sender, text, quote string, mention bool, atts []model.Attachment) model.ContextMessage {
	ch := d.channels[channelID]
	m := ch.post(chatID, s, text)
	if mention {
		d.eng.HandleEvent(ctx, model.IMEvent{
			ChannelID: channelID, ChatID: chatID, ChatName: chatNames[chatID], MessageID: m.MessageID, QuotedMessageID: quote,
			Sender: s, TriggerText: text, ReceivedAt: m.CreatedAt, Attachments: atts,
		})
	}
	return m
}

func (d *Demo) handleMessage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		UserID  string `json:"user_id"`
		Name    string `json:"name"`
		Text    string `json:"text"`
		Quote   string `json:"quote"`
		Mention bool   `json:"mention"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Text == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if body.Channel == "" {
		body.Channel = "dingtalk_main"
	}
	if d.channels[body.Channel] == nil {
		http.Error(w, "unknown channel", http.StatusBadRequest)
		return
	}
	m := d.Say(r.Context(), body.Channel, body.ChatID, model.Sender{UserID: body.UserID, Name: body.Name}, body.Text, body.Quote, body.Mention, nil)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(m)
}

func (d *Demo) seed(ctx context.Context, st *store.Store) {
	if tasks, _ := st.ListTasks(store.TaskFilter{Limit: 1}); len(tasks) > 0 {
		return // already seeded (persistent data dir)
	}
	zhang := model.Sender{UserID: "u_zhang", Name: "张三（客户成功）"}
	wang := model.Sender{UserID: "u_wang", Name: "王五（交付）"}
	zhao := model.Sender{UserID: "u_zhao", Name: "赵六（运营）"}
	li := model.Sender{UserID: "u_li", Name: "李四（售后）"}
	sleep := func(d time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(d):
			return true
		}
	}

	// 1. Incomplete incident → AWAITING_INFO with a reminder draft.
	d.Say(ctx, "dingtalk_main", "cid_support", li, "这个客户昨天开始一直反馈上传慢", "", false, nil)
	d.Say(ctx, "dingtalk_main", "cid_support", zhang, "@我 企业空间上传文件一直报 507，客户那边很急，帮忙看下", "", true, nil)
	// 2. Complete incident → passes admission → dispatched → final draft with sanitize hits.
	d.Say(ctx, "dingtalk_main", "cid_support", wang, "@我 co-1.8-delivery 私有化环境导出 PDF 失败。复现：打开销售台账表格 → 文件 → 导出 PDF，转圈 1 分钟后报 ERR_EXPORT_TIMEOUT，trace_id=7f3a9c", "", true, nil)
	// 3. Doc consult (no admission) → fast path.
	d.Say(ctx, "dingtalk_main", "cid_support", li, "@我 文档里的历史版本怎么还原？", "", true, nil)
	// 4. Small talk → AUTO_IGNORED.
	d.Say(ctx, "dingtalk_main", "cid_support", model.Sender{UserID: "u_qian", Name: "钱七"}, "@我 收到谢谢", "", true, nil)
	// 5. Data query in backend chat (max_rounds=1).
	d.Say(ctx, "feishu_main", "oc_backend", zhao, "@我 帮忙统计下上周空间的访问量，运营周报要用", "", true, nil)
	if !sleep(5 * time.Second) {
		return
	}
	// 5b. Unrelated follow-up from the same asker → detached as new task; data query hands off.
	d.Say(ctx, "feishu_main", "oc_backend", zhao, "@我 另外顺便问下，导出的 PDF 怎么加水印？", "", true, nil)
	// 1b. Asker supplements part of the info without @ → poller merges it, round 2 asks only the rest.
	if !sleep(2 * time.Second) {
		return
	}
	d.Say(ctx, "dingtalk_main", "cid_support", zhang, "是公有云的，复现：打开企业空间 → 上传 200MB 的视频文件就报错", "", false, nil)

	// Approve the doc-consult answer once it is ready so the "已发送" tab has an example.
	for i := 0; i < 30; i++ {
		if !sleep(time.Second) {
			return
		}
		drafts, _ := st.ListDrafts("PENDING_REVIEW")
		for _, dr := range drafts {
			if dr.Kind == "final" && dr.Task != nil && dr.Task.Intent == "doc_consult" {
				_, _ = d.eng.SendDraft(ctx, dr.ID, dr.CurrentText, true)
				return
			}
		}
	}
}
