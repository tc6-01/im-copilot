package channel

import (
	"context"

	"im-copilot/internal/model"
)

type DeliveryStatus string

const (
	DeliveryConfirmed DeliveryStatus = "confirmed"
	DeliveryRejected  DeliveryStatus = "rejected"
	DeliveryUnknown   DeliveryStatus = "unknown"
)

type Capabilities struct {
	SupportsThreadReply bool `json:"supports_thread_reply"`
	SupportsSendAsUser  bool `json:"supports_send_as_user"`
	SupportsAttachments bool `json:"supports_attachments"`
}

type FetchContextParams struct {
	ChatID          string
	ThreadID        string
	AnchorMessageID string
	AnchorTimeMs    int64
	BeforeLimit     int
	AfterUntilMs    int64
	FollowSenderID  string
}

type SendParams struct {
	ChatID           string
	ReplyToMessageID string
	ThreadID         string
	Text             string
	Approval         model.ApprovalRecord
}

type SendResult struct {
	Status    DeliveryStatus
	MessageID string
	SentAtMs  int64
	ErrReason string
}

type Adapter interface {
	AdapterType() string
	ChannelID() string
	Capabilities() Capabilities
	SelfUserID(ctx context.Context) (string, error)
	ResolveChatName(ctx context.Context, chatID string) string
	EnrichEvent(ctx context.Context, ev *model.IMEvent, attachDir string)

	SubscribeEvents(ctx context.Context, out chan<- model.IMEvent) error
	FetchContext(ctx context.Context, p FetchContextParams) ([]model.ContextMessage, error)
	ListMentionsSince(ctx context.Context, chatID string, sinceMs int64) ([]model.IMEvent, error)
	SendMessage(ctx context.Context, p SendParams) SendResult
	Health(ctx context.Context) model.HealthStatus
}

func validateApproval(p SendParams) *SendResult {
	if !p.Approval.ValidFor(p.Text) {
		return &SendResult{
			Status:    DeliveryRejected,
			ErrReason: "INVALID_APPROVAL_RECORD",
		}
	}
	return nil
}
