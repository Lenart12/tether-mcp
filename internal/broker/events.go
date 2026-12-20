package broker

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Lenart12/tether-mcp/internal/protocol"
)

const (
	maxQueuedEventsPerSession = 200
	sseSubscriberBuffer       = 64
)

// EventHub manages per-session in-memory event queues, in-flight tool tracking, and per-user SSE streams.
type EventHub struct {
	mu          sync.Mutex
	queues      map[string][]protocol.SessionEvent // sessionID -> pending events
	notify      map[string]chan struct{}           // sessionID -> broadcast channel closed & replaced on Enqueue
	closed      map[string]struct{}                // sessionIDs cleared via Clear()
	inFlight    map[string]int                     // sessionID -> active tool calls count
	subscribers map[string]map[chan protocol.UIStreamEvent]struct{}
	onIdleAlert func(userID, sessionID, title, body string)
}

// SetIdleAlertHandler registers an optional callback invoked when an idle_alert fires.
func (h *EventHub) SetIdleAlertHandler(fn func(userID, sessionID, title, body string)) {
	h.mu.Lock()
	h.onIdleAlert = fn
	h.mu.Unlock()
}

// NewEventHub creates a new EventHub.
func NewEventHub() *EventHub {
	return &EventHub{
		queues:      make(map[string][]protocol.SessionEvent),
		notify:      make(map[string]chan struct{}),
		closed:      make(map[string]struct{}),
		inFlight:    make(map[string]int),
		subscribers: make(map[string]map[chan protocol.UIStreamEvent]struct{}),
	}
}

// BeginToolCall marks a tool call as in-flight for sessionID.
func (h *EventHub) BeginToolCall(sessionID string) {
	if sessionID == "" {
		return
	}
	h.mu.Lock()
	h.inFlight[sessionID]++
	h.mu.Unlock()
}

// HasInFlight reports whether any tool call is currently executing for sessionID.
func (h *EventHub) HasInFlight(sessionID string) bool {
	if sessionID == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.inFlight[sessionID] > 0
}

// EndToolCall decrements the in-flight counter for sessionID. If this was the last in-flight
// tool call and events arrived while it was finishing, an idle_alert is emitted immediately.
func (h *EventHub) EndToolCall(sessionID string) {
	if sessionID == "" {
		return
	}
	h.mu.Lock()
	var (
		emitAlert    bool
		pendingCount int
		latest       protocol.SessionEvent
		cb           func(userID, sessionID, title, body string)
	)
	if h.inFlight[sessionID] > 1 {
		h.inFlight[sessionID]--
	} else {
		delete(h.inFlight, sessionID)
		if q := h.queues[sessionID]; len(q) > 0 {
			emitAlert = true
			pendingCount = len(q)
			latest = q[len(q)-1]
			cb = h.onIdleAlert
		}
	}
	h.mu.Unlock()

	if emitAlert && latest.UserID != "" {
		prompt := protocol.CheckEventsPrompt(sessionID, pendingCount)
		h.Publish(latest.UserID, protocol.UIStreamEvent{
			Type:      "idle_alert",
			SessionID: sessionID,
			Payload: map[string]any{
				"session_id":    sessionID,
				"pending_count": pendingCount,
				"latest_event":  latest,
				"prompt":        prompt,
			},
			Timestamp: time.Now().UTC(),
		})
		if cb != nil {
			go cb(latest.UserID, sessionID, idleAlertTitle(pendingCount), latest.Title)
		}
	}
}

func idleAlertTitle(n int) string {
	if n == 1 {
		return "Gemini has 1 update waiting"
	}
	return fmt.Sprintf("Gemini has %d updates waiting", n)
}

