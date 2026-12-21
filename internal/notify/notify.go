package notify

import (
	"context"
	"os/exec"
	"runtime"
	"sync"
	"time"
)

type Notifier struct {
	enabled  bool
	mu       sync.Mutex
	lastSent map[string]time.Time
	cooldown time.Duration
}

func New(enabled bool) *Notifier {
	return &Notifier{
		enabled:  enabled && runtime.GOOS == "darwin",
		lastSent: make(map[string]time.Time),
		cooldown: 60 * time.Second,
	}
}

// Notify sends a macOS native notification, coalescing alerts for the same key within 60s.
func (n *Notifier) Notify(key, title, message string) {
	if !n.enabled {
		return
	}
	n.mu.Lock()
	if prev, ok := n.lastSent[key]; ok && time.Since(prev) < n.cooldown {
		n.mu.Unlock()
		return
	}
	n.lastSent[key] = time.Now()
	n.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Pass title and body via argv so arbitrary chat text can never inject AppleScript.
		script := `on run argv
display notification (item 2 of argv) with title (item 1 of argv)
end run`
		_ = exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script, title, message).Run()
	}()
}
