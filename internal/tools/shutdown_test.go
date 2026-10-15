package tools

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestShutdownToolRequiresConfirmation(t *testing.T) {
	if !(ShutdownTool{}).RequiresConfirmation() {
		t.Fatal("shutdown must stay gated; it is dangerous enough that stray voice must never fire it")
	}
}

func TestShutdownToolDeclarationBasics(t *testing.T) {
	d := ShutdownTool{}.Declaration()
	if d.Name != "shutdown" {
		t.Errorf("want name=shutdown, got %q", d.Name)
	}
	if d.Description == "" {
		t.Error("description must not be empty")
	}
	if d.Parameters == nil {
		t.Error("parameters schema must be set, even if empty")
	}
}

// TestShutdownToolRunCancelsThenForceExits is the regression for the
// "process must actually terminate for good" fix. It verifies:
//
//   - Neither Cancel nor Exit fires synchronously (farewell must play).
//   - Cancel fires after Delay (ctx-watching goroutines get the signal).
//   - Exit fires AFTER Cancel, after ExitGrace, guaranteeing termination
//     even when a goroutine or deferred cleanup is wedged.
func TestShutdownToolRunCancelsThenForceExits(t *testing.T) {
	var cancelled, exited atomic.Int32
	tool := ShutdownTool{
		Cancel:    func() { cancelled.Add(1) },
		Exit:      func() { exited.Add(1) },
		Delay:     100 * time.Millisecond,
		ExitGrace: 100 * time.Millisecond,
	}

	result, err := tool.Run(nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Synchronous check: neither must have fired yet.
	if c, e := cancelled.Load(), exited.Load(); c != 0 || e != 0 {
		t.Fatalf("neither Cancel nor Exit may fire synchronously; cancelled=%d exited=%d", c, e)
	}

	if status, _ := result["status"].(string); status != "ok" {
		t.Errorf("want status=ok, got %q", status)
	}
	if ms, _ := result["delay_ms"].(int64); ms != 100 {
		t.Errorf("delay_ms: want 100, got %v", result["delay_ms"])
	}
	if ms, _ := result["exit_grace_ms"].(int64); ms != 100 {
		t.Errorf("exit_grace_ms: want 100, got %v", result["exit_grace_ms"])
	}

	// At ~150ms: Cancel should have fired (at ~100ms), Exit should still
	// be pending (scheduled for ~200ms).
	time.Sleep(150 * time.Millisecond)
	if c := cancelled.Load(); c != 1 {
		t.Errorf("after Delay, Cancel must have fired exactly once; got %d", c)
	}
	if e := exited.Load(); e != 0 {
		t.Errorf("Exit must NOT fire during ExitGrace; got %d", e)
	}

	// At ~400ms: Exit should have fired (at ~200ms).
	time.Sleep(250 * time.Millisecond)
	if c := cancelled.Load(); c != 1 {
		t.Errorf("Cancel must stay at 1; got %d", c)
	}
	if e := exited.Load(); e != 1 {
		t.Errorf("Exit must fire exactly once after Delay+ExitGrace; got %d", e)
	}
}

func TestShutdownToolRunDefaultsReportedInResult(t *testing.T) {
	// With Delay and ExitGrace both zero, the result reports the
	// defaults so Atlas's SYSTEM NOTE can mention the timing. Exit is
	// stubbed so the default os.Exit does NOT terminate the test
	// binary from the AfterFunc goroutine.
	tool := ShutdownTool{
		Cancel: func() {},
		Exit:   func() {},
	}
	result, err := tool.Run(nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if ms, _ := result["delay_ms"].(int64); ms != DefaultShutdownDelay.Milliseconds() {
		t.Errorf("delay_ms default: want %d, got %v",
			DefaultShutdownDelay.Milliseconds(), result["delay_ms"])
	}
	if ms, _ := result["exit_grace_ms"].(int64); ms != DefaultExitGrace.Milliseconds() {
		t.Errorf("exit_grace_ms default: want %d, got %v",
			DefaultExitGrace.Milliseconds(), result["exit_grace_ms"])
	}
}

func TestShutdownToolRunWithoutCancelReturnsErrorEnvelope(t *testing.T) {
	// Defensive: a misconfigured ShutdownTool must not panic; it must
	// return something so Atlas can tell the operator the shutdown is
	// not wired. No goroutine is spawned on the error path, so no
	// Exit stub is needed.
	result, err := ShutdownTool{}.Run(nil)
	if err != nil {
		t.Fatalf("Run should not panic/error when Cancel is nil, got %v", err)
	}
	if status, _ := result["status"].(string); status != "error" {
		t.Errorf("without cancel func want status=error, got %q", status)
	}
}
