package executor

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"im-copilot/internal/cliexec"
	"im-copilot/internal/model"
)

// OrcaExecutor integrates local Orca v1.4+ orchestration workers into ExecutorPlugin.
// shortcut: Orca does not expose a native multi-user web URL; pair with a ReportSink when group link sharing is needed.
type OrcaExecutor struct {
	executorID string
	bin        string
	worktree   string
	runner     *cliexec.Runner
}

func NewOrca(executorID string, cfg map[string]string, runner *cliexec.Runner) *OrcaExecutor {
	bin := strings.TrimSpace(cfg["bin"])
	if bin == "" {
		bin = "orca"
	}
	wt := strings.TrimSpace(cfg["worktree"])
	if wt == "" {
		wt = "current"
	}
	return &OrcaExecutor{
		executorID: executorID,
		bin:        bin,
		worktree:   wt,
		runner:     runner,
	}
}

func (o *OrcaExecutor) AdapterType() string { return "orca-cli" }
func (o *OrcaExecutor) ExecutorID() string  { return o.executorID }

func (o *OrcaExecutor) SearchTasks(_ context.Context, _ SearchParams) ([]CandidateTask, error) {
	// Local SQLite recent chat tasks provide candidate dispatches; Orca CLI has no chat metadata filter.
	return nil, nil
}

func (o *OrcaExecutor) CreateTask(ctx context.Context, p CreateParams) (CreatedTask, error) {
	args := []string{
		"orchestration", "worker-start",
		"--worktree", o.worktree,
		"--agent", p.TargetAgent,
		"--prompt", p.Description,
		"--json",
	}
	res, err := o.runner.Run(ctx, cliexec.RunSpec{Bin: o.bin, Args: args, Timeout: 30 * time.Second})
	if err != nil {
		return CreatedTask{}, classifyCLIError(res, err)
	}
	var root map[string]any
	if err := json.Unmarshal(res.Stdout, &root); err != nil {
		return CreatedTask{}, &Error{Code: "PARSE_ERROR", Message: err.Error(), Retryable: false}
	}
	dispatchID := firstString(root, "dispatchId", "dispatch_id", "id")
	if dispatchID == "" {
		if r, ok := root["result"].(map[string]any); ok {
			dispatchID = firstString(r, "dispatchId", "dispatch_id", "id")
		}
	}
	if dispatchID == "" {
		return CreatedTask{}, &Error{Code: "EMPTY_DISPATCH_ID", Message: "orca worker-start returned no dispatch id", Retryable: false}
	}
	return CreatedTask{TaskID: dispatchID, TaskURL: ""}, nil
}

func (o *OrcaExecutor) AppendToTask(ctx context.Context, p AppendParams) error {
	args := []string{
		"orchestration", "send",
		"--to", "dispatch:" + p.TaskID,
		"--subject", "群聊追问补充",
		"--body", p.Content,
		"--json",
	}
	res, err := o.runner.Run(ctx, cliexec.RunSpec{Bin: o.bin, Args: args, Timeout: 20 * time.Second})
	if err != nil {
		return classifyCLIError(res, err)
	}
	return nil
}

func (o *OrcaExecutor) GetTaskStatus(ctx context.Context, externalTaskID string) (TaskStatus, error) {
	res, err := o.runner.Run(ctx, cliexec.RunSpec{
		Bin:     o.bin,
		Args:    []string{"orchestration", "worker-show", "--dispatch", externalTaskID, "--json"},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return TaskStatus{}, classifyCLIError(res, err)
	}
	var root map[string]any
	_ = json.Unmarshal(res.Stdout, &root)
	state := strings.ToLower(firstString(root, "status", "state"))
	if state == "" {
		if r, ok := root["result"].(map[string]any); ok {
			state = strings.ToLower(firstString(r, "status", "state"))
		}
	}
	switch state {
	case "done", "completed", "finished", "settled":
		steps, summary := o.readTranscript(ctx, externalTaskID)
		return TaskStatus{State: StateCompleted, Summary: summary, Steps: steps, UpdatedAtMs: time.Now().UnixMilli()}, nil
	case "failed", "error":
		return TaskStatus{State: StateFailed, UpdatedAtMs: time.Now().UnixMilli()}, nil
	case "cancelled", "stopped", "abandoned":
		return TaskStatus{State: StateCancelled, UpdatedAtMs: time.Now().UnixMilli()}, nil
	default:
		return TaskStatus{State: StateRunning, UpdatedAtMs: time.Now().UnixMilli()}, nil
	}
}

func (o *OrcaExecutor) readTranscript(ctx context.Context, dispatchID string) ([]model.InvestigationStep, string) {
	res, err := o.runner.Run(ctx, cliexec.RunSpec{
		Bin:     o.bin,
		Args:    []string{"orchestration", "worker-read", "--dispatch", dispatchID, "--source", "transcript", "--json"},
		Timeout: 20 * time.Second,
	})
	if err != nil {
		return nil, ""
	}
	items := parseJSONItems(res.Stdout)
	var steps []model.InvestigationStep
	lastText := ""
	for _, it := range items {
		txt := strings.TrimSpace(firstString(it, "text", "content", "output"))
		if txt == "" {
			continue
		}
		lastText = txt
		if len([]rune(txt)) > 300 {
			txt = string([]rune(txt)[:300]) + "…"
		}
		steps = append(steps, model.InvestigationStep{
			StepNo:  len(steps) + 1,
			Action:  firstString(it, "kind", "role", "type"),
			Source:  "orca-worker",
			Finding: txt,
			Status:  "info",
		})
		if len(steps) >= 12 {
			break
		}
	}
	return steps, lastText
}

func (o *OrcaExecutor) Health(ctx context.Context) model.HealthStatus {
	res, err := o.runner.Run(ctx, cliexec.RunSpec{
		Bin:     o.bin,
		Args:    []string{"status", "--json"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return model.HealthStatus{OK: false, Reason: err.Error()}
	}
	var st struct {
		Result struct {
			App struct {
				Running bool `json:"running"`
			} `json:"app"`
		} `json:"result"`
	}
	if json.Unmarshal(res.Stdout, &st) == nil && !st.Result.App.Running {
		return model.HealthStatus{OK: false, Reason: "ORCA_APP_NOT_RUNNING"}
	}
	return model.HealthStatus{OK: true}
}
