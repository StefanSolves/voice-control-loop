package agent

import (
	"sync"
	"time"
)

// WakeWindow implements a "wake then converse" interaction model.
// When the operator addresses Atlas by name, the gate opens (or
// refreshes) a short window during which follow-ups and confirmations
// are accepted WITHOUT repeating the name. Outside the window the name
// is required again to re-engage.
//
// The window is refreshed on every exchange (user utterance, Atlas
// utterance, tool run) so an active conversation stays live.
//
// Zero value is NOT valid; use NewWakeWindow.
type WakeWindow struct {
	duration time.Duration
	now      func() time.Time

	mu         sync.Mutex
	activeTill time.Time
}

// WakeOption configures a WakeWindow at construction time.
type WakeOption func(*WakeWindow)

// WithWakeClock overrides the time source. Primarily for tests.
func WithWakeClock(fn func() time.Time) WakeOption {
	return func(w *WakeWindow) { w.now = fn }
}

// NewWakeWindow returns an inactive window with the given duration.
// Typical demo value is 25 seconds.
func NewWakeWindow(duration time.Duration, opts ...WakeOption) *WakeWindow {
	w := &WakeWindow{duration: duration, now: time.Now}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// Refresh opens the window if it was closed, or extends it if it was
// open. The new deadline is now + duration.
func (w *WakeWindow) Refresh() {
	w.mu.Lock()
	w.activeTill = w.now().Add(w.duration)
	w.mu.Unlock()
}

// Active reports whether the window is currently open.
func (w *WakeWindow) Active() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.activeTill.IsZero() {
		return false
	}
	return w.now().Before(w.activeTill)
}

// Close immediately shuts the window. Primarily useful in tests; the
// normal lifecycle is a timed close via Active returning false.
func (w *WakeWindow) Close() {
	w.mu.Lock()
	w.activeTill = time.Time{}
	w.mu.Unlock()
}
