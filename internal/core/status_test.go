package core

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixedClock(t time.Time) func() time.Time {
	return func() time.Time { return t }
}

func TestNewStartsAtInitialSourceInitial(t *testing.T) {
	start := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	s := NewStatusStore("healthy", WithStoreClock(fixedClock(start)))

	snap := s.Get()
	if snap.State != "healthy" {
		t.Errorf("state: want healthy, got %q", snap.State)
	}
	if snap.Source != "initial" {
		t.Errorf("source: want initial, got %q", snap.Source)
	}
	if !snap.ChangedAt.Equal(start) {
		t.Errorf("ChangedAt: want %v, got %v", start, snap.ChangedAt)
	}
}

func TestSetUpdatesStateSourceAndDetail(t *testing.T) {
	start := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	clock := start
	s := NewStatusStore("healthy", WithStoreClock(func() time.Time { return clock }))

	clock = start.Add(5 * time.Second)
	snap := s.Set("degraded", "monitor", "delayed by 2 tick(s)")

	if snap.State != "degraded" || snap.Source != "monitor" || snap.Detail != "delayed by 2 tick(s)" {
		t.Errorf("returned snapshot wrong: %+v", snap)
	}
	if !snap.ChangedAt.Equal(start.Add(5 * time.Second)) {
		t.Errorf("ChangedAt not from clock: %v", snap.ChangedAt)
	}

	gotten := s.Get()
	if gotten != snap {
		t.Errorf("Get after Set returned different snapshot: got %+v, set %+v", gotten, snap)
	}
}

func TestOperatorSetOverridesMonitor(t *testing.T) {
	s := NewStatusStore("healthy")
	s.Set("degraded", "monitor", "anomaly")
	s.Set("standby", "operator", "")

	snap := s.Get()
	if snap.State != "standby" {
		t.Errorf("operator override failed; state=%q", snap.State)
	}
	if snap.Source != "operator" {
		t.Errorf("source should be operator; got %q", snap.Source)
	}
}

func TestLaterMonitorOverridesOperator(t *testing.T) {
	s := NewStatusStore("healthy")
	s.Set("standby", "operator", "")
	s.Set("degraded", "monitor", "real anomaly")

	snap := s.Get()
	if snap.State != "degraded" {
		t.Errorf("next monitor event should override operator; state=%q", snap.State)
	}
	if snap.Source != "monitor" {
		t.Errorf("source should be monitor; got %q", snap.Source)
	}
}

func TestSubscribeFiresOnEverySet(t *testing.T) {
	s := NewStatusStore("healthy")

	var mu sync.Mutex
	var seen []StatusSnapshot
	unsub := s.Subscribe(func(snap StatusSnapshot) {
		mu.Lock()
		seen = append(seen, snap)
		mu.Unlock()
	})
	defer unsub()

	s.Set("degraded", "monitor", "")
	s.Set("self-healed", "monitor", "")
	s.Set("standby", "operator", "")

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("want 3 callbacks, got %d (%+v)", len(seen), seen)
	}
	if seen[0].State != "degraded" || seen[1].State != "self-healed" || seen[2].State != "standby" {
		t.Errorf("callback order/content wrong: %+v", seen)
	}
	if seen[2].Source != "operator" {
		t.Errorf("operator snapshot carries wrong source: %+v", seen[2])
	}
}

func TestUnsubscribeStopsCallbacks(t *testing.T) {
	s := NewStatusStore("healthy")

	var count atomic.Int32
	unsub := s.Subscribe(func(StatusSnapshot) { count.Add(1) })
	s.Set("degraded", "monitor", "")
	unsub()
	s.Set("self-healed", "monitor", "")

	if got := count.Load(); got != 1 {
		t.Errorf("after unsubscribe: want 1 callback total, got %d", got)
	}

	// Idempotent.
	unsub()
}

func TestMultipleSubscribersAllFire(t *testing.T) {
	s := NewStatusStore("healthy")
	var a, b atomic.Int32
	defer s.Subscribe(func(StatusSnapshot) { a.Add(1) })()
	defer s.Subscribe(func(StatusSnapshot) { b.Add(1) })()

	s.Set("degraded", "monitor", "")
	s.Set("self-healed", "monitor", "")

	if a.Load() != 2 || b.Load() != 2 {
		t.Errorf("want each subscriber called twice; got a=%d b=%d", a.Load(), b.Load())
	}
}

func TestConcurrentSetsAreSafe(t *testing.T) {
	s := NewStatusStore("healthy")
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				s.Set("degraded", "monitor", "")
			} else {
				s.Set("standby", "operator", "")
			}
		}(i)
	}
	wg.Wait()

	snap := s.Get()
	if snap.State != "degraded" && snap.State != "standby" {
		t.Errorf("expected one of the written states, got %q", snap.State)
	}
}
