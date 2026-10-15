package tools

import (
	"log"
	"os"
	"time"

	"google.golang.org/genai"
)

// DefaultShutdownDelay gives Atlas enough time to speak a short
// farewell after the operator confirms shutdown and before the root
// context is cancelled. Chosen to cover first-token latency (~500ms)
// plus ~1.5s of audio playback. If the farewell gets cut off in demo,
// bump this up.
const DefaultShutdownDelay = 2 * time.Second

// DefaultExitGrace is the window between cancelling the root context
// and calling os.Exit. Short enough to feel instant; long enough that
// the normal main() defers (restoreTerm, sess.Close, dash shutdown)
// get a chance to run before the hammer.
const DefaultExitGrace = 300 * time.Millisecond

// ShutdownTool asks the voice-control-loop process to exit for good.
//
// On confirmed shutdown Run schedules a two-stage teardown:
//  1. After Delay (farewell window), call Cancel. This triggers the
//     normal shutdown path for ctx-watching goroutines and lets main's
//     deferred cleanups start running (restoreTerm, sess.Close, ...).
//  2. After an additional ExitGrace, call Exit. This is the hammer:
//     os.Exit(0) by default, overridable for tests. It guarantees
//     termination even if a goroutine or deferred cleanup is wedged.
//
// Gated: the operator must address Atlas and confirm before any
// shutdown fires. Stray room chatter cannot kill the app.
type ShutdownTool struct {
	// Cancel is called after Delay. In production this is the
	// CancelFunc returned by signal.NotifyContext in main. If nil,
	// Run returns an error so Atlas can tell the operator the
	// shutdown is wired incorrectly.
	Cancel func()
	// Exit is called after Delay+ExitGrace. Nil defaults to os.Exit(0).
	// Tests MUST override this; otherwise the default would terminate
	// the test binary from the AfterFunc goroutine.
	Exit func()
	// Delay is the farewell window between Run returning and Cancel
	// firing. Zero means DefaultShutdownDelay.
	Delay time.Duration
	// ExitGrace is the window between Cancel and the force Exit. Zero
	// means DefaultExitGrace.
	ExitGrace time.Duration
}

func (t ShutdownTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name: "shutdown",
		Description: "Request a graceful shutdown of the voice-control-loop process. " +
			"Call this when the operator asks to shut down, stop the app, close it, " +
			"or any similar end-the-session intent. The user must still confirm by " +
			"addressing Atlas and affirming before the shutdown actually happens.",
		Parameters: &genai.Schema{
			Type:       genai.TypeObject,
			Properties: map[string]*genai.Schema{},
		},
	}
}

// RequiresConfirmation returns true: shutting down the app is
// side-effecting enough that a stray voice command should never do it.
func (ShutdownTool) RequiresConfirmation() bool { return true }

// Run schedules the two-stage teardown and returns immediately. The
// gate's SYSTEM NOTE text turn therefore reaches the model while the
// delay runs: Atlas speaks a short farewell, Cancel fires, defers run
// briefly, then Exit guarantees termination.
func (t ShutdownTool) Run(_ map[string]any) (map[string]any, error) {
	if t.Cancel == nil {
		log.Printf("[tool] shutdown: no cancel func wired; nothing will happen")
		return map[string]any{"status": "error", "error": "shutdown not wired"}, nil
	}
	delay := t.Delay
	if delay == 0 {
		delay = DefaultShutdownDelay
	}
	exitGrace := t.ExitGrace
	if exitGrace == 0 {
		exitGrace = DefaultExitGrace
	}
	exit := t.Exit
	if exit == nil {
		exit = func() { os.Exit(0) }
	}
	log.Printf("[tool] shutdown confirmed: farewell window %s, then cancel + force-exit after %s",
		delay, exitGrace)
	time.AfterFunc(delay, func() {
		log.Printf("[tool] shutdown delay elapsed; cancelling root context")
		t.Cancel()
		time.AfterFunc(exitGrace, func() {
			log.Printf("[tool] exit grace elapsed; forcing os.Exit(0) to guarantee termination")
			exit()
		})
	})
	return map[string]any{
		"status":        "ok",
		"action":        "shutdown scheduled",
		"delay_ms":      delay.Milliseconds(),
		"exit_grace_ms": exitGrace.Milliseconds(),
	}, nil
}
