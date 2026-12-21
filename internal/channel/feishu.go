package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"im-copilot/internal/cliexec"
	"im-copilot/internal/model"
)

type FeishuAdapter struct {
	channelID  string
	bin        string
	selfOpenID string
	mu         sync.RWMutex
	runner     *cliexec.Runner
}

func NewFeishu(channelID string, cfg map[string]string, runner *cliexec.Runner) *FeishuAdapter {
	bin := strings.TrimSpace(cfg["bin"])
	if bin == "" {
		bin = "lark-cli"
	}
	return &FeishuAdapter{
		channelID:  channelID,
		bin:        bin,
		selfOpenID: strings.TrimSpace(cfg["self_open_id"]),
		runner:     runner,
	}
}

func (f *FeishuAdapter) AdapterType() string { return "feishu-lark-cli" }
func (f *FeishuAdapter) ChannelID() string   { return f.channelID }
func (f *FeishuAdapter) Capabilities() Capabilities {
	return Capabilities{SupportsThreadReply: true, SupportsSendAsUser: true, SupportsAttachments: true}
}

func (f *FeishuAdapter) SelfUserID(ctx context.Context) (string, error) {
	f.mu.RLock()
	id := f.selfOpenID
	f.mu.RUnlock()
	if id != "" {
		return id, nil
	}
	res, err := f.runner.Run(ctx, cliexec.RunSpec{
		Bin:     f.bin,
		Args:    []string{"auth", "status"},
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return "", err
	}
	var st struct {
		Identities struct {
			User struct {
				OpenID string `json:"openId"`
			} `json:"user"`
		} `json:"identities"`
	}
	if err := json.Unmarshal(res.Stdout, &st); err != nil {
		return "", err
	}
	if st.Identities.User.OpenID != "" {
		f.mu.Lock()
		f.selfOpenID = st.Identities.User.OpenID
		f.mu.Unlock()
	}
	return st.Identities.User.OpenID, nil
}

func (f *FeishuAdapter) ResolveChatName(ctx context.Context, chatID string) string {
	res, err := f.runner.Run(ctx, cliexec.RunSpec{
		Bin:     f.bin,
		Args:    []string{"im", "chats", "get", "--chat-id", chatID, "--as", "user", "--format", "json"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return ""
	}
	var raw map[string]any
	if json.Unmarshal(res.Stdout, &raw) != nil {
		return ""
	}
	if name := firstStr(raw, "name", "chat_name"); name != "" {
		return name
	}
	if data, ok := raw["data"].(map[string]any); ok {
		return firstStr(data, "name", "chat_name")
	}
	return ""
}

func (f *FeishuAdapter) EnrichEvent(_ context.Context, _ *model.IMEvent, _ string) {
	// lark-cli flattened im.message.receive_v1 already includes thread_id & reply_to.
}

func (f *FeishuAdapter) SubscribeEvents(ctx context.Context, out chan<- model.IMEvent) error {
	selfID, _ := f.SelfUserID(ctx)
	h, err := f.runner.StartStream(ctx, cliexec.RunSpec{
		Bin:  f.bin,
		Args: []string{"event", "consume", "im.message.receive_v1", "--as", "bot"},
	}, "")
	if err != nil {
		return err
	}
	defer func() { _ = h.Stop() }()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case line, ok := <-h.Lines:
			if !ok {
				return <-h.Err
			}
			if ev, ok := f.parseEventLine(line, selfID); ok {
				select {
				case out <- ev:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}
}

// parseEventLine parses lark-cli v1.0.98 flattened im.message.receive_v1 NDJSON.
func (f *FeishuAdapter) parseEventLine(line []byte, selfOpenID string) (model.IMEvent, bool) {
	var raw struct {
		ChatID     string `json:"chat_id"`
		ChatType   string `json:"chat_type"`
		Content    string `json:"content"`
		CreateTime string `json:"create_time"`
		MessageID  string `json:"message_id"`
		ReplyTo    string `json:"reply_to"`
		ThreadID   string `json:"thread_id"`
		SenderID   string `json:"sender_id"`
		SenderName string `json:"sender_name"`
		Mentions   []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"mentions"`
	}
	if err := json.Unmarshal(line, &raw); err != nil || raw.ChatID == "" || raw.MessageID == "" {
		return model.IMEvent{}, false
	}
	if raw.ChatType != "" && raw.ChatType != "group" {
		return model.IMEvent{}, false
	}
	if selfOpenID != "" {
		mentioned := false
		for _, m := range raw.Mentions {
			if m.ID == selfOpenID {
				mentioned = true
				break
			}
		}
		if !mentioned {
			return model.IMEvent{}, false
		}
	}
	ts := parseFlexibleTimestampMs(raw.CreateTime)
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	return model.IMEvent{
		IdempotencyKey:  fmt.Sprintf("%s:%s:%s", f.channelID, raw.ChatID, raw.MessageID),
		ChannelID:       f.channelID,
		ChatID:          raw.ChatID,
		ThreadID:        raw.ThreadID,
		MessageID:       raw.MessageID,
		QuotedMessageID: raw.ReplyTo,
		Sender:          model.Sender{UserID: raw.SenderID, Name: raw.SenderName},
		TriggerText:     raw.Content,
		ReceivedAt:      ts,
	}, true
}

func (f *FeishuAdapter) FetchContext(ctx context.Context, p FetchContextParams) ([]model.ContextMessage, error) {
	limit := p.BeforeLimit
	if limit <= 0 {
		limit = 10
	}
	anchorISO := time.UnixMilli(p.AnchorTimeMs).Format(time.RFC3339)

	var args []string
	if p.ThreadID != "" {
		args = []string{"im", "+threads-messages-list", "--thread", p.ThreadID, "--order", "desc", "--page-size", strconv.Itoa(limit), "--no-reactions", "--as", "user", "--format", "json"}
	} else {
		args = []string{"im", "+chat-messages-list", "--chat-id", p.ChatID, "--end", anchorISO, "--order", "desc", "--page-size", strconv.Itoa(limit), "--no-reactions", "--as", "user", "--format", "json"}
	}
	res, err := f.runner.Run(ctx, cliexec.RunSpec{Bin: f.bin, Args: args, Timeout: 15 * time.Second})
	if err != nil {
		return nil, err
	}
	msgs := parseGenericContextMessages(res.Stdout, false)

	if p.AfterUntilMs > p.AnchorTimeMs && p.FollowSenderID != "" {
		endISO := time.UnixMilli(p.AfterUntilMs).Format(time.RFC3339)
		fargs := []string{"im", "+chat-messages-list", "--chat-id", p.ChatID, "--start", anchorISO, "--end", endISO, "--order", "asc", "--no-reactions", "--as", "user", "--format", "json"}
		if fres, ferr := f.runner.Run(ctx, cliexec.RunSpec{Bin: f.bin, Args: fargs, Timeout: 15 * time.Second}); ferr == nil {
			seen := make(map[string]bool, len(msgs)+1)
			seen[p.AnchorMessageID] = true
			for _, m := range msgs {
				seen[m.MessageID] = true
			}
			for _, fm := range parseGenericContextMessages(fres.Stdout, true) {
				if fm.Sender.UserID != "" && fm.Sender.UserID != p.FollowSenderID {
					continue
				}
				if fm.MessageID != "" && seen[fm.MessageID] {
					continue
				}
				seen[fm.MessageID] = true
				msgs = append(msgs, fm)
			}
		}
	}
	return msgs, nil
}

func (f *FeishuAdapter) ListMentionsSince(ctx context.Context, chatID string, sinceMs int64) ([]model.IMEvent, error) {
	selfID, _ := f.SelfUserID(ctx)
	sinceISO := time.UnixMilli(sinceMs).Format(time.RFC3339)
	res, err := f.runner.Run(ctx, cliexec.RunSpec{
		Bin:     f.bin,
		Args:    []string{"im", "+chat-messages-list", "--chat-id", chatID, "--start", sinceISO, "--order", "asc", "--page-all", "--no-reactions", "--as", "user", "--format", "json"},
		Timeout: 25 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(res.Stdout, &parsed); err != nil {
		return nil, err
	}
	items := extractArray(parsed, "messages", "items", "data")
	var out []model.IMEvent
	for _, it := range items {
		b, _ := json.Marshal(it)
		if ev, ok := f.parseEventLine(b, selfID); ok {
			if ev.ChatID == "" {
				ev.ChatID = chatID
				ev.IdempotencyKey = fmt.Sprintf("%s:%s:%s", f.channelID, chatID, ev.MessageID)
			}
			out = append(out, ev)
		}
	}
	return out, nil
}

func (f *FeishuAdapter) SendMessage(ctx context.Context, p SendParams) SendResult {
	if rej := validateApproval(p); rej != nil {
		return *rej
	}
	args := []string{
		"im", "+messages-reply",
		"--message-id", p.ReplyToMessageID,
		"--text", "-",
		"--idempotency-key", p.Approval.DraftID,
		"--as", "user",
		"--format", "json",
	}
	if p.ThreadID != "" {
		args = append(args, "--reply-in-thread")
	}

	res, err := f.runner.Run(ctx, cliexec.RunSpec{
		Bin:     f.bin,
		Args:    args,
		Stdin:   []byte(p.Text),
		Timeout: 30 * time.Second,
	})
	if res.TimedOut {
		return SendResult{Status: DeliveryUnknown, ErrReason: "SEND_TIMEOUT"}
	}
	if err != nil {
		return SendResult{Status: DeliveryRejected, ErrReason: err.Error()}
	}
	var parsed map[string]any
	_ = json.Unmarshal(res.Stdout, &parsed)
	msgID := firstStr(parsed, "message_id", "messageId")
	if msgID == "" {
		if data, ok := parsed["data"].(map[string]any); ok {
			msgID = firstStr(data, "message_id", "messageId")
		}
	}
	return SendResult{
		Status:    DeliveryConfirmed,
		MessageID: msgID,
		SentAtMs:  time.Now().UnixMilli(),
	}
}

func (f *FeishuAdapter) Health(ctx context.Context) model.HealthStatus {
	res, err := f.runner.Run(ctx, cliexec.RunSpec{
		Bin:     f.bin,
		Args:    []string{"auth", "status"},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return model.HealthStatus{OK: false, Reason: "UNREACHABLE: " + err.Error()}
	}
	var st struct {
		Identities struct {
			Bot  struct{ Available bool `json:"available"` } `json:"bot"`
			User struct {
				Available bool   `json:"available"`
				Status    string `json:"status"`
			} `json:"user"`
		} `json:"identities"`
	}
	if err := json.Unmarshal(res.Stdout, &st); err != nil {
		return model.HealthStatus{OK: false, Reason: "PARSE_ERROR"}
	}
	// lark-cli user identity with status="needs_refresh" still has available=true (auto-refreshes).
	if !st.Identities.Bot.Available || !st.Identities.User.Available {
		return model.HealthStatus{OK: false, Reason: "AUTH_EXPIRED"}
	}
	return model.HealthStatus{OK: true}
}
