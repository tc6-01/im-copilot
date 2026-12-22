package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"im-copilot/internal/cliexec"
	"im-copilot/internal/model"
)

type MulticaExecutor struct {
	adapterType string
	executorID  string
	bin         string
	profile     string
	appURL      string
	serverURL   string
	// createStatus is passed explicitly so an agent-assigned issue starts a run regardless of
	// the server's default status (a backlog default would silently never trigger the agent).
	createStatus string
	// allowDuplicate skips Multica's own active-duplicate refusal: IM Copilot has already run
	// LLM dedup (append vs create) upstream, so a server-side refusal would only fail the task.
	allowDuplicate bool
	runner         *cliexec.Runner
	httpClient     *http.Client
}

func NewMultica(adapterType, executorID string, cfg map[string]string, runner *cliexec.Runner) *MulticaExecutor {
	bin := strings.TrimSpace(cfg["bin"])
	if bin == "" {
		bin = "multica"
	}
	createStatus := strings.TrimSpace(cfg["create_status"])
	if createStatus == "" {
		createStatus = "todo"
	}
	allowDup := strings.TrimSpace(strings.ToLower(cfg["allow_duplicate"])) != "false"
	return &MulticaExecutor{
		createStatus:   createStatus,
		allowDuplicate: allowDup,
		adapterType:    adapterType,
		executorID:     executorID,
		bin:            bin,
		profile:        strings.TrimSpace(cfg["profile"]),
		appURL:         strings.TrimRight(strings.TrimSpace(cfg["app_url"]), "/"),
		serverURL:      strings.TrimRight(strings.TrimSpace(cfg["server_url"]), "/"),
		runner:         runner,
		httpClient:     &http.Client{Timeout: 8 * time.Second},
	}
}

func (m *MulticaExecutor) AdapterType() string { return m.adapterType }
func (m *MulticaExecutor) ExecutorID() string  { return m.executorID }

func (m *MulticaExecutor) withProfile(args ...string) []string {
	if m.profile != "" {
		return append(args, "--profile", m.profile)
	}
	return args
}

func (m *MulticaExecutor) issueURL(id, identifier, rawURL string) string {
	if rawURL != "" {
		return rawURL
	}
	if m.appURL == "" {
		return ""
	}
	slug := identifier
	if slug == "" {
		slug = id
	}
	if slug == "" {
		return ""
	}
	return m.appURL + "/issues/" + slug
}

func (m *MulticaExecutor) SearchTasks(ctx context.Context, p SearchParams) ([]CandidateTask, error) {
	query := strings.TrimSpace(strings.Join(p.Keywords, " "))
	if query == "" {
		return nil, nil
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 5
	}
	res, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    m.withProfile("issue", "search", query, "--limit", strconv.Itoa(limit), "--output", "json"),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return nil, classifyCLIError(res, err)
	}
	rawItems := parseJSONItems(res.Stdout)
	chatTag := p.ChannelID + ":" + p.ChatID
	var out []CandidateTask
	for _, item := range rawItems {
		id := firstString(item, "id", "identifier", "issue_id")
		if id == "" {
			continue
		}
		// Strictly verify chat metadata so issues from other chats are never merged.
		if !m.matchesChatMetadata(ctx, id, chatTag) {
			continue
		}
		out = append(out, CandidateTask{
			TaskID:  id,
			TaskURL: m.issueURL(id, firstString(item, "identifier"), firstString(item, "url")),
			Title:   firstString(item, "title"),
			Summary: firstString(item, "description", "summary"),
			Status:  normalizeRunStatus(firstString(item, "status")),
		})
	}
	return out, nil
}

func (m *MulticaExecutor) matchesChatMetadata(ctx context.Context, issueID, want string) bool {
	res, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    m.withProfile("issue", "metadata", "get", issueID, "--key", "im_copilot_chat", "--output", "json"),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return false
	}
	var obj map[string]any
	if json.Unmarshal(res.Stdout, &obj) == nil {
		if v := firstString(obj, "value", "im_copilot_chat"); v == want {
			return true
		}
	}
	return strings.Trim(strings.TrimSpace(string(res.Stdout)), `"`) == want
}

