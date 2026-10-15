// Package state holds the single authoritative "current stream state"
// that the dashboard status tile, the stats tool, and Atlas all read
// from. Both the monitor's automatic transitions (anomaly, self-heal)
// and operator overrides (setStatus) write to it. Last writer wins, so
// an operator override takes precedence until the next monitor event
// arrives.
//
// This exists because setStatus used to be a stub that did not touch
// any real state; the tile and the stats tool continued to report the
// monitor's view and Atlas kept repeating the stale value.
package state

import (
	"sync"
	"time"
)

// Snapshot is a point-in-time view of the store.
type Snapshot struct {
	State     string    // e.g. "healthy", "degraded", "self-healed", or operator-chosen "standby" / "live" / "incident"
	Source    string    // "monitor" | "operator" | "initial"
	Detail    string    // optional human-readable context (anomaly message, etc.)
	ChangedAt time.Time // when this snapshot was recorded
}

// Store is safe for concurrent use. Subscribers are called
// synchronously on Set, outside the store lock. Subscriber callbacks
// must not block for long.
type Store struct {
	now func() time.Time

	mu     sync.Mutex
	snap   Snapshot
	subs   map[int]func(Snapshot)
	nextID int
}

// Option configures a Store at construction time.
type Option func(*Store)

// WithClock overrides the time source. Primarily useful in tests.
func WithClock(now func() time.Time) Option {
	return func(s *Store) { s.now = now }
}

// New constructs a Store with the given initial state and source
// "initial". The initial ChangedAt uses the configured clock.
func New(initial string, opts ...Option) *Store {
	s := &Store{now: time.Now, subs: make(map[int]func(Snapshot))}
	for _, opt := range opts {
		opt(s)
	}
	s.snap = Snapshot{
		State:     initial,
		Source:    "initial",
		ChangedAt: s.now(),
	}
	return s
}

// Get returns the current snapshot.
func (s *Store) Get() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// Set records a new state. Subscribers are notified synchronously
// before Set returns. Returns the new snapshot.
func (s *Store) Set(state, source, detail string) Snapshot {
	s.mu.Lock()
	s.snap = Snapshot{
		State:     state,
		Source:    source,
		Detail:    detail,
		ChangedAt: s.now(),
	}
	snap := s.snap
	cbs := make([]func(Snapshot), 0, len(s.subs))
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
func (s *Store) Subscribe(cb func(Snapshot)) func() {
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
