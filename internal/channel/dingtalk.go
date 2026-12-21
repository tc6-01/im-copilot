package channel

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"im-copilot/internal/cliexec"
	"im-copilot/internal/model"
)

type DingTalkAdapter struct {
	channelID string
	bin       string
	profile   string
	aiTag     bool
	runner    *cliexec.Runner
}

func NewDingTalk(channelID string, cfg map[string]string, runner *cliexec.Runner) *DingTalkAdapter {
	bin := strings.TrimSpace(cfg["bin"])
	if bin == "" {
		bin = "dws"
	}
	aiTag := true
	if v, ok := cfg["ai_tag"]; ok && strings.EqualFold(strings.TrimSpace(v), "false") {
		aiTag = false
	}
	return &DingTalkAdapter{
		channelID: channelID,
		bin:       bin,
		profile:   strings.TrimSpace(cfg["profile"]),
		aiTag:     aiTag,
		runner:    runner,
	}
}

func (d *DingTalkAdapter) AdapterType() string { return "dingtalk-dws" }
func (d *DingTalkAdapter) ChannelID() string   { return d.channelID }
func (d *DingTalkAdapter) Capabilities() Capabilities {
	return Capabilities{SupportsThreadReply: true, SupportsSendAsUser: true, SupportsAttachments: true}
}

func (d *DingTalkAdapter) withProfile(args ...string) []string {
	if d.profile != "" {
		return append(args, "--profile", d.profile)
	}
	return args
}

