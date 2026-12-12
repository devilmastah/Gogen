package tui

import (
	"context"
	"log"
	"sync"

	"gogen/internal/automation"
)

// automationHost owns the TUI's automation scheduler lifetime so the settings
// panel can start and stop it live. run_tui.go used to start it once at boot
// with no handle, which is why the automations toggle was excluded from the
// panel: flipping the workspace flag alone would have changed nothing until the
// next start.
//
// The host is safe to call with a nil receiver and with a nil ctx (tests build
// Models directly): Sync then does nothing, and the flag still lands in the
// shared workspace store.
type automationHost struct {
	mu  sync.Mutex
	ctx context.Context
	// stop cancels the running scheduler; nil while it is stopped.
	stop func()
	// start is the scheduler starter: production uses
	// automation.StartHostScheduler; tests inject a recorder.
	start func(ctx context.Context, enabled bool) func()
}

// newAutomationHost builds the host for one process run.
func newAutomationHost(ctx context.Context) *automationHost {
	return &automationHost{
		ctx: ctx,
		start: func(c context.Context, enabled bool) func() {
			return automation.StartHostScheduler(c, enabled, log.Printf)
		},
	}
}

// Sync starts the scheduler when enabled and stops it otherwise. Idempotent:
// repeated enables keep one scheduler, repeated disables keep it stopped.
func (h *automationHost) Sync(enabled bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.start == nil {
		return // not wired (a test host that only records flags)
	}
	if enabled {
		if h.stop != nil {
			return // already running
		}
		ctx := h.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		h.stop = h.start(ctx, true)
		return
	}
	if h.stop != nil {
		h.stop()
		h.stop = nil
	}
}

// Stop releases the scheduler (program teardown). Safe on a nil host.
func (h *automationHost) Stop() {
	if h == nil {
		return
	}
	h.Sync(false)
}
