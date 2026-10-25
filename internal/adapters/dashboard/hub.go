// Package dashboard serves a single-page web dashboard for the
// voice-control-loop and brokers events from the monitor, gate, and
// Atlas session over Server-Sent Events.
package dashboard

import (
	"sync"
	"time"

	"voice-control-loop/internal/ports"
)

// Event is the single envelope sent over SSE. The Kind field is the
// discriminator; the JS client switches on it. Fields that are empty
// for a given kind are omitted from the JSON.
type Event struct {
	Kind    string         `json:"kind"`
	State   string         `json:"state,omitempty"`
	Source  string         `json:"source,omitempty"`
	Level   string         `json:"level,omitempty"`
	Tool    string         `json:"tool,omitempty"`
	Args    map[string]any `json:"args,omitempty"`
	Text    string         `json:"text,omitempty"`
	Message string         `json:"message,omitempty"`
	TS      time.Time      `json:"ts"`
}

// Hub is a tiny pub/sub broker. Publishers call Publish; each
// subscriber gets its own buffered channel. Slow subscribers are
// dropped (per-event) rather than blocking the publisher, so one stuck
// browser tab cannot stall monitor or gate events.
type Hub struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}
}

// NewHub returns an empty Hub.
func NewHub() *Hub {
	return &Hub{subs: make(map[chan Event]struct{})}
}

// Subscribe returns a receive-only channel of events and a cancel
// function. Cancel is safe to call multiple times.
func (h *Hub) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			h.mu.Lock()
			if _, ok := h.subs[ch]; ok {
				delete(h.subs, ch)
				close(ch)
			}
			h.mu.Unlock()
		})
	}
	return ch, cancel
}

// Publish broadcasts an event to all current subscribers. If a
// subscriber's buffer is full, that event is dropped for that
// subscriber (never blocks the publisher).
func (h *Hub) Publish(e Event) {
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
		}
	}
}

// SubscriberCount returns the number of active subscribers. Primarily
// useful in tests.
func (h *Hub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

var _ ports.Notifier = (*Hub)(nil)

// Notify makes the hub a Notifier adapter: each domain notification is
// mapped onto the SSE envelope and broadcast. Notification kinds share
// their string values with the wire discriminators, so the browser
// client is unchanged. Raw health notifications are for in-process
// observers only and are not sent to the browser.
func (h *Hub) Notify(n ports.Notification) {
	if n.Kind == ports.NoteHealth {
		return
	}
	h.Publish(Event{
		Kind:    string(n.Kind),
		State:   n.State,
		Source:  n.Source,
		Level:   n.Level,
		Tool:    n.Tool,
		Args:    n.Args,
		Text:    n.Text,
		Message: n.Message,
		TS:      n.When,
	})
}
