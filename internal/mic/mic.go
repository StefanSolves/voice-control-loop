// Package mic implements the audio-isolation gate that sits between
// the microphone capture goroutine and the Gemini Live session.
//
// Two independent signals combine to decide whether a captured frame
// is forwarded:
//
//  1. Push-to-talk (PTT): when enabled, frames only flow while the
//     operator is actively "holding" the mic open (terminal key
//     toggle, dashboard button, or any future hardware control).
//     Default on so a conference-stage room microphone cannot send
//     stray audience chatter into the model.
//
//  2. Half-duplex: whenever Atlas is speaking, the gate suppresses
//     the mic for a short grace window after the last speaker frame.
//     This stops the model from hearing its own voice through the room
//     speakers and self-interrupting. Honored regardless of PTT.
//
// All methods are safe for concurrent use.
package mic

import (
	"sync"
	"time"
)

// Mode controls the PTT behaviour.
type Mode int

const (
	// ModeAlwaysOpen disables PTT; the gate behaves as "always
	// permitted" for PTT. Half-duplex still applies.
	ModeAlwaysOpen Mode = iota
	// ModePTT requires the operator to open the mic explicitly via
	// Open / Toggle. Default for stage demos.
	ModePTT
)

func (m Mode) String() string {
	switch m {
	case ModeAlwaysOpen:
		return "always-open"
	case ModePTT:
		return "ptt"
	default:
		return "unknown"
	}
}

// DefaultHalfDuplexGrace is the window after Atlas's last audible
// chunk during which mic input is suppressed. Picked so the room
// speaker tail doesn't bleed back into the mic.
const DefaultHalfDuplexGrace = 300 * time.Millisecond

// State is a snapshot of the gate's observable state.
type State struct {
	Mode             Mode
	PTTOpen          bool
	HalfDuplexActive bool
	// Forwarding reports whether a frame received now would be
	// forwarded. (PTT permits AND half-duplex permits.)
	Forwarding bool
}

// Observer is called synchronously when the operator-controlled PTT
// signal transitions open ↔ closed. Half-duplex transitions are NOT
// reported here — they fire potentially many times per second and are
// invisible to the operator.
type Observer func(open bool, reason string)

// Options configures a new Gate.
type Options struct {
	// Mode defaults to ModePTT.
	Mode Mode
	// HalfDuplexGrace defaults to DefaultHalfDuplexGrace.
	HalfDuplexGrace time.Duration
	// Now overrides the clock. Defaults to time.Now; useful in tests.
	Now func() time.Time
	// Observer, if set, is called on PTT open↔closed transitions.
	Observer Observer
}

// Gate is the mic-isolation gate. Zero value is not valid; use New.
type Gate struct {
	mode    Mode
	grace   time.Duration
	nowFn   func() time.Time
	observe Observer

	mu              sync.Mutex
	pttOpen         bool
	halfDuplexUntil time.Time
}

// New returns a Gate initialised from opts. In ModePTT the mic starts
// closed; in ModeAlwaysOpen it starts open.
func New(opts Options) *Gate {
	grace := opts.HalfDuplexGrace
	if grace <= 0 {
		grace = DefaultHalfDuplexGrace
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Gate{
		mode:    opts.Mode,
		grace:   grace,
		nowFn:   now,
		observe: opts.Observer,
		pttOpen: opts.Mode == ModeAlwaysOpen,
	}
}

// Mode returns the PTT mode.
func (g *Gate) Mode() Mode { return g.mode }

// PTTOpen reports whether the operator currently has the mic open.
// Always true in ModeAlwaysOpen.
func (g *Gate) PTTOpen() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pttOpen
}

// State returns a snapshot of the current signals and the derived
// forwarding decision.
func (g *Gate) State() State {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.nowFn()
	hd := now.Before(g.halfDuplexUntil)
	fw := g.pttOpen && !hd
	return State{
		Mode:             g.mode,
		PTTOpen:          g.pttOpen,
		HalfDuplexActive: hd,
		Forwarding:       fw,
	}
}

// ShouldForward reports whether a mic frame received NOW would be
// forwarded to the Gemini Live session. Combines PTT and half-duplex
// signals. Lock-free hot path for the mic-forward goroutine.
func (g *Gate) ShouldForward() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nowFn().Before(g.halfDuplexUntil) {
		return false
	}
	return g.pttOpen
}

// Open marks the operator PTT as held. No-op in ModeAlwaysOpen.
// Fires the observer only if the state actually transitioned.
func (g *Gate) Open() { g.setPTT(true, "open") }

// Close releases the operator PTT. No-op in ModeAlwaysOpen.
func (g *Gate) Close() { g.setPTT(false, "close") }

// Toggle flips the operator PTT state. Returns the new state. No-op
// in ModeAlwaysOpen; returns true (always open).
func (g *Gate) Toggle() bool {
	g.mu.Lock()
	if g.mode == ModeAlwaysOpen {
		g.mu.Unlock()
		return true
	}
	g.pttOpen = !g.pttOpen
	newState := g.pttOpen
	g.mu.Unlock()
	reason := "toggle-open"
	if !newState {
		reason = "toggle-close"
	}
	g.notify(newState, reason)
	return newState
}

func (g *Gate) setPTT(open bool, reason string) {
	g.mu.Lock()
	if g.mode == ModeAlwaysOpen {
		g.mu.Unlock()
		return
	}
	changed := g.pttOpen != open
	g.pttOpen = open
	g.mu.Unlock()
	if changed {
		g.notify(open, reason)
	}
}

func (g *Gate) notify(open bool, reason string) {
	if g.observe != nil {
		g.observe(open, reason)
	}
}

// NotifyAtlasSpoke extends the half-duplex suppression window.
// Called by the speaker-forward goroutine for each outbound audio
// chunk. Cheap: one mutex acquisition, no observer call.
func (g *Gate) NotifyAtlasSpoke() {
	g.mu.Lock()
	g.halfDuplexUntil = g.nowFn().Add(g.grace)
	g.mu.Unlock()
}