func (m *MulticaExecutor) CreateTask(ctx context.Context, p CreateParams) (CreatedTask, error) {
	args := m.withProfile("issue", "create",
		"--title", p.Title,
		"--description-stdin",
		"--assignee", p.TargetAgent,
		"--output", "json",
	)
	if m.createStatus != "none" {
		args = append(args, "--status", m.createStatus)
	}
	if m.allowDuplicate {
		args = append(args, "--allow-duplicate")
	}
	if len(p.AttachmentPath) > 0 {
		args = append(args, "--allow-external-file")
		for _, ap := range p.AttachmentPath {
			args = append(args, "--attachment", ap)
		}
	}
	res, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    args,
		Stdin:   []byte(p.Description),
		Timeout: 30 * time.Second,
	})
	if err != nil {
		return CreatedTask{}, classifyCLIError(res, err)
	}
	var obj map[string]any
	if err := json.Unmarshal(res.Stdout, &obj); err != nil {
		return CreatedTask{}, &Error{Code: "PARSE_ERROR", Message: err.Error(), Retryable: false}
	}
	id := firstString(obj, "id", "issue_id", "identifier")
	if id == "" {
		return CreatedTask{}, &Error{Code: "EMPTY_ID", Message: "multica issue create returned empty id", Retryable: false}
	}
	identifier := firstString(obj, "identifier")
	taskURL := m.issueURL(id, identifier, firstString(obj, "url"))

	// Stamp chat metadata so future searches strictly scope to the originating chat.
	if chatTag := p.Metadata["im_copilot_chat"]; chatTag != "" {
		_, _ = m.runner.Run(ctx, cliexec.RunSpec{
			Bin:     m.bin,
			Args:    m.withProfile("issue", "metadata", "set", id, "--key", "im_copilot_chat", "--value", chatTag, "--type", "string", "--output", "json"),
			Timeout: 10 * time.Second,
		})
	}
	if taskID := p.Metadata["im_copilot_task_id"]; taskID != "" {
		_, _ = m.runner.Run(ctx, cliexec.RunSpec{
			Bin:     m.bin,
			Args:    m.withProfile("issue", "metadata", "set", id, "--key", "im_copilot_task_id", "--value", taskID, "--type", "string", "--output", "json"),
			Timeout: 10 * time.Second,
		})
	}
	return CreatedTask{TaskID: id, TaskURL: taskURL}, nil
}

func (m *MulticaExecutor) AppendToTask(ctx context.Context, p AppendParams) error {
	args := m.withProfile("issue", "comment", "add", p.TaskID,
		"--content-stdin",
		"--steer-active",
		"--output", "json",
	)
	if p.IdempotencyKey != "" {
		args = append(args, "--idempotency-key", p.IdempotencyKey)
	}
	if len(p.AttachmentPath) > 0 {
		args = append(args, "--allow-external-file")
		for _, ap := range p.AttachmentPath {
			args = append(args, "--attachment", ap)
		}
	}
	res, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    args,
		Stdin:   []byte(p.Content),
		Timeout: 25 * time.Second,
	})
	if err != nil {
		return classifyCLIError(res, err)
	}
	return nil
}

