package engine

import (
	"context"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"

	"im-copilot/internal/channel"
	"im-copilot/internal/config"
	"im-copilot/internal/executor"
	"im-copilot/internal/llm"
	"im-copilot/internal/model"
	"im-copilot/internal/notify"
	"im-copilot/internal/sanitize"
	"im-copilot/internal/sink"
	"im-copilot/internal/store"
)

type SSEEvent struct {
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}

type WarnConfirmationError struct {
	Hits []model.SanitizeHit `json:"hits"`
}

func New(
	cfg *config.Config,
	st *store.Store,
	chs map[string]channel.Adapter,
	execs map[string]executor.Plugin,
	sinks map[string]sink.ReportSink,
	llmClient llm.Client,
	scanner *sanitize.Scanner,
	notifier *notify.Notifier,
	dataDir string,
	logger *slog.Logger,
) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		cfg:       cfg,
		store:     st,
		channels:  chs,
		executors: execs,
		sinks:     sinks,
		llm:       llmClient,
		scanner:   scanner,
		notifier:  notifier,
		dataDir:   dataDir,
		logger:    logger,
		selfIDs:   make(map[string]string),
		workQueue: make(chan string, 128),
		sseSubs:   make(map[chan SSEEvent]struct{}),
	}
}

func (e *Engine) DataDir() string { return e.dataDir }

func (e *Engine) SubscribeSSE() (<-chan SSEEvent, func()) {
	ch := make(chan SSEEvent, 32)
	e.sseMu.Lock()
	e.sseSubs[ch] = struct{}{}
	e.sseMu.Unlock()
	return ch, func() {
		e.sseMu.Lock()
		delete(e.sseSubs, ch)
		e.sseMu.Unlock()
	}
}

func (e *Engine) emit(eventType string, payload any) {
	ev := SSEEvent{Type: eventType, Payload: payload}
	e.sseMu.Lock()
	defer e.sseMu.Unlock()
	for ch := range e.sseSubs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (e *Engine) Run(ctx context.Context) error {
	for id, ch := range e.channels {
		if selfID, err := ch.SelfUserID(ctx); err == nil && selfID != "" {
			e.selfMu.Lock()
			e.selfIDs[id] = selfID
			e.selfMu.Unlock()
		}
	}

	e.recoverOnStartup(ctx)

	g, gctx := errgroup.WithContext(ctx)

	// 4 fixed worker goroutines to prevent CLI/LLM spikes.
	for i := 0; i < 4; i++ {
		g.Go(func() error {
			e.workerLoop(gctx)
			return nil
		})
	}

	// Debounce window claimer (1s tick).
	g.Go(func() error {
		e.debounceLoop(gctx)
		return nil
	})

	// Slow tracker + admission supplement poller + draft reaper (5s tick, due-time driven).
	g.Go(func() error {
		e.trackerLoop(gctx)
		return nil
	})

	// Health inspector (10m tick).
	g.Go(func() error {
		e.healthLoop(gctx)
		return nil
	})

	// Channel stream listeners.
	for id, ch := range e.channels {
		cid, adapter := id, ch
		g.Go(func() error {
			e.listenChannel(gctx, cid, adapter)
			return nil
		})
	}

	return g.Wait()
}

func (e *Engine) recoverOnStartup(ctx context.Context) {
	// 1. Resume in-flight tasks.
	inFlight, err := e.store.ListTasksByStates(model.StateTriaging, model.StateAdmissionChecking, model.StateDispatching, model.StateRunning)
	if err == nil {
		for _, t := range inFlight {
			switch t.State {
			case model.StateAdmissionChecking:
				e.enqueue(t.ID)
			case model.StateTriaging, model.StateDispatching:
				if t.ExternalTaskID != "" {
					e.moveToTracking(ctx, t)
				} else {
					e.enqueue(t.ID)
				}
			case model.StateRunning:
				e.moveToTracking(ctx, t)
			}
		}
	}
	// 2. Catch up missed mentions since last checkpoint for each channel.
	for cid := range e.channels {
		e.catchUpChannel(ctx, cid)
	}
}

func (e *Engine) debounceLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.FlushReadyAggregations()
		}
	}
}

func (e *Engine) FlushReadyAggregations() {
	tasks, err := e.store.ClaimReadyAggregatingTasks(time.Now().UnixMilli())
	if err != nil {
		return
	}
	for _, t := range tasks {
		e.enqueue(t.ID)
	}
}

func (e *Engine) enqueue(taskID string) {
	select {
	case e.workQueue <- taskID:
	default:
		go func() { e.workQueue <- taskID }()
	}
}

func (e *Engine) workerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case taskID := <-e.workQueue:
			e.ProcessTask(ctx, taskID)
		}
	}
}

// ProcessTask runs triage, dispatch, fast polling, optional report publishing, and draft generation.

func (e *Engine) trackerLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second) // due-time driven; admission poll_interval_sec needs a finer tick than slow tracking
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.PollDueSlowTasks(ctx)
			e.PollAwaitingSupplements(ctx)
			if n, err := e.store.ExpireStaleDrafts(time.Now().UnixMilli()); err == nil && n > 0 {
				e.emit("draft_upserted", map[string]any{"expired": n})
			}
		}
	}
}

func (e *Engine) healthLoop(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			snap := e.HealthSnapshot(ctx)
			e.emit("health_changed", snap)
		}
	}
}

// Config exposes the loaded routing config (read-only) to the HTTP layer.
func (e *Engine) Config() *config.Config { return e.cfg }
