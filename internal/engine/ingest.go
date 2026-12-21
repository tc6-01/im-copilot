package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"im-copilot/internal/channel"
	"im-copilot/internal/model"
)

func (e *Engine) listenChannel(ctx context.Context, channelID string, adapter channel.Adapter) {
	evCh := make(chan model.IMEvent, 64)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-evCh:
				e.HandleEvent(ctx, ev)
			}
		}
	}()

	backoff := time.Second
	first := true
	for {
		if ctx.Err() != nil {
			return
		}
		if !first {
			e.catchUpChannel(ctx, channelID)
		}
		first = false

		started := time.Now()
		err := adapter.SubscribeEvents(ctx, evCh)
		if ctx.Err() != nil {
			return
		}
		e.logger.Warn("channel stream stopped, reconnecting", "channel_id", channelID, "err", err, "backoff", backoff)
		if time.Since(started) > 2*time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
		}
	}
}

func (e *Engine) catchUpChannel(ctx context.Context, channelID string) {
	adapter, ok := e.channels[channelID]
	if !ok {
		return
	}
	cp, has := e.store.GetCheckpoint(channelID)
	if !has || cp.LastEventAtMs <= 0 {
		return
	}
	now := time.Now().UnixMilli()
	since := cp.LastEventAtMs - 60_000
	if minSince := now - 24*3600*1000; since < minSince {
		since = minSince
	}
	for _, chatID := range e.cfg.WhitelistedChats(channelID) {
		events, err := adapter.ListMentionsSince(ctx, chatID, since)
		if err != nil {
			e.logger.Warn("catch-up list mentions failed", "channel_id", channelID, "chat_id", chatID, "err", err)
			continue
		}
		for _, ev := range events {
			e.HandleEvent(ctx, ev)
		}
	}
}

// HandleEvent ingests a single normalized IMEvent (also callable directly in tests).

func (e *Engine) HandleEvent(ctx context.Context, ev model.IMEvent) {
	if ev.IdempotencyKey == "" {
		ev.IdempotencyKey = fmt.Sprintf("%s:%s:%s", ev.ChannelID, ev.ChatID, ev.MessageID)
	}
	if e.store.IsOutboundEcho(ev.ChannelID, ev.MessageID) {
		return
	}

	e.selfMu.RLock()
	selfID := e.selfIDs[ev.ChannelID]
	e.selfMu.RUnlock()

	filterOutcome := "accepted"
	routeName := ""
	if selfID != "" && ev.Sender.UserID == selfID {
		filterOutcome = "filtered_self"
	} else if r, ok := e.cfg.MatchRoute(ev.ChannelID, ev.ChatID); !ok {
		filterOutcome = "filtered_non_whitelist"
	} else {
		routeName = r.Name
	}

	// Only enrich whitelist-accepted events to avoid unnecessary CLI calls.
	if filterOutcome == "accepted" {
		if ch, ok := e.channels[ev.ChannelID]; ok {
			if ev.ChatName == "" {
				if cached := e.store.GetCachedChatName(ev.ChannelID, ev.ChatID); cached != "" {
					ev.ChatName = cached
				} else if resolved := ch.ResolveChatName(ctx, ev.ChatID); resolved != "" {
					ev.ChatName = resolved
					e.store.CacheChatName(ev.ChannelID, ev.ChatID, resolved)
				}
			} else {
				e.store.CacheChatName(ev.ChannelID, ev.ChatID, ev.ChatName)
			}
			attachDir := filepath.Join(e.dataDir, "attachments", ev.MessageID)
			ch.EnrichEvent(ctx, &ev, attachDir)
		}
	}

	windowMs := int64(e.cfg.Defaults.DebounceWindowSec) * 1000
	maxWaitMs := int64(e.cfg.Defaults.DebounceMaxWaitSec) * 1000
	res, err := e.store.AcceptEvent(ev, filterOutcome, routeName, windowMs, maxWaitMs)
	if err != nil {
		e.logger.Error("accept event failed", "idempotency_key", ev.IdempotencyKey, "err", err)
		return
	}
	task := res.Task
	if res.Duplicate || task == nil {
		return
	}
	if res.Supplement {
		e.logger.Info("event attached as admission supplement", "task_id", task.ID, "message_id", ev.MessageID, "recheck", res.NeedsRecheck)
		if res.NeedsRecheck {
			e.enqueue(task.ID)
		}
		e.emit("task_upserted", task)
		e.emit("admission_updated", map[string]any{"task_id": task.ID})
		return
	}
	e.logger.Info("event accepted into task",
		"idempotency_key", ev.IdempotencyKey,
		"channel_id", ev.ChannelID,
		"chat_id", ev.ChatID,
		"task_id", task.ID,
		"state", task.State,
	)
	e.emit("task_upserted", task)
}
