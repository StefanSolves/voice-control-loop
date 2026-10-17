package core

import (
	"testing"
	"time"
)

type wakeClock struct{ t time.Time }

func (c *wakeClock) now() time.Time          { return c.t }
func (c *wakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func TestWakeWindowStartsInactive(t *testing.T) {
	c := &wakeClock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	w := NewWakeWindow(25*time.Second, WithWakeClock(c.now))
	if w.Active() {
		t.Error("fresh wake window should start inactive")
	}
}

func TestRefreshOpensWindow(t *testing.T) {
	c := &wakeClock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	w := NewWakeWindow(25*time.Second, WithWakeClock(c.now))

	w.Refresh()
	if !w.Active() {
		t.Error("after Refresh the window should be active")
	}

	c.advance(10 * time.Second)
	if !w.Active() {
		t.Error("10s into a 25s window should still be active")
	}

	c.advance(16 * time.Second) // 26s total
	if w.Active() {
		t.Error("after 26s a 25s window should be inactive")
	}
}

func TestRefreshExtendsOpenWindow(t *testing.T) {
	c := &wakeClock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	w := NewWakeWindow(25*time.Second, WithWakeClock(c.now))

	w.Refresh()
	c.advance(20 * time.Second) // 5s left on original window
	w.Refresh()                 // reset to full 25s from here
	c.advance(20 * time.Second) // total 40s, 5s remaining on refreshed window
	if !w.Active() {
		t.Error("Refresh should extend the window to a fresh duration")
	}

	c.advance(10 * time.Second)
	if w.Active() {
		t.Error("after extended window elapses the window should be inactive")
	}
}

func TestCloseEndsWindowImmediately(t *testing.T) {
	c := &wakeClock{t: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)}
	w := NewWakeWindow(25*time.Second, WithWakeClock(c.now))

	w.Refresh()
	if !w.Active() {
		t.Fatal("precondition: window should be active")
	}
	w.Close()
	if w.Active() {
		t.Error("Close should end the window immediately")
	}
}
