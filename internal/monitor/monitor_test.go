package monitor

import (
	"context"
	"testing"
	"time"

	"voice-control-loop/internal/ports"
)

func TestMonitorHealthyToDegradedToSelfHealed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := New(40 * time.Millisecond)
	if got := m.State(); got != ports.HealthHealthy {
		t.Fatalf("initial state: want healthy, got %s", got)
	}

	m.TriggerAnomaly(ctx, "test anomaly")

	e1 := mustReceive(t, m.events, 100*time.Millisecond)
	if e1.Kind != ports.HealthAnomaly {
		t.Fatalf("first event: want anomaly, got %s", e1.Kind)
	}
	if got := m.State(); got != ports.HealthDegraded {
		t.Fatalf("after trigger: want degraded, got %s", got)
	}

	e2 := mustReceive(t, m.events, 500*time.Millisecond)
	if e2.Kind != ports.HealthRecovered {
		t.Fatalf("second event: want self-heal, got %s", e2.Kind)
	}
	if got := m.State(); got != ports.HealthSelfHealed {
		t.Fatalf("after recovery: want self-healed, got %s", got)
	}
}

func TestMonitorAnomalyWhileDegradedIsIgnored(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := New(60 * time.Millisecond)

	m.TriggerAnomaly(ctx, "first")
	_ = mustReceive(t, m.events, 100*time.Millisecond)

	m.TriggerAnomaly(ctx, "second-while-degraded")
	select {
	case e := <-m.events:
		if e.Kind == ports.HealthAnomaly {
			t.Fatalf("expected second trigger to be ignored while degraded, got anomaly event %+v", e)
		}
	case <-time.After(20 * time.Millisecond):
	}
}

func TestMonitorCycleSelfHealedThenRetrigger(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := New(40 * time.Millisecond)

	m.TriggerAnomaly(ctx, "first")
	_ = mustReceive(t, m.events, 100*time.Millisecond)
	_ = mustReceive(t, m.events, 500*time.Millisecond)
	if got := m.State(); got != ports.HealthSelfHealed {
		t.Fatalf("after first cycle: want self-healed, got %s", got)
	}

	m.TriggerAnomaly(ctx, "second-cycle")
	e3 := mustReceive(t, m.events, 100*time.Millisecond)
	if e3.Kind != ports.HealthAnomaly {
		t.Fatalf("second cycle: want anomaly, got %s", e3.Kind)
	}
	if got := m.State(); got != ports.HealthDegraded {
		t.Fatalf("second cycle after trigger: want degraded, got %s", got)
	}
}

func TestMonitorCancelDuringDegradedDoesNotEmitHeal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	m := New(60 * time.Millisecond)
	m.TriggerAnomaly(ctx, "will-be-cancelled")
	_ = mustReceive(t, m.events, 100*time.Millisecond)

	cancel()

	select {
	case e := <-m.events:
		if e.Kind == ports.HealthRecovered {
			t.Fatalf("expected no self-heal after ctx cancel, got %+v", e)
		}
	case <-time.After(120 * time.Millisecond):
	}
}

func mustReceive(t *testing.T, ch chan ports.HealthEvent, timeout time.Duration) ports.HealthEvent {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for event after %s", timeout)
		return ports.HealthEvent{}
	}
}
