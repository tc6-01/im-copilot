package model

// Task states. Keep in sync with docs/technical-design.md §4 (状态机) and web/src/labels.ts.
const (
	StateAggregating       = "AGGREGATING"
	StateTriaging          = "TRIAGING"
	StateAdmissionChecking = "ADMISSION_CHECKING" // AI 准入校验中（初检或补充后复检）
	StateAwaitingInfo      = "AWAITING_INFO"      // 准入未通过，等待提问人补充
	StatePendingAdmission  = "PENDING_ADMISSION"  // 需人工裁决：确认放行 / 超轮次 / 超时 / 校验降级
	StateDispatching       = "DISPATCHING"
	StateRunning           = "RUNNING"
	StateTracking          = "TRACKING"
	StateResolved          = "RESOLVED"
	StateFailed            = "FAILED"
	StateManual            = "MANUAL"
	StateAutoIgnored       = "AUTO_IGNORED"
	StateClosed            = "CLOSED"
)

// Admission status recorded on a task (orthogonal to State for history/UI).
const (
	AdmissionNone       = ""            // 未命中任何准入规则
	AdmissionChecking   = "checking"    // 校验中
	AdmissionMissing    = "missing"     // 缺项，等待补充
	AdmissionNeedsHuman = "needs_human" // 需人工裁决
	AdmissionPassed     = "passed"      // AI 判定通过（自动或人工确认放行）
	AdmissionBypassed   = "bypassed"    // 人工跳过准入直接派单
	AdmissionTimeout    = "timeout"     // 等待超时
)

// Admission item status.
const (
	ItemSatisfied = "satisfied"
	ItemPartial   = "partial"
	ItemMissing   = "missing"
)

type AdmissionItem struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Required bool   `json:"required"`
	Status   string `json:"status"`             // satisfied | partial | missing
	Evidence string `json:"evidence,omitempty"` // 原文摘录
	Source   string `json:"source,omitempty"`   // llm | attachment | pattern | manual
}

// AdmissionCheck is one structured validation result (one per round).
type AdmissionCheck struct {
	Round                  int             `json:"round"`
	Trigger                string          `json:"trigger"` // initial | supplement | manual_supplement | recheck
	RuleName               string          `json:"rule_name"`
	Passed                 bool            `json:"passed"`
	Confidence             float64         `json:"confidence"`
	Items                  []AdmissionItem `json:"items"`
	Missing                []string        `json:"missing"` // required keys not satisfied
	Question               string          `json:"question,omitempty"`
	Reason                 string          `json:"reason,omitempty"`
	Degraded               bool            `json:"degraded,omitempty"` // LLM 不可用，仅确定性预检
	UnrelatedSupplementIDs []string        `json:"unrelated_supplement_ids,omitempty"`
	Decision               string          `json:"decision"` // dispatch | confirm | ask | handoff
	CreatedAtMs            int64           `json:"created_at_ms"`
}

// AdmissionEvent is one entry of the admission timeline (checks, reminders, supplements, human actions).
type AdmissionEvent struct {
	ID          string          `json:"id"`
	TaskID      string          `json:"task_id"`
	Kind        string          `json:"kind"`   // check | reminder_drafted | reminder_sent | supplement | released | handoff | timeout | closed
	Status      string          `json:"status"` // supplement: pending | merged | ignored | detached
	Source      string          `json:"source"` // mention | poll | manual | system | human | send | copied
	MessageID   string          `json:"message_id,omitempty"`
	SenderID    string          `json:"sender_id,omitempty"`
	SenderName  string          `json:"sender_name,omitempty"`
	Text        string          `json:"text,omitempty"`
	Check       *AdmissionCheck `json:"check,omitempty"`
	RawEvent    *IMEvent        `json:"raw_event,omitempty"` // mention supplements: kept for detach-as-new-task
	CreatedAtMs int64           `json:"created_at_ms"`
}
