package model

import (
	"crypto/sha256"
	"encoding/hex"
)

type Attachment struct {
	Type      string `json:"type"` // "image" | "file"
	Key       string `json:"key"`  // mediaId / fileKey
	Name      string `json:"name"`
	LocalPath string `json:"local_path,omitempty"` // relative path under dataDir/attachments
}

type Sender struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
}

type IMEvent struct {
	IdempotencyKey  string       `json:"idempotency_key"`
	ChannelID       string       `json:"channel_id"`
	ChatID          string       `json:"chat_id"`
	ChatName        string       `json:"chat_name"`
	ThreadID        string       `json:"thread_id,omitempty"`
	MessageID       string       `json:"message_id"`
	QuotedMessageID string       `json:"quoted_message_id,omitempty"`
	Sender          Sender       `json:"sender"`
	TriggerText     string       `json:"trigger_text"`
	Attachments     []Attachment `json:"attachments,omitempty"`
	ReceivedAt      int64        `json:"received_at"` // ms
}

type ContextMessage struct {
	MessageID string       `json:"message_id"`
	Sender    Sender       `json:"sender"`
	Text      string       `json:"text"`
	CreatedAt int64        `json:"created_at"` // ms
	IsFollow  bool         `json:"is_follow,omitempty"`
	Files     []Attachment `json:"files,omitempty"`
}

type SanitizeHit struct {
	Rule  string `json:"rule"`
	Match string `json:"match"`
	Start int    `json:"start"` // rune offset
	End   int    `json:"end"`   // rune offset
}

type ApprovalRecord struct {
	DraftID    string `json:"draft_id"`
	ApprovedAt int64  `json:"approved_at"`
	TextSha256 string `json:"text_sha256"`
}

func SHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (a ApprovalRecord) ValidFor(text string) bool {
	return a.DraftID != "" && a.ApprovedAt > 0 && a.TextSha256 == SHA256Hex(text)
}

type HealthStatus struct {
	OK     bool   `json:"ok"`
	Reason string `json:"reason,omitempty"`
}

type CandidateTask struct {
	TaskID      string `json:"task_id"`
	TaskURL     string `json:"task_url"`
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Status      string `json:"status"`
	CreatedAtMs int64  `json:"created_at_ms"`
}

type InvestigationStep struct {
	StepNo  int    `json:"step_no"`
	Action  string `json:"action"`
	Source  string `json:"source,omitempty"`
	Finding string `json:"finding"`
	Status  string `json:"status,omitempty"` // "anomaly" | "ok" | "info"
}

type ReferenceItem struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

type ReportMeta struct {
	ChannelID    string `json:"channel_id"`
	ChatName     string `json:"chat_name"`
	AskerName    string `json:"asker_name"`
	AskedAtMs    int64  `json:"asked_at"`
	ExecutorID   string `json:"executor_id"`
	AgentName    string `json:"agent_name"`
	NativeTaskID string `json:"native_task_id,omitempty"`
	DurationSec  int64  `json:"duration_sec"`
}

type ReportProblem struct {
	Summary          string `json:"summary"`
	OriginalQuestion string `json:"original_question"`
	ContextExcerpt   string `json:"context_excerpt,omitempty"`
}

type ReportProcess struct {
	Steps []InvestigationStep `json:"steps"`
}

type ReportResolution struct {
	RootCause   string `json:"root_cause,omitempty"`
	Conclusion  string `json:"conclusion"`
	Limitations string `json:"limitations,omitempty"`
}

type InvestigationReport struct {
	ReportID         string           `json:"report_id"`
	Title            string           `json:"title"`
	GeneratedAtMs    int64            `json:"generated_at"`
	SanitizeProfile  string           `json:"sanitize_profile"`
	Meta             ReportMeta       `json:"meta"`
	Problem          ReportProblem    `json:"problem"`
	Process          ReportProcess    `json:"process"`
	Resolution       ReportResolution `json:"resolution"`
	References       []ReferenceItem  `json:"references,omitempty"`
	Attachments      []Attachment     `json:"attachments,omitempty"`
	RenderedMarkdown string           `json:"rendered_markdown"`
}

