// Package sim is the simulated stream-health EventSource: a toy state
// machine that fakes a self-healing origin. A real deployment would plug in HLS
// manifest polling, segment timestamp checks, origin failover signals,
// etc. For the demo we fake one anomaly type (segments arriving out of
// order) and one automatic recovery.
package sim

import (
	"context"
	"log"
	"sync"
	"time"

	"voice-control-loop/internal/ports"
)

// Source transitions healthy -> degraded on TriggerAnomaly and
// degraded -> self-healed automatically after recoverAfter.
type Source struct {
	events chan ports.HealthEvent

	recoverAfter time.Duration
	now          func() time.Time

	mu    sync.Mutex
	state ports.HealthState
}

// New constructs a Source in ports.HealthHealthy. recoverAfter is how long
// the degraded state lasts before the automatic self-heal fires.
func New(recoverAfter time.Duration) *Source {
	return &Source{
		events:       make(chan ports.HealthEvent, 8),
		recoverAfter: recoverAfter,
		now:          time.Now,
		state:        ports.HealthHealthy,
	}
}

var (
	_ ports.EventSource    = (*Source)(nil)
	_ ports.AnomalyTrigger = (*Source)(nil)
)

func (m *Source) Name() string { return "sim" }

// Run has no background work: the simulator is driven entirely by
// TriggerAnomaly. It blocks until ctx is done to satisfy EventSource.
func (m *Source) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

// Events is the stream of health transitions.
func (m *Source) Events() <-chan ports.HealthEvent { return m.events }

// State returns the current state atomically.
func (m *Source) State() ports.HealthState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// TriggerAnomaly moves the monitor from healthy (or self-healed) to
// degraded, emits an anomaly event, and schedules a self-heal after
// recoverAfter. If already degraded, the call is ignored.
func (m *Source) TriggerAnomaly(ctx context.Context, message string) {
	m.mu.Lock()
	if m.state == ports.HealthDegraded {
		m.mu.Unlock()
		log.Printf("[monitor] anomaly ignored, already degraded")
		return
	}
	m.state = ports.HealthDegraded
	m.mu.Unlock()

	m.emit(ports.HealthEvent{Kind: ports.HealthAnomaly, Message: message, When: m.now()})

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

func (m *Source) selfHeal() {
	m.mu.Lock()
	if m.state != ports.HealthDegraded {
		m.mu.Unlock()
		return
	}
	m.state = ports.HealthSelfHealed
	m.mu.Unlock()
	m.emit(ports.HealthEvent{Kind: ports.HealthRecovered, Message: "pipeline self-healed, playback stable", When: m.now()})
}

func (m *Source) emit(e ports.HealthEvent) {
	select {
	case m.events <- e:
	default:
		log.Printf("[monitor] event channel full, dropping %s", e.Kind)
	}
}
