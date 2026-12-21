package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"im-copilot/internal/model"
)

type TriageResult struct {
	Intent     string   `json:"intent"`
	Confidence float64  `json:"confidence"`
	Summary    string   `json:"summary"`
	Keywords   []string `json:"keywords"`
}

type DedupResult struct {
	Decision       string   `json:"decision"` // "append" | "create"
	TaskID         string   `json:"task_id"`
	Reason         string   `json:"reason"`
	RelatedTaskIDs []string `json:"related_task_ids"`
}

type Client interface {
	Triage(ctx context.Context, chatName, question string, ctxMsgs []model.ContextMessage, allowedIntents []string) (TriageResult, error)
	Dedup(ctx context.Context, summary, question string, candidates []model.CandidateTask) (DedupResult, error)
	Rewrite(ctx context.Context, kind, question, l3Summary, rootCause, reportURL, taskURL string, refs []model.ReferenceItem, sanitizeProfile string) (string, error)
	Health(ctx context.Context) model.HealthStatus
}

// HTTPClient is a strict tool-free OpenAI-compatible chat completions client.
type HTTPClient struct {
	baseURL string
	apiKey  string
	model   string
	client  *http.Client
}

func NewFromEnv() *HTTPClient {
	baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("LLM_BASE_URL")), "/")
	if baseURL == "" {
		baseURL = "https://api.openai.com/v1"
	}
	m := strings.TrimSpace(os.Getenv("LLM_MODEL"))
	if m == "" {
		m = "gpt-4o-mini"
	}
	return &HTTPClient{
		baseURL: baseURL,
		apiKey:  strings.TrimSpace(os.Getenv("LLM_API_KEY")),
		model:   m,
		client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *HTTPClient) chat(ctx context.Context, systemPrompt, userPrompt string, temperature float64, jsonMode bool) (string, error) {
	if c.apiKey == "" {
		return "", errors.New("LLM_API_KEY is not set")
	}
	payload := map[string]any{
		"model":       c.model,
		"temperature": temperature,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	if jsonMode {
		payload["response_format"] = map[string]string{"type": "json_object"}
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.apiKey)

	resp, err := c.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("LLM HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("LLM returned empty choices")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

const triageSystemPrompt = `你是 IM Copilot 的意图判定器。你没有任何工具，只输出一个 JSON 对象，不输出其他内容。

意图定义：
- doc_consult：文档、用法、架构咨询
- incident_debug：报错、容量、线上故障
- data_query：访问记录、指标统计
- no_action：闲聊、感谢、纯抄送通知、礼貌提及，没有需要本人回答的问题
- other：有明确诉求，但不属于以上类别

输出格式：
{"intent":"<上述之一>","confidence":0.0,"summary":"<20字以内摘要>","keywords":["<3-5个关键词>"]}

规则：
- 不要回答问题本身。
- 拿不准是否需要回复时，选 other 而不是 no_action。`

var validTriageIntents = map[string]bool{
	"doc_consult": true, "incident_debug": true, "data_query": true, "no_action": true, "other": true,
}

func (c *HTTPClient) Triage(ctx context.Context, chatName, question string, ctxMsgs []model.ContextMessage, allowedIntents []string) (TriageResult, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "群名：%s\n本群允许意图：%s\n", chatName, strings.Join(allowedIntents, ", "))
	if len(ctxMsgs) > 0 {
		b.WriteString("最近上下文：\n")
		for _, m := range ctxMsgs {
			fmt.Fprintf(&b, "- %s: %s\n", m.Sender.Name, m.Text)
		}
	}
	fmt.Fprintf(&b, "触发消息：\n%s\n", question)

	userMsg := b.String()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		raw, err := c.chat(ctx, triageSystemPrompt, userMsg, 0.1, true)
		if err != nil {
			lastErr = err
			continue
		}
		var out TriageResult
		if err := json.Unmarshal([]byte(stripCodeFence(raw)), &out); err != nil || !validTriageIntents[out.Intent] {
			lastErr = fmt.Errorf("invalid triage json: %s", raw)
			userMsg += "\n上次输出格式非法，请严格只输出符合要求的合法 JSON。"
			continue
		}
		if out.Confidence < 0 {
			out.Confidence = 0
		}
		if out.Confidence > 1 {
			out.Confidence = 1
		}
		return out, nil
	}
	// Safe fallback: never silently swallow a message on LLM format/timeout failure.
	return TriageResult{Intent: "other", Confidence: 0, Summary: firstRunes(question, 20)}, lastErr
}

const dedupSystemPrompt = `你是工单查重判定器。你没有任何工具，只输出一个 JSON 对象，不输出其他内容。
判定规则：
- 只有当候选工单状态为 running，且与新问题是同一现象（同一错误码 / 同一功能 / 同一对象）时，才判定为 append。
- 不确定时一律判定为 create：宁可重复，不可错并。
输出格式：{"decision":"append或create","task_id":"<append时填>","reason":"<一句话理由>","related_task_ids":[]}`

func (c *HTTPClient) Dedup(ctx context.Context, summary, question string, candidates []model.CandidateTask) (DedupResult, error) {
	if len(candidates) == 0 {
		return DedupResult{Decision: "create", Reason: "no active candidates"}, nil
	}
	candJSON, _ := json.Marshal(candidates)
	userMsg := fmt.Sprintf("新问题摘要：%s\n原始问题：%s\n同群近24h候选工单：%s", summary, question, string(candJSON))
	raw, err := c.chat(ctx, dedupSystemPrompt, userMsg, 0.1, true)
	if err != nil {
		return DedupResult{Decision: "create", Reason: "llm error fallback to create"}, err
	}
	var out DedupResult
	if err := json.Unmarshal([]byte(stripCodeFence(raw)), &out); err != nil || (out.Decision != "append" && out.Decision != "create") {
		return DedupResult{Decision: "create", Reason: "invalid json fallback to create"}, nil
	}
	if out.Decision == "append" {
		valid := false
		for _, cand := range candidates {
			if cand.TaskID == out.TaskID && cand.Status == "running" {
				valid = true
				break
			}
		}
		if !valid {
			return DedupResult{Decision: "create", Reason: "candidate not running"}, nil
		}
	}
	return out, nil
}

const rewriteSystemPrompt = `你是本人的回复草稿撰写助手。你没有任何工具，只输出草稿正文，不输出其他内容。
要求：
- 只基于下游结论写作，绝对不要自行补充或猜测技术结论；结论不足时明确说还在确认。
- 口吻：以本人第一人称，简洁、自然、偏口语化的技术同事回复风格。
- 脱敏：不得出现内网 IP、SQL 语句、完整报错堆栈、密钥与敏感配置；engineering 策略下可保留定位必需的简短报错信息。
- 若提供了过程文档链接 reportUrl，在末尾附上“详细排查过程见：<reportUrl>”；若有参考文档，一并简洁附上。`

func (c *HTTPClient) Rewrite(ctx context.Context, kind, question, l3Summary, rootCause, reportURL, taskURL string, refs []model.ReferenceItem, sanitizeProfile string) (string, error) {
	if kind == "interim" {
		if taskURL != "" {
			return fmt.Sprintf("收到，已转后台排查（工单：%s），有结论我同步群里。", taskURL), nil
		}
		return "收到，已转后台排查，有结论我同步群里。", nil
	}
	if kind == "failure" {
		if taskURL != "" {
			return fmt.Sprintf("这个后台暂时没查出明确结论（工单：%s），我这边人工继续跟进一下，有进展同步。", taskURL), nil
		}
		return "这个后台暂时没查出明确结论，我这边人工继续跟进一下，有进展同步。", nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "草稿类型：%s\n脱敏策略：%s\n原始问题：%s\n", kind, sanitizeProfile, question)
	if rootCause != "" {
		fmt.Fprintf(&b, "根因：%s\n", rootCause)
	}
	fmt.Fprintf(&b, "下游结论：%s\n", l3Summary)
	if reportURL != "" {
		fmt.Fprintf(&b, "过程文档链接 reportUrl：%s\n", reportURL)
	}
	if taskURL != "" {
		fmt.Fprintf(&b, "原工单链接 taskUrl：%s\n", taskURL)
	}
	if len(refs) > 0 {
		b.WriteString("参考文档：\n")
		for _, r := range refs {
			fmt.Fprintf(&b, "- %s %s\n", r.Title, r.URL)
		}
	}

	out, err := c.chat(ctx, rewriteSystemPrompt, b.String(), 0.3, false)
	if err != nil {
		// Deterministic fallback so draft still arrives even if LLM fails.
		fallback := strings.TrimSpace(l3Summary)
		if fallback == "" {
			fallback = "排查已完成，请结合左侧排查过程补充回复。"
		}
		if reportURL != "" {
			fallback += "\n详细排查过程见：" + reportURL
		}
		return fallback, err
	}
	if reportURL != "" && !strings.Contains(out, reportURL) {
		out = strings.TrimSpace(out) + "\n详细排查过程见：" + reportURL
	}
	return out, nil
}

func (c *HTTPClient) Health(ctx context.Context) model.HealthStatus {
	if c.apiKey == "" {
		return model.HealthStatus{OK: false, Reason: "LLM_API_KEY_UNSET"}
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/models", nil)
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.client.Do(req)
	if err != nil {
		return model.HealthStatus{OK: false, Reason: err.Error()}
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 && resp.StatusCode != 404 {
		return model.HealthStatus{OK: false, Reason: fmt.Sprintf("HTTP_%d", resp.StatusCode)}
	}
	return model.HealthStatus{OK: true}
}

func stripCodeFence(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	return strings.TrimSpace(s)
}

func firstRunes(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > n {
		return string(r[:n])
	}
	return string(r)
}
