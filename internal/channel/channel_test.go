package channel

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"im-copilot/internal/cliexec"
	"im-copilot/internal/model"
)

func TestSendMessageRejectsInvalidOrTamperedApproval(t *testing.T) {
	d := NewDingTalk("dingtalk_main", map[string]string{"bin": "/nonexistent-dws"}, cliexec.New())

	// Missing approval
	res := d.SendMessage(context.Background(), SendParams{
		ChatID:           "cid_1",
		ReplyToMessageID: "msg_1",
		Text:             "hello",
	})
	if res.Status != DeliveryRejected || res.ErrReason != "INVALID_APPROVAL_RECORD" {
		t.Fatalf("expected rejection for missing approval, got %+v", res)
	}

	// Tampered text after approval
	res = d.SendMessage(context.Background(), SendParams{
		ChatID:           "cid_1",
		ReplyToMessageID: "msg_1",
		Text:             "tampered text",
		Approval: model.ApprovalRecord{
			DraftID:    "drf_1",
			ApprovedAt: time.Now().UnixMilli(),
			TextSha256: model.SHA256Hex("original text"),
		},
	})
	if res.Status != DeliveryRejected || res.ErrReason != "INVALID_APPROVAL_RECORD" {
		t.Fatalf("expected rejection for tampered text, got %+v", res)
	}
}

func TestParseFlattenedFeishuAndDingTalkEvents(t *testing.T) {
	f := NewFeishu("feishu_main", map[string]string{"self_open_id": "ou_me"}, cliexec.New())
	line := []byte(`{"chat_id":"oc_1","chat_type":"group","content":"@我 报507了","create_time":"1734560120000","message_id":"om_1","reply_to":"om_0","thread_id":"omt_9","sender_id":"ou_other","mentions":[{"id":"ou_me","name":"我"}]}`)
	ev, ok := f.parseEventLine(line, "ou_me")
	if !ok {
		t.Fatal("expected feishu flattened event parsed")
	}
	if ev.ThreadID != "omt_9" || ev.QuotedMessageID != "om_0" || ev.ReceivedAt != 1734560120000 {
		t.Fatalf("unexpected feishu event fields: %+v", ev)
	}

	// Non-mentioned event should be ignored
	ev2, ok2 := f.parseEventLine([]byte(`{"chat_id":"oc_1","chat_type":"group","content":"hello","message_id":"om_2","sender_id":"ou_other","mentions":[{"id":"ou_someone_else"}]}`), "ou_me")
	if ok2 {
		t.Fatalf("expected non-mentioned event dropped, got %+v", ev2)
	}

	d := NewDingTalk("dingtalk_main", nil, cliexec.New())
	dline := []byte(`{"conversation_id":"cid_1","message_id":"msg_9","sender":"张三","sender_open_dingtalk_id":"od_1","content":"@我 507","event_time":1734560123000}`)
	dev, dok := d.parseEventLine(dline)
	if !dok || dev.IdempotencyKey != "dingtalk_main:cid_1:msg_9" || dev.ReceivedAt != 1734560123000 {
		t.Fatalf("unexpected dingtalk event: %+v (ok=%v)", dev, dok)
	}
}

func TestDingTalkDeliveryUnknownStatus(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "dws")
	script := "#!/bin/sh\necho '{\"deliveryStatus\":\"unknown\"}'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := NewDingTalk("dingtalk_main", map[string]string{"bin": fakeBin}, cliexec.New())
	text := "测试回复"
	res := d.SendMessage(context.Background(), SendParams{
		ChatID:           "cid_1",
		ReplyToMessageID: "msg_1",
		Text:             text,
		Approval: model.ApprovalRecord{
			DraftID:    "drf_1",
			ApprovedAt: time.Now().UnixMilli(),
			TextSha256: model.SHA256Hex(text),
		},
	})
	if res.Status != DeliveryUnknown {
		t.Fatalf("expected DeliveryUnknown, got %+v", res)
	}
}