// Enqueue appends an event to the session's in-memory queue and notifies connected UI streams.
// If the session is currently idle (no tool call in flight), it also publishes an idle_alert UI event.
func (h *EventHub) Enqueue(ev protocol.SessionEvent) protocol.SessionEvent {
	if ev.ID == "" {
		ev.ID = "evt_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = time.Now().UTC()
	}

	h.mu.Lock()
	delete(h.closed, ev.SessionID)
	q := append(h.queues[ev.SessionID], ev)
	if len(q) > maxQueuedEventsPerSession {
		q = q[len(q)-maxQueuedEventsPerSession:]
	}
	h.queues[ev.SessionID] = q
	if ch, ok := h.notify[ev.SessionID]; ok {
		close(ch)
		delete(h.notify, ev.SessionID)
	}
	idle := h.inFlight[ev.SessionID] == 0
	pendingCount := len(q)
	h.mu.Unlock()

	if ev.UserID != "" {
		h.Publish(ev.UserID, protocol.UIStreamEvent{
			Type:      "session_event",
			SessionID: ev.SessionID,
			Payload:   ev,
			Timestamp: ev.CreatedAt,
		})
		if idle {
			prompt := protocol.CheckEventsPrompt(ev.SessionID, pendingCount)
			h.Publish(ev.UserID, protocol.UIStreamEvent{
				Type:      "idle_alert",
				SessionID: ev.SessionID,
				Payload: map[string]any{
					"session_id":    ev.SessionID,
					"pending_count": pendingCount,
					"latest_event":  ev,
					"prompt":        prompt,
				},
				Timestamp: ev.CreatedAt,
			})
			h.mu.Lock()
			cb := h.onIdleAlert
			h.mu.Unlock()
			if cb != nil {
				go cb(ev.UserID, ev.SessionID, idleAlertTitle(pendingCount), ev.Title)
			}
		}
	}

	return ev
}

// Drain atomically removes and returns all queued events for sessionID.
func (h *EventHub) Drain(sessionID string) []protocol.SessionEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := h.queues[sessionID]
	if len(q) == 0 {
		return nil
	}
	delete(h.queues, sessionID)
	return q
}

// Peek returns a copy of currently queued events for sessionID without draining them.
func (h *EventHub) Peek(sessionID string) []protocol.SessionEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	q := h.queues[sessionID]
	if len(q) == 0 {
		return nil
	}
	cp := make([]protocol.SessionEvent, len(q))
	copy(cp, q)
	return cp
}

// WaitAndDrain waits up to wait for at least one event to arrive for sessionID, coalesces
// bursty arrivals for idle, and drains the queue. It reports timedOut=true when wait > 0
// elapsed with no events. If ctx is cancelled concurrently after draining, events are re-queued
// at the front so client timeouts never drop events.
func (h *EventHub) WaitAndDrain(ctx context.Context, sessionID string, wait, idle time.Duration) ([]protocol.SessionEvent, bool) {
	if wait <= 0 {
		return h.Drain(sessionID), false
	}

	deadline := time.Now().Add(wait)
	var deadlineTimer *time.Timer
	defer func() {
		if deadlineTimer != nil {
			deadlineTimer.Stop()
		}
	}()

	for {
		h.mu.Lock()
		if _, isClosed := h.closed[sessionID]; isClosed {
			h.mu.Unlock()
			return nil, false
		}
		hasEvents := len(h.queues[sessionID]) > 0
		if !hasEvents {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				h.mu.Unlock()
				return nil, true
			}
			ch := h.notify[sessionID]
			if ch == nil {
				ch = make(chan struct{})
				h.notify[sessionID] = ch
			}
			h.mu.Unlock()

			if deadlineTimer == nil {
				deadlineTimer = time.NewTimer(remaining)
			}

			select {
			case <-ch:
				// Loop to verify events are still present (a parallel piggyback call may have drained them).
				continue
			case <-deadlineTimer.C:
				return h.drainOrRequeue(ctx, sessionID, true)
			case <-ctx.Done():
				return nil, false
			}
		}
		h.mu.Unlock()

		if idle > 0 {
			coalesce := idle
			if remaining := time.Until(deadline); remaining < coalesce {
				coalesce = remaining
			}
			if coalesce > 0 {
				t := time.NewTimer(coalesce)
				select {
				case <-t.C:
				case <-ctx.Done():
					t.Stop()
					return nil, false
				}
			}
		}

		evs, timedOut := h.drainOrRequeue(ctx, sessionID, false)
		if len(evs) > 0 || ctx.Err() != nil {
			return evs, timedOut
		}
		// Queue was drained concurrently during the coalesce window; keep waiting until deadline.
		if !time.Now().Before(deadline) {
			return nil, true
		}
	}
}

