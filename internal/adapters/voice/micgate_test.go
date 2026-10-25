package voice

import (
	"sync/atomic"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time       { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func fixed(t time.Time) *clock { return &clock{t: t} }

func TestNewPTTModeStartsClosed(t *testing.T) {
	g := NewGate(GateOptions{Mode: ModePTT})
	if g.PTTOpen() {
		t.Fatal("ModePTT mic must start closed; stage demos cannot send audience chatter on launch")
	}
	if g.ShouldForward() {
		t.Fatal("ShouldForward must be false on startup in PTT mode")
	}
}

func TestNewAlwaysOpenStartsOpen(t *testing.T) {
	g := NewGate(GateOptions{Mode: ModeAlwaysOpen})
	if !g.PTTOpen() {
		t.Fatal("ModeAlwaysOpen must report PTT as always open")
	}
	if !g.ShouldForward() {
		t.Fatal("ModeAlwaysOpen without recent Atlas audio must forward")
	}
}

func TestOpenCloseTransitionsForwardingInPTTMode(t *testing.T) {
	g := NewGate(GateOptions{Mode: ModePTT})
	if g.ShouldForward() {
		t.Fatal("precondition: must start closed")
	}
	g.Open()
	if !g.ShouldForward() {
		t.Error("after Open, forwarding must be permitted")
	}
	g.Close()
	if g.ShouldForward() {
		t.Error("after Close, forwarding must be denied")
	}
}

func TestOpenCloseAreNoOpsInAlwaysOpenMode(t *testing.T) {
	g := NewGate(GateOptions{Mode: ModeAlwaysOpen})
	g.Close()
	if !g.ShouldForward() {
		t.Error("Close must be a no-op in AlwaysOpen; gate must stay open")
	}
	g.Open()
	if !g.ShouldForward() {
		t.Error("Open must be a no-op in AlwaysOpen")
	}
}

func TestToggleFlipsPTT(t *testing.T) {
	g := NewGate(GateOptions{Mode: ModePTT})
	if !g.Toggle() {
		t.Error("first toggle must open")
	}
	if !g.PTTOpen() {
		t.Error("PTTOpen must track Toggle result")
	}
	if g.Toggle() {
		t.Error("second toggle must close")
	}
	if g.PTTOpen() {
		t.Error("PTTOpen must track Toggle result (close)")
	}
}

func TestToggleReturnsTrueInAlwaysOpenMode(t *testing.T) {
	// Semantics: in always-open mode Toggle is a no-op and reports the
	// effective "always open" state.
	g := NewGate(GateOptions{Mode: ModeAlwaysOpen})
	if !g.Toggle() {
		t.Error("Toggle in AlwaysOpen should report true (always permitted)")
	}
}

func TestHalfDuplexSuppressesEvenWithPTTOpen(t *testing.T) {
	c := fixed(time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC))
	g := NewGate(GateOptions{
		Mode:            ModePTT,
		HalfDuplexGrace: 300 * time.Millisecond,
		Now:             c.now,
	})
	g.Open()
	if !g.ShouldForward() {
		t.Fatal("precondition: PTT open, no Atlas audio → should forward")
	}

	g.NotifyAtlasSpoke()
	if g.ShouldForward() {
		t.Error("half-duplex must suppress mic forwarding immediately after Atlas spoke, even with PTT open")
	}

	// Still inside the grace window.
	c.advance(200 * time.Millisecond)
	if g.ShouldForward() {
		t.Error("half-duplex still active 200ms after Atlas spoke (grace 300ms)")
	}

	// Just past the grace window.
	c.advance(150 * time.Millisecond) // total 350ms since NotifyAtlasSpoke
	if !g.ShouldForward() {
		t.Error("half-duplex must expire after grace; forwarding must resume (PTT still open)")
	}
}

func TestHalfDuplexAppliesInAlwaysOpenToo(t *testing.T) {
	c := fixed(time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC))
	g := NewGate(GateOptions{
		Mode:            ModeAlwaysOpen,
		HalfDuplexGrace: 300 * time.Millisecond,
		Now:             c.now,
	})
	g.NotifyAtlasSpoke()
	if g.ShouldForward() {
		t.Error("half-duplex must suppress mic even in AlwaysOpen mode")
	}
	c.advance(301 * time.Millisecond)
	if !g.ShouldForward() {
		t.Error("after grace, AlwaysOpen gate must forward again")
	}
}