func (m *MulticaExecutor) GetTaskStatus(ctx context.Context, externalTaskID string) (TaskStatus, error) {
	issueRes, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    m.withProfile("issue", "get", externalTaskID, "--output", "json"),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return TaskStatus{}, classifyCLIError(issueRes, err)
	}
	var issueObj map[string]any
	_ = json.Unmarshal(issueRes.Stdout, &issueObj)
	issueStatus := strings.ToLower(firstString(issueObj, "status"))
	nativeURL := m.issueURL(externalTaskID, firstString(issueObj, "identifier"), firstString(issueObj, "url"))

	runsRes, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    m.withProfile("issue", "runs", externalTaskID, "--output", "json"),
		Timeout: 15 * time.Second,
	})
	var runs []map[string]any
	if err == nil {
		runs = parseJSONItems(runsRes.Stdout)
	}

	latestRunID := ""
	latestRunState := ""
	latestRunOutput := ""
	latestCommentID := ""
	for _, r := range runs {
		st := strings.ToLower(firstString(r, "status", "state"))
		if st == "queued" || st == "dispatched" || st == "running" || st == "waiting_local_directory" || st == "in_progress" {
			return TaskStatus{State: StateRunning, NativeURL: nativeURL, UpdatedAtMs: time.Now().UnixMilli()}, nil
		}
		if latestRunID == "" {
			latestRunID = firstString(r, "id", "run_id")
			latestRunState = st
			if resObj, ok := r["result"].(map[string]any); ok {
				latestRunOutput = strings.TrimSpace(firstString(resObj, "output", "summary", "text"))
			}
			if ids, ok := r["delivered_comment_ids"].([]any); ok && len(ids) > 0 {
				if cid, ok := ids[len(ids)-1].(string); ok {
					latestCommentID = cid
				}
			}
		}
	}

	if issueStatus == "cancelled" || issueStatus == "canceled" {
		return TaskStatus{State: StateCancelled, NativeURL: nativeURL, UpdatedAtMs: time.Now().UnixMilli()}, nil
	}
	if latestRunState == "failed" || latestRunState == "error" || latestRunState == "cancelled" {
		return TaskStatus{State: StateFailed, NativeURL: nativeURL, UpdatedAtMs: time.Now().UnixMilli()}, nil
	}

	completed := latestRunState == "completed" || latestRunState == "succeeded" || latestRunState == "done" ||
		issueStatus == "done" || issueStatus == "in_review" || issueStatus == "completed" || issueStatus == "resolved"
	if !completed {
		return TaskStatus{State: StateRunning, NativeURL: nativeURL, UpdatedAtMs: time.Now().UnixMilli()}, nil
	}

	// Prefer the delivered agent comment or run result.output over raw user comments.
	summary := m.fetchLatestAgentComment(ctx, externalTaskID, latestCommentID)
	if summary == "" {
		summary = latestRunOutput
	}
	var steps []model.InvestigationStep
	if latestRunID != "" {
		steps = m.fetchRunSteps(ctx, externalTaskID, latestRunID)
	}
	if summary == "" && len(steps) > 0 {
		summary = steps[len(steps)-1].Finding
	}
	if nativeURL != "" && latestCommentID != "" {
		nativeURL = nativeURL + "#comment-" + latestCommentID
	}
	return TaskStatus{
		State:       StateCompleted,
		Summary:     summary,
		Steps:       steps,
		NativeURL:   nativeURL,
		UpdatedAtMs: time.Now().UnixMilli(),
	}, nil
}

func (m *MulticaExecutor) fetchLatestAgentComment(ctx context.Context, issueID, preferCommentID string) string {
	res, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    m.withProfile("issue", "comment", "list", issueID, "--compact", "--output", "json"),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return ""
	}
	items := parseJSONItems(res.Stdout)
	if preferCommentID != "" {
		for _, it := range items {
			if firstString(it, "id") == preferCommentID {
				if c := strings.TrimSpace(firstString(it, "content", "body", "text")); c != "" {
					return c
				}
			}
		}
	}
	for i := len(items) - 1; i >= 0; i-- {
		if at := strings.ToLower(firstString(items[i], "author_type")); at != "" && at != "agent" {
			continue
		}
		if content := strings.TrimSpace(firstString(items[i], "content", "body", "text")); content != "" {
			return content
		}
	}
	return ""
}