func (d *DingTalkAdapter) SelfUserID(ctx context.Context) (string, error) {
	res, err := d.runner.Run(ctx, cliexec.RunSpec{
		Bin:     d.bin,
		Args:    d.withProfile("auth", "status", "-f", "json"),
		Timeout: 15 * time.Second,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		UserID string `json:"user_id"`
	}
	if err := json.Unmarshal(res.Stdout, &out); err != nil {
		return "", err
	}
	return out.UserID, nil
}

func (d *DingTalkAdapter) ResolveChatName(ctx context.Context, chatID string) string {
	res, err := d.runner.Run(ctx, cliexec.RunSpec{
		Bin:     d.bin,
		Args:    d.withProfile("chat", "+conversation-info", "--group", chatID, "-f", "json"),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return ""
	}
	var raw map[string]any
	if json.Unmarshal(res.Stdout, &raw) != nil {
		return ""
	}
	for _, k := range []string{"title", "name", "conversationTitle", "chatName"} {
		if v, ok := raw[k].(string); ok && v != "" {
			return v
		}
	}
	if data, ok := raw["data"].(map[string]any); ok {
		for _, k := range []string{"title", "name", "conversationTitle"} {
			if v, ok := data[k].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

// EnrichEvent fetches threadId and optional attachments only for accepted whitelist events.
func (d *DingTalkAdapter) EnrichEvent(ctx context.Context, ev *model.IMEvent, attachDir string) {
	if ev.MessageID == "" {
		return
	}
	args := d.withProfile("chat", "+messages-mget", "--msg-ids", ev.MessageID, "--no-reactions", "-f", "json")
	workDir := ""
	if attachDir != "" {
		if err := os.MkdirAll(attachDir, 0o755); err == nil {
			workDir = attachDir
			args = append(args, "--download-resources", "--output-dir", "./files")
		}
	}
	res, err := d.runner.Run(ctx, cliexec.RunSpec{
		Bin:     d.bin,
		Args:    args,
		WorkDir: workDir,
		Timeout: 20 * time.Second,
	})
	if err != nil {
		return
	}
	var parsed map[string]any
	if json.Unmarshal(res.Stdout, &parsed) != nil {
		return
	}
	if items := extractArray(parsed, "messages", "items", "data"); len(items) > 0 {
		if m, ok := items[0].(map[string]any); ok {
			if tid := firstStr(m, "threadId", "thread_id", "openConvThreadId"); tid != "" {
				ev.ThreadID = tid
			}
		}
	}
	if workDir != "" {
		filesDir := filepath.Join(workDir, "files")
		if entries, err := os.ReadDir(filesDir); err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				attType := "file"
				ext := strings.ToLower(filepath.Ext(e.Name()))
				if ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".webp" || ext == ".gif" {
					attType = "image"
				}
				ev.Attachments = append(ev.Attachments, model.Attachment{
					Type:      attType,
					Key:       e.Name(),
					Name:      e.Name(),
					LocalPath: filepath.Join(filepath.Base(workDir), "files", e.Name()),
				})
			}
		}
	}
}

func (d *DingTalkAdapter) SubscribeEvents(ctx context.Context, out chan<- model.IMEvent) error {
	h, err := d.runner.StartStream(ctx, cliexec.RunSpec{
		Bin:  d.bin,
		Args: d.withProfile("event", "+listen-im", "--kind", "at-me"),
	}, "[event] ready")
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
			if ev, ok := d.parseEventLine(line); ok {
				select {
				case out <- ev:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}
}

func (d *DingTalkAdapter) parseEventLine(line []byte) (model.IMEvent, bool) {
	var raw struct {
		ConversationID       string `json:"conversation_id"`
		MessageID            string `json:"message_id"`
		Sender               string `json:"sender"`
		SenderOpenDingTalkID string `json:"sender_open_dingtalk_id"`
		Content              string `json:"content"`
		EventTime            int64  `json:"event_time"`
		Timestamp            int64  `json:"timestamp"`
		QuotedMessage        *struct {
			MessageID string `json:"message_id"`
		} `json:"quoted_message"`
	}
	if err := json.Unmarshal(line, &raw); err != nil {
		return model.IMEvent{}, false
	}
	if raw.ConversationID == "" || raw.MessageID == "" {
		return model.IMEvent{}, false
	}
	ts := raw.EventTime
	if ts <= 0 {
		ts = raw.Timestamp
	}
	if ts <= 0 {
		ts = time.Now().UnixMilli()
	}
	quoted := ""
	if raw.QuotedMessage != nil {
		quoted = raw.QuotedMessage.MessageID
	}
	return model.IMEvent{
		IdempotencyKey:  fmt.Sprintf("%s:%s:%s", d.channelID, raw.ConversationID, raw.MessageID),
		ChannelID:       d.channelID,
		ChatID:          raw.ConversationID,
		MessageID:       raw.MessageID,
		QuotedMessageID: quoted,
		Sender:          model.Sender{UserID: raw.SenderOpenDingTalkID, Name: raw.Sender},
		TriggerText:     raw.Content,
		ReceivedAt:      ts,
	}, true
}

func (d *DingTalkAdapter) FetchContext(ctx context.Context, p FetchContextParams) ([]model.ContextMessage, error) {
	limit := p.BeforeLimit
	if limit <= 0 {
		limit = 10
	}
	anchorRFC := time.UnixMilli(p.AnchorTimeMs).Format(time.RFC3339)

	var beforeArgs []string
	if p.ThreadID != "" {
		beforeArgs = d.withProfile("chat", "+thread-replies", "--group", p.ChatID, "--thread-id", p.ThreadID, "--limit", strconv.Itoa(limit), "-f", "json")
	} else {
		beforeArgs = d.withProfile("chat", "+chat-messages", "--group", p.ChatID, "--time", anchorRFC, "--direction", "older", "--limit", strconv.Itoa(limit), "--no-reactions", "-f", "json")
	}
	res, err := d.runner.Run(ctx, cliexec.RunSpec{Bin: d.bin, Args: beforeArgs, Timeout: 15 * time.Second})
	if err != nil {
		return nil, err
	}
	msgs := parseGenericContextMessages(res.Stdout, false)

	// Fetch follow-up messages from the same sender during the debounce window (even without @me).
	if p.AfterUntilMs > p.AnchorTimeMs && p.FollowSenderID != "" {
		endRFC := time.UnixMilli(p.AfterUntilMs).Format(time.RFC3339)
		followArgs := d.withProfile("chat", "+chat-messages", "--group", p.ChatID,
			"--start", anchorRFC, "--end", endRFC, "--order", "asc",
			"--sender", p.FollowSenderID, "--no-reactions", "-f", "json")
		if fres, ferr := d.runner.Run(ctx, cliexec.RunSpec{Bin: d.bin, Args: followArgs, Timeout: 15 * time.Second}); ferr == nil {
			seen := make(map[string]bool, len(msgs)+1)
			seen[p.AnchorMessageID] = true
			for _, m := range msgs {
				seen[m.MessageID] = true
			}
			for _, fm := range parseGenericContextMessages(fres.Stdout, true) {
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

func (d *DingTalkAdapter) ListMentionsSince(ctx context.Context, chatID string, sinceMs int64) ([]model.IMEvent, error) {
	res, err := d.runner.Run(ctx, cliexec.RunSpec{
		Bin:     d.bin,
		Args:    d.withProfile("chat", "+at-me", "--group", chatID, "--days", "1", "--page-all", "--no-reactions", "-f", "json"),
		Timeout: 20 * time.Second,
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
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		ts := parseFlexibleTimestampMs(m["createTime"], m["create_time"], m["timestamp"], m["event_time"])
		if ts > 0 && ts < sinceMs {
			continue
		}
		msgID := firstStr(m, "openMessageId", "messageId", "message_id", "id")
		if msgID == "" {
			continue
		}
		out = append(out, model.IMEvent{
			IdempotencyKey: fmt.Sprintf("%s:%s:%s", d.channelID, chatID, msgID),
			ChannelID:      d.channelID,
			ChatID:         chatID,
			ChatName:       firstStr(m, "conversationTitle", "chatName", "groupName"),
			ThreadID:       firstStr(m, "threadId", "thread_id"),
			MessageID:      msgID,
			Sender: model.Sender{
				UserID: firstStr(m, "senderOpenDingTalkId", "sender_open_dingtalk_id", "senderId"),
				Name:   firstStr(m, "senderName", "sender"),
			},
			TriggerText: firstStr(m, "content", "text"),
			ReceivedAt:  ts,
		})
	}
	return out, nil
}

func (d *DingTalkAdapter) SendMessage(ctx context.Context, p SendParams) SendResult {
	if rej := validateApproval(p); rej != nil {
		return *rej
	}
	args := d.withProfile(
		"chat", "+messages-reply",
		"--message-id", p.ReplyToMessageID,
		"--body-stdin", "--content", "-",
		"--as", "user",
		"--uuid", p.Approval.DraftID,
		"--wait-delivery",
		fmt.Sprintf("--ai-tag=%v", d.aiTag),
		"--yes", "-f", "json",
	)
	if p.ChatID != "" {
		args = append(args, "--group", p.ChatID)
	}
	if p.ThreadID != "" {
		args = append(args, "--reply-in-thread", "--thread-id", p.ThreadID)
	}

	res, err := d.runner.Run(ctx, cliexec.RunSpec{
		Bin:     d.bin,
		Args:    args,
		Stdin:   []byte(p.Text),
		Timeout: 30 * time.Second,
	})
	if res.TimedOut {
		return SendResult{Status: DeliveryUnknown, ErrReason: "SEND_TIMEOUT"}
	}
	if err != nil {
		// If CLI reports unknown delivery status in stdout/stderr, do not treat as safely rejected.
		combined := strings.ToLower(string(res.Stdout) + " " + string(res.Stderr))
		if strings.Contains(combined, "unknown") {
			return SendResult{Status: DeliveryUnknown, ErrReason: err.Error()}
		}
		return SendResult{Status: DeliveryRejected, ErrReason: err.Error()}
	}

	var parsed map[string]any
	_ = json.Unmarshal(res.Stdout, &parsed)
	deliveryStatus := strings.ToLower(firstStr(parsed, "deliveryStatus", "delivery_status"))
	if deliveryStatus == "unknown" || deliveryStatus == "pending" {
		return SendResult{Status: DeliveryUnknown, ErrReason: "DELIVERY_STATUS_" + strings.ToUpper(deliveryStatus)}
	}
	return SendResult{
		Status:    DeliveryConfirmed,
		MessageID: firstStr(parsed, "messageId", "message_id", "openMessageId"),
		SentAtMs:  time.Now().UnixMilli(),
	}
}

func (d *DingTalkAdapter) Health(ctx context.Context) model.HealthStatus {
	res, err := d.runner.Run(ctx, cliexec.RunSpec{
		Bin:     d.bin,
		Args:    d.withProfile("auth", "status", "-f", "json"),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		return model.HealthStatus{OK: false, Reason: "UNREACHABLE: " + err.Error()}
	}
	var st struct {
		Authenticated     bool   `json:"authenticated"`
		TokenValid        bool   `json:"token_valid"`
		RefreshTokenValid bool   `json:"refresh_token_valid"`
		RefreshExpiresAt  string `json:"refresh_expires_at"`
	}
	if err := json.Unmarshal(res.Stdout, &st); err != nil {
		return model.HealthStatus{OK: false, Reason: "PARSE_ERROR"}
	}
	if !st.Authenticated || !st.RefreshTokenValid {
		return model.HealthStatus{OK: false, Reason: "AUTH_EXPIRED"}
	}
	return model.HealthStatus{OK: true}
}

func parseGenericContextMessages(rawBytes []byte, isFollow bool) []model.ContextMessage {
	var root map[string]any
	if err := json.Unmarshal(rawBytes, &root); err != nil {
		var arr []any
		if json.Unmarshal(rawBytes, &arr) == nil {
			root = map[string]any{"items": arr}
		} else {
			return nil
		}
	}
	items := extractArray(root, "messages", "replies", "items", "data")
	var out []model.ContextMessage
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		text := firstStr(m, "content", "text", "body")
		if text == "" {
			continue
		}
		out = append(out, model.ContextMessage{
			MessageID: firstStr(m, "message_id", "messageId", "openMessageId", "id"),
			Sender: model.Sender{
				UserID: firstStr(m, "sender_id", "senderId", "sender_open_dingtalk_id", "senderOpenDingTalkId"),
				Name:   firstStr(m, "sender_name", "senderName", "sender"),
			},
			Text:      text,
			CreatedAt: parseFlexibleTimestampMs(m["create_time"], m["createTime"], m["created_at"], m["timestamp"]),
			IsFollow:  isFollow,
		})
	}
	return out
}

func extractArray(m map[string]any, keys ...string) []any {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if arr, ok := v.([]any); ok {
				return arr
			}
			if sub, ok := v.(map[string]any); ok {
				for _, sk := range []string{"items", "messages", "replies", "list"} {
					if arr, ok := sub[sk].([]any); ok {
						return arr
					}
				}
			}
		}
	}
	return nil
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

func parseFlexibleTimestampMs(vals ...any) int64 {
	for _, v := range vals {
		switch t := v.(type) {
		case float64:
			if t > 0 {
				if t < 1e12 {
					return int64(t) * 1000
				}
				return int64(t)
			}
		case string:
			s := strings.TrimSpace(t)
			if s == "" {
				continue
			}
			if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
				if n < 1e12 {
					return n * 1000
				}
				return n
			}
			for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
				if parsed, err := time.Parse(layout, s); err == nil {
					return parsed.UnixMilli()
				}
			}
		}
	}
	return 0
}