func TestNotifyAtlasSpokeExtendsWindow(t *testing.T) {
	// Repeated speaker chunks must keep refreshing the suppression
	// window; otherwise mid-sentence pauses would unmute the mic.
	c := fixed(time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC))
	g := NewGate(GateOptions{
		Mode:            ModePTT,
		HalfDuplexGrace: 300 * time.Millisecond,
		Now:             c.now,
	})
	g.Open()
	g.NotifyAtlasSpoke()
	for i := 0; i < 5; i++ {
		c.advance(100 * time.Millisecond)
		g.NotifyAtlasSpoke()
	}
	// Last Notify at t=500ms; grace runs to t=800ms. At t=700ms the mic should still be suppressed.
	c.advance(200 * time.Millisecond)
	if g.ShouldForward() {
		t.Error("rolling NotifyAtlasSpoke must keep extending the window")
	}
	// 400ms past the final notify → past grace.
	c.advance(400 * time.Millisecond)
	if !g.ShouldForward() {
		t.Error("window must expire after last notify + grace")
	}
}

func TestObserverFiresOnPTTTransitionOnly(t *testing.T) {
	var opens, closes atomic.Int32
	var lastReason atomic.Value // string

	g := NewGate(GateOptions{
		Mode: ModePTT,
		Observer: func(open bool, reason string) {
			if open {
				opens.Add(1)
			} else {
				closes.Add(1)
			}
			lastReason.Store(reason)
		},
	})

	g.Open()
	g.Open() // idempotent — must not re-notify
	if got := opens.Load(); got != 1 {
		t.Errorf("Open twice should notify once; opens=%d", got)
	}

	g.Close()
	g.Close()
	if got := closes.Load(); got != 1 {
		t.Errorf("Close twice should notify once; closes=%d", got)
	}

	// Toggle fires too.
	g.Toggle()
	if got := opens.Load(); got != 2 {
		t.Errorf("Toggle to open should fire observer; opens=%d", got)
	}
	g.Toggle()
	if got := closes.Load(); got != 2 {
		t.Errorf("Toggle to close should fire observer; closes=%d", got)
	}

	// Half-duplex transitions must NOT fire the observer.
	before := opens.Load() + closes.Load()
	g.NotifyAtlasSpoke()
	g.NotifyAtlasSpoke()
	g.NotifyAtlasSpoke()
	if got := opens.Load() + closes.Load(); got != before {
		t.Errorf("NotifyAtlasSpoke must not call observer; total before=%d after=%d", before, got)
	}
}

func TestStateSnapshotIncludesAllSignals(t *testing.T) {
	c := fixed(time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC))
	g := NewGate(GateOptions{Mode: ModePTT, HalfDuplexGrace: 300 * time.Millisecond, Now: c.now})

	s := g.State()
	if s.Mode != ModePTT || s.PTTOpen || s.HalfDuplexActive || s.Forwarding {
		t.Errorf("initial state in PTT mode must be mode=ptt pttOpen=false hd=false forwarding=false; got %+v", s)
	}

	g.Open()
	s = g.State()
	if !s.PTTOpen || !s.Forwarding {
		t.Errorf("after Open: must have PTTOpen and Forwarding; got %+v", s)
	}

	g.NotifyAtlasSpoke()
	s = g.State()
	if !s.PTTOpen || !s.HalfDuplexActive || s.Forwarding {
		t.Errorf("after Open+NotifyAtlasSpoke: pttOpen=true hd=true forwarding=false; got %+v", s)
	}
}