func (m *MulticaExecutor) fetchRunSteps(ctx context.Context, issueID, runID string) []model.InvestigationStep {
	res, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    m.withProfile("issue", "run-messages", runID, "--issue", issueID, "--output", "json"),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return nil
	}
	items := parseJSONItems(res.Stdout)

	// Pair tool_use inputs with tool_result outputs by call_id; skip token-level streaming "text" chunks.
	inputByCall := make(map[string]string)
	toolByCall := make(map[string]string)
	var steps []model.InvestigationStep
	for _, it := range items {
		msgType := strings.ToLower(firstString(it, "type"))
		callID := firstString(it, "call_id")
		tool := firstString(it, "tool", "tool_name", "action")
		switch msgType {
		case "tool_use":
			if callID != "" {
				toolByCall[callID] = tool
				inputByCall[callID] = summarizeInput(it["input"])
			}
		case "tool_result":
			if tool == "" && callID != "" {
				tool = toolByCall[callID]
			}
			finding := strings.TrimSpace(firstString(it, "output", "content", "summary", "text"))
			if finding == "" {
				continue
			}
			action := tool
			if in := inputByCall[callID]; in != "" {
				action = fmt.Sprintf("%s: %s", fallbackEmpty(tool, "tool"), in)
			}
			if action == "" {
				action = "执行排查步骤"
			}
			steps = append(steps, model.InvestigationStep{
				StepNo:  len(steps) + 1,
				Action:  clipRunes(action, 120),
				Source:  tool,
				Finding: clipRunes(finding, 280),
				Status:  "info",
			})
		}
		if len(steps) >= 12 {
			break
		}
	}
	return steps
}

func summarizeInput(v any) string {
	switch t := v.(type) {
	case string:
		return strings.TrimSpace(t)
	case map[string]any:
		for _, k := range []string{"command", "cmd", "query", "path", "url", "file"} {
			if s, ok := t[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		b, _ := json.Marshal(t)
		return string(b)
	}
	return ""
}

func clipRunes(s string, max int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	r := []rune(s)
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

func fallbackEmpty(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func (m *MulticaExecutor) Health(ctx context.Context) model.HealthStatus {
	if m.serverURL != "" {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, m.serverURL+"/health", nil)
		resp, err := m.httpClient.Do(req)
		if err != nil {
			return model.HealthStatus{OK: false, Reason: "HEALTH_UNREACHABLE: " + err.Error()}
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return model.HealthStatus{OK: false, Reason: fmt.Sprintf("HEALTH_HTTP_%d", resp.StatusCode)}
		}
	}
	res, err := m.runner.Run(ctx, cliexec.RunSpec{
		Bin:     m.bin,
		Args:    m.withProfile("auth", "status"),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return model.HealthStatus{OK: false, Reason: "AUTH_ERROR: " + err.Error()}
	}
	lowerOut := strings.ToLower(string(res.Stdout) + " " + string(res.Stderr))
	if strings.Contains(lowerOut, "not authenticated") || strings.Contains(lowerOut, "not logged in") || strings.Contains(lowerOut, "could not verify") {
		return model.HealthStatus{OK: false, Reason: "AUTH_EXPIRED: " + strings.TrimSpace(string(res.Stdout))}
	}
	return model.HealthStatus{OK: true}
}

func classifyCLIError(res cliexec.RunResult, err error) error {
	msg := err.Error()
	lower := strings.ToLower(msg)
	retryable := res.TimedOut || strings.Contains(lower, "timeout") || strings.Contains(lower, "connection refused") ||
		strings.Contains(lower, "502") || strings.Contains(lower, "503") || strings.Contains(lower, "504") || strings.Contains(lower, "429")
	code := "CLI_ERROR"
	if res.TimedOut {
		code = "TIMEOUT"
	}
	return &Error{Code: code, Message: msg, Retryable: retryable}
}

func parseJSONItems(raw []byte) []map[string]any {
	var arr []map[string]any
	if json.Unmarshal(raw, &arr) == nil {
		return arr
	}
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return nil
	}
	for _, k := range []string{"items", "issues", "runs", "comments", "messages", "data"} {
		if v, ok := root[k].([]any); ok {
			out := make([]map[string]any, 0, len(v))
			for _, elem := range v {
				if m, ok := elem.(map[string]any); ok {
					out = append(out, m)
				}
			}
			return out
		}
	}
	return nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func normalizeRunStatus(s string) string {
	l := strings.ToLower(strings.TrimSpace(s))
	switch l {
	case "done", "completed", "closed", "cancelled", "canceled":
		return l
	default:
		return "running"
	}
}
