package stats

import (
	"testing"
	"time"

	"voice-control-loop/internal/ports"
)

type clock struct {
	t time.Time
}

func (c *clock) now() time.Time         { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newWithClock(stateFn func() string, c *clock) *Stats {
	return New(Options{
		StateFn: stateFn,
		Now:     c.now,
	})
}

func constState(state string) func() string {
	return func() string { return state }
}

func TestSnapshotInitialState(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	s := newWithClock(constState(StateHealthy), c)

	snap := s.Snapshot()
	if snap.State != StateHealthy {
		t.Errorf("initial state: want %q, got %q", StateHealthy, snap.State)
	}
	if snap.UptimeSeconds != 0 {
		t.Errorf("initial uptime: want 0, got %d", snap.UptimeSeconds)
	}
	if snap.SegmentsServed != 0 {
		t.Errorf("initial segments: want 0, got %d", snap.SegmentsServed)
	}
	if snap.IncidentCount != 0 {
		t.Errorf("initial incidents: want 0, got %d", snap.IncidentCount)
	}
	if snap.LastIncidentAt != nil {
		t.Errorf("initial lastIncident: want nil, got %v", snap.LastIncidentAt)
	}
}

func TestUptimeTracksClock(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	s := newWithClock(constState(StateHealthy), c)

	c.advance(30 * time.Second)
	if got := s.Snapshot().UptimeSeconds; got != 30 {
		t.Errorf("after 30s: want 30, got %d", got)
	}
	c.advance(2*time.Minute + 15*time.Second)
	if got := s.Snapshot().UptimeSeconds; got != 165 {
		t.Errorf("after 165s: want 165, got %d", got)
	}
}

func TestTickIncrementsOnlyWhileHealthy(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	current := StateHealthy
	s := newWithClock(func() string { return current }, c)

	s.tickOnce()
	s.tickOnce()
	s.tickOnce()
	if got := s.Snapshot().SegmentsServed; got != 3 {
		t.Fatalf("after 3 healthy ticks: want 3, got %d", got)
	}

	current = "degraded"
	s.tickOnce()
	s.tickOnce()
	if got := s.Snapshot().SegmentsServed; got != 3 {
		t.Fatalf("ticks while degraded should not count: want 3, got %d", got)
	}

	current = "self-healed"
	s.tickOnce()
	if got := s.Snapshot().SegmentsServed; got != 3 {
		t.Fatalf("ticks while self-healed should not count: want 3, got %d", got)
	}

	// Operator-set states also do not advance the counter.
	current = "standby"
	s.tickOnce()
	if got := s.Snapshot().SegmentsServed; got != 3 {
		t.Fatalf("ticks while operator-standby should not count: want 3, got %d", got)
	}

	current = StateHealthy
	s.tickOnce()
	if got := s.Snapshot().SegmentsServed; got != 4 {
		t.Fatalf("after returning to healthy: want 4, got %d", got)
	}
}

func TestRecordAnomalyBumpsIncidentAndTimestamp(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	s := newWithClock(constState(StateHealthy), c)

	first := c.t
	s.RecordEvent(ports.HealthEvent{Kind: ports.HealthAnomaly, When: first})

	snap := s.Snapshot()
	if snap.IncidentCount != 1 {
		t.Errorf("want 1 incident, got %d", snap.IncidentCount)
	}
	if snap.LastIncidentAt == nil || !snap.LastIncidentAt.Equal(first) {
		t.Errorf("lastIncidentAt: want %v, got %v", first, snap.LastIncidentAt)
	}

	c.advance(30 * time.Second)
	second := c.t
	s.RecordEvent(ports.HealthEvent{Kind: ports.HealthAnomaly, When: second})

	snap = s.Snapshot()
	if snap.IncidentCount != 2 {
		t.Errorf("want 2 incidents, got %d", snap.IncidentCount)
	}
	if snap.LastIncidentAt == nil || !snap.LastIncidentAt.Equal(second) {
		t.Errorf("lastIncidentAt: want %v, got %v", second, snap.LastIncidentAt)
	}
}

func TestRecordAnomalyWithZeroTimeFallsBackToClock(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	s := newWithClock(constState(StateHealthy), c)

	s.RecordEvent(ports.HealthEvent{Kind: ports.HealthAnomaly}) // When zero

	snap := s.Snapshot()
	if snap.LastIncidentAt == nil {
		t.Fatal("lastIncidentAt should fall back to clock, got nil")
	}
	if !snap.LastIncidentAt.Equal(c.t) {
		t.Errorf("lastIncidentAt: want %v, got %v", c.t, snap.LastIncidentAt)
	}
}

func TestRecordSelfHealIsNoOp(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	s := newWithClock(constState(StateHealthy), c)

	s.RecordEvent(ports.HealthEvent{Kind: ports.HealthRecovered, When: c.t})

	snap := s.Snapshot()
	if snap.IncidentCount != 0 {
		t.Errorf("self-heal must not bump incident count, got %d", snap.IncidentCount)
	}
	if snap.LastIncidentAt != nil {
		t.Errorf("self-heal must not set lastIncidentAt, got %v", snap.LastIncidentAt)
	}
}

func TestSnapshotReturnsDefensiveCopyOfLastIncident(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	s := newWithClock(constState(StateHealthy), c)

	s.RecordEvent(ports.HealthEvent{Kind: ports.HealthAnomaly, When: c.t})

	snap := s.Snapshot()
	if snap.LastIncidentAt == nil {
		t.Fatal("expected lastIncidentAt to be set")
	}
	// Mutating the returned pointer must not reach the Stats internal state.
	*snap.LastIncidentAt = time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)

	snap2 := s.Snapshot()
	if snap2.LastIncidentAt == nil || !snap2.LastIncidentAt.Equal(c.t) {
		t.Errorf("snapshot should be a defensive copy; internal state mutated to %v", snap2.LastIncidentAt)
	}
}

func TestSnapshotReflectsOperatorOverrideState(t *testing.T) {
	// Simulates the production wiring where StateFn is state.Store.Get.
	// An operator override to "live" should surface in the snapshot
	// even though no monitor transition caused it.
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	current := StateHealthy
	s := newWithClock(func() string { return current }, c)

	current = "live"
	snap := s.Snapshot()
	if snap.State != "live" {
		t.Errorf("snapshot should mirror StateFn; want live, got %q", snap.State)
	}

	current = "incident"
	snap = s.Snapshot()
	if snap.State != "incident" {
		t.Errorf("snapshot should mirror StateFn; want incident, got %q", snap.State)
	}
}
