package core

import (
	"sync"
	"time"
)

// Tracker tracks "has anything happened recently" so the periodic
// heartbeat can suppress itself when the operator and Atlas are
// mid-conversation. The heartbeat is a nudge for genuine idle; firing
// it while the user is talking cuts them off.
//
// Tracker is safe for concurrent use. Zero value is NOT valid; call NewTracker.
type Tracker struct {
	mu              sync.Mutex
	lastTouch       time.Time
	proposalPending bool
	now             func() time.Time
}

// TrackerOption configures a Tracker at construction time.
type TrackerOption func(*Tracker)

// WithTrackerClock overrides the time source. Primarily useful in tests.
func WithTrackerClock(fn func() time.Time) TrackerOption {
	return func(t *Tracker) { t.now = fn }
}

// New constructs a Tracker. A fresh tracker reports as "very idle"
// until the first Touch, so the first heartbeat tick is not suppressed.
func NewTracker(opts ...TrackerOption) *Tracker {
	t := &Tracker{now: time.Now}
	for _, opt := range opts {
		opt(t)
	}
	return t
}

// Touch records "something just happened" as of now.
func (t *Tracker) Touch() {
	t.mu.Lock()
	t.lastTouch = t.now()
	t.mu.Unlock()
}

// SetProposalPending marks whether the confirm gate has an unresolved
// proposal in flight. While pending, the heartbeat is unconditionally
// suppressed because interrupting the operator's confirm turn is worse
// than skipping a status update.
func (t *Tracker) SetProposalPending(pending bool) {
	t.mu.Lock()
	t.proposalPending = pending
	t.mu.Unlock()
}

// ProposalPending reports the latest value set via SetProposalPending.
func (t *Tracker) ProposalPending() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.proposalPending
}

// IdleFor returns how long since the last Touch. If Touch has never
// been called it returns a conservatively large value so a caller that
// treats "idle longer than X" as "safe to speak" gets a true result on
// the first tick after startup.
func (t *Tracker) IdleFor() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.lastTouch.IsZero() {
		return 24 * time.Hour
	}
	return t.now().Sub(t.lastTouch)
}

// ShouldSuppressHeartbeat is a convenience: true when a proposal is
// pending, or the last activity was within quietThreshold.
func (t *Tracker) ShouldSuppressHeartbeat(quietThreshold time.Duration) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.proposalPending {
		return true
	}
	if t.lastTouch.IsZero() {
		return false
	}
	return t.now().Sub(t.lastTouch) < quietThreshold
}
