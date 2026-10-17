// Package stats holds longitudinal counters that outlive any single
// monitor state transition: stream start time (uptime), a running
// segments-served counter that increments on a timer while the stream
// is reported healthy, the total incident count, and the time of the
// last incident. Snapshot() is what the read-only getStreamStats tool
// returns to Atlas, so he can report real figures and never make them up.
//
// State is a free-form string that the stats layer gets from an
// injected StateFn. In production that function is state.Store.Get, so
// both monitor transitions and operator overrides via setStatus flow
// through to the stats snapshot.
package stats

import (
	"context"
	"sync"
	"time"

	"voice-control-loop/internal/ports"
)

// StateHealthy is the one magic state string the segments-served
// ticker increments on. Any other value stops the counter until the
// state returns to healthy.
const StateHealthy = "healthy" // == ports.HealthHealthy.String()

// Snapshot is a point-in-time view of the stats counters. All fields
// are exported so the stats tool can marshal them directly.
type Snapshot struct {
	State          string     `json:"state"`
	StartedAt      time.Time  `json:"started_at"`
	UptimeSeconds  int64      `json:"uptime_seconds"`
	SegmentsServed int64      `json:"segments_served"`
	IncidentCount  int64      `json:"incident_count"`
	LastIncidentAt *time.Time `json:"last_incident_at,omitempty"`
}

// Options configures a new Stats. All fields are optional except
// StateFn; sensible defaults are applied in New.
type Options struct {
	// StateFn returns the current authoritative stream state as a
	// string (e.g. "healthy", "degraded", "self-healed", "standby",
	// "live"). Only "healthy" causes the segments-served counter to
	// advance. Required.
	StateFn func() string
	// TickEvery is how often Run increments the segments-served counter
	// while StateFn returns "healthy". Defaults to 1 second.
	TickEvery time.Duration
	// Now overrides the clock. Defaults to time.Now. Useful in tests.
	Now func() time.Time
}

// Stats is safe for concurrent use.
type Stats struct {
	mu             sync.Mutex
	startedAt      time.Time
	segmentsServed int64
	incidentCount  int64
	lastIncidentAt *time.Time

	stateFn   func() string
	tickEvery time.Duration
	now       func() time.Time
}

// New constructs a Stats with the given options.
func New(opts Options) *Stats {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	tick := opts.TickEvery
	if tick <= 0 {
		tick = time.Second
	}
	return &Stats{
		startedAt: nowFn(),
		stateFn:   opts.StateFn,
		tickEvery: tick,
		now:       nowFn,
	}
}

// Run blocks until ctx is cancelled, incrementing SegmentsServed on
// each tick where StateFn returns "healthy".
func (s *Stats) Run(ctx context.Context) {
	ticker := time.NewTicker(s.tickEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tickOnce()
		}
	}
}

func (s *Stats) tickOnce() {
	if s.stateFn == nil {
		return
	}
	if s.stateFn() != StateHealthy {
		return
	}
	s.mu.Lock()
	s.segmentsServed++
	s.mu.Unlock()
}

// RecordEvent updates the incident counters when an anomaly fires.
// Self-heal events are ignored (they are tracked by state transitions,
// not by the incident counter).
func (s *Stats) RecordEvent(e ports.HealthEvent) {
	if e.Kind != ports.HealthAnomaly {
		return
	}
	when := e.When
	if when.IsZero() {
		when = s.now()
	}
	s.mu.Lock()
	s.incidentCount++
	s.lastIncidentAt = &when
	s.mu.Unlock()
}

var _ ports.Notifier = (*Stats)(nil)

// Notify lets Stats observe the core as a Notifier: every raw health
// notification is recorded, everything else is ignored.
func (s *Stats) Notify(n ports.Notification) {
	if n.Kind == ports.NoteHealth && n.Health != nil {
		s.RecordEvent(*n.Health)
	}
}

// Snapshot returns a copy of the current counters. The returned
// LastIncidentAt pointer is a fresh allocation; mutating it does not
// affect the Stats state.
func (s *Stats) Snapshot() Snapshot {
	state := StateHealthy
	if s.stateFn != nil {
		state = s.stateFn()
	}
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()

	snap := Snapshot{
		State:          state,
		StartedAt:      s.startedAt,
		UptimeSeconds:  int64(now.Sub(s.startedAt).Seconds()),
		SegmentsServed: s.segmentsServed,
		IncidentCount:  s.incidentCount,
	}
	if s.lastIncidentAt != nil {
		li := *s.lastIncidentAt
		snap.LastIncidentAt = &li
	}
	return snap
}