type Task struct {
	ID                  string              `json:"id"`
	ChannelID           string              `json:"channel_id"`
	ChatID              string              `json:"chat_id"`
	ChatName            string              `json:"chat_name"`
	ThreadID            string              `json:"thread_id"`
	SenderID            string              `json:"sender_id"`
	SenderName          string              `json:"sender_name"`
	AnchorMessageID     string              `json:"anchor_message_id"`
	RouteName           string              `json:"route_name"`
	State               string              `json:"state"`
	DebounceFirstMs     int64               `json:"debounce_first_ms"`
	DebounceExpireMs    int64               `json:"debounce_expire_ms"`
	AggregatedText      string              `json:"aggregated_text"`
	Context             []ContextMessage    `json:"context"`
	Attachments         []Attachment        `json:"attachments"`
	Intent              string              `json:"intent"`
	IntentConfidence    float64             `json:"intent_confidence"`
	Summary             string              `json:"summary"`
	Keywords            []string            `json:"keywords"`
	ExecutorID          string              `json:"executor_id"`
	TargetAgent         string              `json:"target_agent"`
	DispatchMode        string              `json:"dispatch_mode"`
	DedupDecision       string              `json:"dedup_decision"`
	ExternalTaskID      string              `json:"external_task_id"`
	ExternalTaskURL     string              `json:"external_task_url"`
	L3Summary           string              `json:"l3_summary"`
	L3RootCause         string              `json:"l3_root_cause"`
	L3Steps             []InvestigationStep `json:"l3_steps"`
	L3Limitations       string              `json:"l3_limitations"`
	L3References        []ReferenceItem     `json:"l3_references"`
	ReportMode          string              `json:"report_mode"`
	ReportSinkID        string              `json:"report_sink_id"`
	ReportDocID         string              `json:"report_doc_id"`
	ReportURL           string              `json:"report_url"`
	ReportSinkError     string              `json:"report_sink_error"`
	AdmissionRule       string              `json:"admission_rule"`
	AdmissionStatus     string              `json:"admission_status"`
	AdmissionAsks       int                 `json:"admission_asks"`
	AdmissionRound      int                 `json:"admission_round"`
	AdmissionLast       *AdmissionCheck     `json:"admission_last,omitempty"`
	AwaitingCursorMs    int64               `json:"awaiting_cursor_ms"`
	AdmissionDeadlineMs int64               `json:"admission_deadline_ms"`
	ReminderMessageID   string              `json:"reminder_message_id"`
	NextPollAtMs        int64               `json:"next_poll_at_ms"`
	TrackDeadlineMs     int64               `json:"track_deadline_ms"`
	LastError           string              `json:"last_error"`
	CreatedAtMs         int64               `json:"created_at_ms"`
	UpdatedAtMs         int64               `json:"updated_at_ms"`
}

type Draft struct {
	ID              string        `json:"id"`
	TaskID          string        `json:"task_id"`
	Kind            string        `json:"kind"`  // final | interim | failure | manual | admission
	State           string        `json:"state"` // PENDING_REVIEW | SENDING | SENT | SEND_FAILED | SEND_UNKNOWN | COPIED | DISMISSED | SUPERSEDED | EXPIRED
	GeneratedText   string        `json:"generated_text"`
	CurrentText     string        `json:"current_text"`
	SanitizeProfile string        `json:"sanitize_profile"`
	SanitizeHits    []SanitizeHit `json:"sanitize_hits"`
	Edited          bool          `json:"edited"`
	EditDistance    int           `json:"edit_distance"`
	DismissReason   string        `json:"dismiss_reason"`
	ApprovalSha256  string        `json:"approval_sha256"`
	ApprovedAtMs    int64         `json:"approved_at_ms"`
	SentMessageID   string        `json:"sent_message_id"`
	SentAtMs        int64         `json:"sent_at_ms"`
	SendError       string        `json:"send_error"`
	ExpiresAtMs     int64         `json:"expires_at_ms"`
	CreatedAtMs     int64         `json:"created_at_ms"`
	UpdatedAtMs     int64         `json:"updated_at_ms"`
	Task            *Task         `json:"task,omitempty"`
}

type ChannelCheckpoint struct {
	ChannelID     string `json:"channel_id"`
	LastEventAtMs int64  `json:"last_event_at_ms"`
	HealthOK      bool   `json:"health_ok"`
	HealthReason  string `json:"health_reason"`
	UpdatedAtMs   int64  `json:"updated_at_ms"`
}
