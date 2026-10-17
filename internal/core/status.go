package core

import (
	"sync"
	"time"
)

// StatusSnapshot is a point-in-time view of the store.
type StatusSnapshot struct {
	State     string    // e.g. "healthy", "degraded", "self-healed", or operator-chosen "standby" / "live" / "incident"
	Source    string    // "monitor" | "operator" | "initial"
	Detail    string    // optional human-readable context (anomaly message, etc.)
	ChangedAt time.Time // when this snapshot was recorded
}

// StatusStore holds the single authoritative "current state" that the
// dashboard status tile, the stats tool, and Atlas all read from. Both
// event-source transitions (anomaly, self-heal) and operator overrides
// (setStatus) write to it. Last writer wins, so an operator override
// takes precedence until the next health event arrives.
//
// StatusStore is safe for concurrent use. Subscribers are called
// synchronously on Set, outside the store lock. Subscriber callbacks
// must not block for long.
type StatusStore struct {
	now func() time.Time

	mu     sync.Mutex
	snap   StatusSnapshot
	subs   map[int]func(StatusSnapshot)
	nextID int
}

// StoreOption configures a StatusStore at construction time.
type StoreOption func(*StatusStore)

// WithStoreClock overrides the time source. Primarily useful in tests.
func WithStoreClock(now func() time.Time) StoreOption {
	return func(s *StatusStore) { s.now = now }
}

// New constructs a StatusStore with the given initial state and source
// "initial". The initial ChangedAt uses the configured clock.
func NewStatusStore(initial string, opts ...StoreOption) *StatusStore {
	s := &StatusStore{now: time.Now, subs: make(map[int]func(StatusSnapshot))}
	for _, opt := range opts {
		opt(s)
	}
	s.snap = StatusSnapshot{
		State:     initial,
		Source:    "initial",
		ChangedAt: s.now(),
	}
	return s
}

// Get returns the current snapshot.
func (s *StatusStore) Get() StatusSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// Set records a new state. Subscribers are notified synchronously
// before Set returns. Returns the new snapshot.
func (s *StatusStore) Set(state, source, detail string) StatusSnapshot {
	s.mu.Lock()
	s.snap = StatusSnapshot{
		State:     state,
		Source:    source,
		Detail:    detail,
		ChangedAt: s.now(),
	}
	snap := s.snap
	cbs := make([]func(StatusSnapshot), 0, len(s.subs))
	for _, cb := range s.subs {
		cbs = append(cbs, cb)
	}
	s.mu.Unlock()

	for _, cb := range cbs {
		cb(snap)
	}
	return snap
}

// Subscribe registers cb to receive every snapshot produced by Set.
// Returns an unsubscribe function that is idempotent.
func (s *StatusStore) Subscribe(cb func(StatusSnapshot)) func() {
	s.mu.Lock()
	id := s.nextID
	s.nextID++
	s.subs[id] = cb
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.subs, id)
			s.mu.Unlock()
		})
	}
}
