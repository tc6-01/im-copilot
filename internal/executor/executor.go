package executor

import (
	"context"
	"fmt"

	"im-copilot/internal/model"
)

type TaskState string

const (
	StateRunning   TaskState = "running"
	StateCompleted TaskState = "completed"
	StateFailed    TaskState = "failed"
	StateCancelled TaskState = "cancelled"
)

type CandidateTask = model.CandidateTask

type SearchParams struct {
	ChannelID   string
	ChatID      string
	Keywords    []string
	WithinHours int
	Limit       int
}

type CreateParams struct {
	TargetAgent    string
	Title          string
	Description    string
	AttachmentPath []string
	Metadata       map[string]string
}

type CreatedTask struct {
	TaskID  string
	TaskURL string
}

type AppendParams struct {
	TaskID         string
	Content        string
	IdempotencyKey string
	AttachmentPath []string
}

type TaskStatus struct {
	State       TaskState                 `json:"state"`
	Summary     string                    `json:"summary"`
	RootCause   string                    `json:"root_cause"`
	Steps       []model.InvestigationStep `json:"steps"`
	Limitations string                    `json:"limitations"`
	References  []model.ReferenceItem     `json:"references"`
	NativeURL   string                    `json:"native_url"`
	UpdatedAtMs int64                     `json:"updated_at_ms"`
}

type Error struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *Error) Error() string {
	return fmt.Sprintf("executor error [%s] (retryable=%v): %s", e.Code, e.Retryable, e.Message)
}

type Plugin interface {
	AdapterType() string
	ExecutorID() string

	SearchTasks(ctx context.Context, p SearchParams) ([]CandidateTask, error)
	CreateTask(ctx context.Context, p CreateParams) (CreatedTask, error)
	AppendToTask(ctx context.Context, p AppendParams) error
	GetTaskStatus(ctx context.Context, externalTaskID string) (TaskStatus, error)
	Health(ctx context.Context) model.HealthStatus
}