func (h *EventHub) drainOrRequeue(ctx context.Context, sessionID string, timedOutIfEmpty bool) ([]protocol.SessionEvent, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ctx.Err() != nil {
		return nil, false
	}
	q := h.queues[sessionID]
	if len(q) == 0 {
		return nil, timedOutIfEmpty
	}
	delete(h.queues, sessionID)
	return q, false
}

// Requeue prepends events back onto the front of sessionID's queue (used when a caller
// discovers its context was canceled after WaitAndDrain already drained events).
func (h *EventHub) Requeue(sessionID string, events []protocol.SessionEvent) {
	if sessionID == "" || len(events) == 0 {
		return
	}
	h.mu.Lock()
	if _, isClosed := h.closed[sessionID]; !isClosed {
		h.prependLocked(sessionID, events)
	}
	h.mu.Unlock()
}

func (h *EventHub) prependLocked(sessionID string, events []protocol.SessionEvent) {
	if len(events) == 0 {
		return
	}
	combined := make([]protocol.SessionEvent, 0, len(events)+len(h.queues[sessionID]))
	combined = append(combined, events...)
	combined = append(combined, h.queues[sessionID]...)
	if len(combined) > maxQueuedEventsPerSession {
		combined = combined[len(combined)-maxQueuedEventsPerSession:]
	}
	h.queues[sessionID] = combined
}

// Clear removes any pending events for sessionID (e.g., when a session is closed)
// and wakes any active WaitAndDrain caller so it returns immediately.
func (h *EventHub) Clear(sessionID string) {
	h.mu.Lock()
	h.closed[sessionID] = struct{}{}
	delete(h.queues, sessionID)
	if ch, ok := h.notify[sessionID]; ok {
		close(ch)
		delete(h.notify, sessionID)
	}
	delete(h.inFlight, sessionID)
	h.mu.Unlock()
}

// Subscribe registers an SSE subscriber channel for userID and returns the channel plus an unsubscribe func.
func (h *EventHub) Subscribe(userID string) (<-chan protocol.UIStreamEvent, func()) {
	ch := make(chan protocol.UIStreamEvent, sseSubscriberBuffer)
	h.mu.Lock()
	if h.subscribers[userID] == nil {
		h.subscribers[userID] = make(map[chan protocol.UIStreamEvent]struct{})
	}
	h.subscribers[userID][ch] = struct{}{}
	h.mu.Unlock()

	unsub := func() {
		h.mu.Lock()
		if subs, ok := h.subscribers[userID]; ok {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(h.subscribers, userID)
			}
		}
		h.mu.Unlock()
	}
	return ch, unsub
}

// Publish broadcasts a UIStreamEvent to all connected UI clients of userID (non-blocking).
func (h *EventHub) Publish(userID string, ev protocol.UIStreamEvent) {
	if userID == "" {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	h.mu.Lock()
	subs := h.subscribers[userID]
	chans := make([]chan protocol.UIStreamEvent, 0, len(subs))
	for ch := range subs {
		chans = append(chans, ch)
	}
	h.mu.Unlock()

	for _, ch := range chans {
		select {
		case ch <- ev:
		default:
			// Drop oldest queued event so busy streams always preserve the latest state transition.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

// FormatPiggybackEvents formats drained async events to append to an MCP tool response.
func FormatPiggybackEvents(events []protocol.SessionEvent) string {
	if len(events) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n--- Queued Session Events (%d) ---", len(events))
	for _, ev := range events {
		fmt.Fprintf(&b, "\n[%s | %s] %s", ev.CreatedAt.Format(time.RFC3339), ev.Kind, ev.Title)
		if strings.TrimSpace(ev.Body) != "" {
			fmt.Fprintf(&b, "\n%s", strings.TrimSpace(ev.Body))
		}
	}
	return b.String()
}
