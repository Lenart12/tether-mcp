package sandbox

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Lenart12/tether-mcp/internal/protocol"
	"github.com/Lenart12/tether-mcp/internal/store"
)

// Reaper periodically removes idle ephemeral sandbox containers and marks their sessions reaped.
type Reaper struct {
	store    *store.Store
	runtime  Runtime
	idleTTL  time.Duration
	interval time.Duration
	logger   *slog.Logger
	mu       sync.Mutex
	onReaped func(protocol.SessionInfo)
	isBusy   func(sessionID string) bool
}

// SetOnReaped registers a callback invoked whenever an idle session is reaped.
func (r *Reaper) SetOnReaped(fn func(protocol.SessionInfo)) {
	r.mu.Lock()
	r.onReaped = fn
	r.mu.Unlock()
}

// SetBusyCheck registers a predicate that returns true if a session has in-flight calls or running tasks.
func (r *Reaper) SetBusyCheck(fn func(sessionID string) bool) {
	r.mu.Lock()
	r.isBusy = fn
	r.mu.Unlock()
}

// NewReaper creates a new idle sandbox reaper.
func NewReaper(st *store.Store, rt Runtime, idleTTL, interval time.Duration, logger *slog.Logger) *Reaper {
	if logger == nil {
		logger = slog.Default()
	}
	if idleTTL <= 0 {
		idleTTL = 30 * time.Minute
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &Reaper{
		store:    st,
		runtime:  rt,
		idleTTL:  idleTTL,
		interval: interval,
		logger:   logger,
	}
}

// Run loops until ctx is canceled, calling ReapOnce on each tick.
func (r *Reaper) Run(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := r.ReapOnce(ctx); err != nil {
				r.logger.Error("sandbox reaper tick failed", "err", err)
			} else if n > 0 {
				r.logger.Info("reaped idle sandboxes", "count", n)
			}
		}
	}
}

// ReapOnce finds and removes all idle active sandbox sessions older than idleTTL.
func (r *Reaper) ReapOnce(ctx context.Context) (int, error) {
	cutoff := time.Now().UTC().Add(-r.idleTTL)
	idleSessions, err := r.store.ListIdleSandboxSessions(ctx, cutoff)
	if err != nil {
		return 0, err
	}

	r.mu.Lock()
	onReaped := r.onReaped
	isBusy := r.isBusy
	r.mu.Unlock()

	type taskChecker interface {
		HasRunningTasks(sessionID string) bool
	}

	reaped := 0
	for _, sess := range idleSessions {
		if isBusy != nil && isBusy(sess.ID) {
			_ = r.store.TouchSession(ctx, sess.ID, time.Now().UTC())
			continue
		}
		if tc, ok := r.runtime.(taskChecker); ok && tc.HasRunningTasks(sess.ID) {
			_ = r.store.TouchSession(ctx, sess.ID, time.Now().UTC())
			continue
		}
		claimed, err := r.store.ClaimIdleSandboxSession(ctx, sess.ID, cutoff)
		if err != nil {
			r.logger.Warn("failed to claim idle session for reaping", "session_id", sess.ID, "err", err)
			continue
		}
		if !claimed {
			continue
		}

		r.runtime.StopSessionTasks(ctx, sess.ID)
		if n, err := r.store.CountOtherActiveSessionsOnContainer(ctx, sess.ContainerID, sess.ID); sess.ContainerID != "" && err == nil && n == 0 {
			if err := r.runtime.Remove(ctx, sess.ContainerID); err != nil {
				r.logger.Warn("failed to remove idle container", "session_id", sess.ID, "container_id", sess.ContainerID, "err", err)
				// Restore state back to active so a future tick can retry removal.
				_ = r.store.UpdateSessionState(ctx, sess.ID, "active")
				continue
			}
		}
		// Saved workspaces only sleep (the next tool call respawns the container); temporary ones expire.
		state := "reaped"
		if sess.Persistent {
			state = "sleeping"
		}
		if err := r.store.UpdateSessionState(ctx, sess.ID, state); err != nil {
			r.logger.Warn("failed to mark idle session", "session_id", sess.ID, "state", state, "err", err)
			continue
		}
		if onReaped != nil {
			sess.State = state
			onReaped(sess)
		}
		reaped++
	}
	return reaped, nil
}
