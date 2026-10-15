// Package monitor is a toy stream-health state machine used by P3a to
// simulate a self-healing origin. A real deployment would plug in HLS
// manifest polling, segment timestamp checks, origin failover signals,
// etc. For the demo we fake one anomaly type (segments arriving out of
// order) and one automatic recovery.
package monitor

import (
	"context"
	"log"
	"sync"
	"time"
)

// State is the externally observable health of the stream.
type State int

const (
	StateHealthy State = iota
	StateDegraded
	StateSelfHealed
)

func (s State) String() string {
	switch s {
	case StateHealthy:
		return "healthy"
	case StateDegraded:
		return "degraded"
	case StateSelfHealed:
		return "self-healed"
	default:
		return "unknown"
	}
}

// EventKind distinguishes anomaly notifications from recovery notifications.
type EventKind int

const (
	EventAnomaly EventKind = iota
	EventSelfHeal
)

func (k EventKind) String() string {
	switch k {
	case EventAnomaly:
		return "anomaly"
	case EventSelfHeal:
		return "self-heal"
	default:
		return "unknown"
	}
}

// Event is what the monitor publishes on its Events channel.
type Event struct {
	Kind    EventKind
	Message string
	When    time.Time
}

// Monitor transitions healthy -> degraded on TriggerAnomaly and
// degraded -> self-healed automatically after recoverAfter.
type Monitor struct {
	Events chan Event

	recoverAfter time.Duration
	now          func() time.Time

	mu    sync.Mutex
	state State
}

// New constructs a Monitor in StateHealthy. recoverAfter is how long
// the degraded state lasts before the automatic self-heal fires.
func New(recoverAfter time.Duration) *Monitor {
	return &Monitor{
		Events:       make(chan Event, 8),
		recoverAfter: recoverAfter,
		now:          time.Now,
		state:        StateHealthy,
	}
}

// State returns the current state atomically.
func (m *Monitor) State() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// TriggerAnomaly moves the monitor from healthy (or self-healed) to
// degraded, emits an anomaly event, and schedules a self-heal after
// recoverAfter. If already degraded, the call is ignored.
func (m *Monitor) TriggerAnomaly(ctx context.Context, message string) {
	m.mu.Lock()
	if m.state == StateDegraded {
		m.mu.Unlock()
		log.Printf("[monitor] anomaly ignored, already degraded")
		return
	}
	m.state = StateDegraded
	m.mu.Unlock()

	m.emit(Event{Kind: EventAnomaly, Message: message, When: m.now()})

	go func() {
		timer := time.NewTimer(m.recoverAfter)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			m.selfHeal()
		}
	}()
}

func (m *Monitor) selfHeal() {
	m.mu.Lock()
	if m.state != StateDegraded {
		m.mu.Unlock()
		return
	}
	m.state = StateSelfHealed
	m.mu.Unlock()
	m.emit(Event{Kind: EventSelfHeal, Message: "pipeline self-healed, playback stable", When: m.now()})
}

func (m *Monitor) emit(e Event) {
	select {
	case m.Events <- e:
	default:
		log.Printf("[monitor] event channel full, dropping %s", e.Kind)
	}
}
