package core

import (
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestFreshTrackerReportsLargeIdle(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	tr := NewTracker(WithTrackerClock(c.now))

	if idle := tr.IdleFor(); idle < time.Hour {
		t.Errorf("fresh tracker should report large idle, got %s", idle)
	}
	if tr.ShouldSuppressHeartbeat(15 * time.Second) {
		t.Error("fresh tracker should not suppress the first heartbeat")
	}
}

func TestTouchResetsIdle(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	tr := NewTracker(WithTrackerClock(c.now))

	tr.Touch()
	if idle := tr.IdleFor(); idle != 0 {
		t.Errorf("after Touch idle should be zero, got %s", idle)
	}

	c.advance(10 * time.Second)
	if idle := tr.IdleFor(); idle != 10*time.Second {
		t.Errorf("idle after 10s: want 10s, got %s", idle)
	}
}

func TestShouldSuppressHeartbeatRespectsThreshold(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	tr := NewTracker(WithTrackerClock(c.now))

	tr.Touch()
	c.advance(5 * time.Second)
	if !tr.ShouldSuppressHeartbeat(15 * time.Second) {
		t.Error("5s idle should suppress a 15s threshold")
	}

	c.advance(11 * time.Second) // total 16s
	if tr.ShouldSuppressHeartbeat(15 * time.Second) {
		t.Error("16s idle should not suppress a 15s threshold")
	}
}

func TestProposalPendingSuppressesIndependentOfIdle(t *testing.T) {
	c := &clock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	tr := NewTracker(WithTrackerClock(c.now))

	tr.Touch()
	c.advance(60 * time.Second) // long idle
	if tr.ShouldSuppressHeartbeat(15 * time.Second) {
		t.Fatal("precondition: long idle alone should not suppress")
	}

	tr.SetProposalPending(true)
	if !tr.ShouldSuppressHeartbeat(15 * time.Second) {
		t.Error("pending proposal must suppress regardless of idle time")
	}
	if !tr.ProposalPending() {
		t.Error("ProposalPending getter wrong")
	}

	tr.SetProposalPending(false)
	if tr.ShouldSuppressHeartbeat(15 * time.Second) {
		t.Error("after clearing pending, long idle no longer suppresses")
	}
}
