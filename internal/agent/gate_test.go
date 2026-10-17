package agent

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"google.golang.org/genai"

	"voice-control-loop/internal/core"
)

// -----------------------------------------------------------------------------
// Test doubles
// -----------------------------------------------------------------------------

type toolResponseCall struct {
	id, name string
	result   map[string]any
}

type fakeGateSession struct {
	tools         map[string]Tool
	toolResponses []toolResponseCall
	sendTexts     []string
	toolCalls     chan *genai.FunctionCall
	transcripts   chan string
}

func newFakeGateSession() *fakeGateSession {
	return &fakeGateSession{
		tools:       map[string]Tool{},
		toolCalls:   make(chan *genai.FunctionCall, 4),
		transcripts: make(chan string, 4),
	}
}

func (f *fakeGateSession) SendToolResponse(id, name string, result map[string]any) error {
	f.toolResponses = append(f.toolResponses, toolResponseCall{id: id, name: name, result: result})
	return nil
}

func (f *fakeGateSession) SendText(text string) error {
	f.sendTexts = append(f.sendTexts, text)
	return nil
}

func (f *fakeGateSession) Tool(name string) (Tool, bool) {
	t, ok := f.tools[name]
	return t, ok
}

func (f *fakeGateSession) ToolCallChan() <-chan *genai.FunctionCall { return f.toolCalls }
func (f *fakeGateSession) UserTranscriptChan() <-chan string        { return f.transcripts }

type fakeTool struct {
	name            string
	requiresConfirm bool
	runCount        int
	lastArgs        map[string]any
	returnErr       error
	returnResult    map[string]any
}

func (t *fakeTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{Name: t.name}
}
func (t *fakeTool) RequiresConfirmation() bool { return t.requiresConfirm }
func (t *fakeTool) Run(args map[string]any) (map[string]any, error) {
	t.runCount++
	t.lastArgs = args
	if t.returnErr != nil {
		return nil, t.returnErr
	}
	if t.returnResult != nil {
		return t.returnResult, nil
	}
	return map[string]any{"status": "ok"}, nil
}

// -----------------------------------------------------------------------------
// Ack-then-act contract
// -----------------------------------------------------------------------------

func TestProposalForConfirmRequiredToolAcksImmediately(t *testing.T) {
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	call := &genai.FunctionCall{
		ID:   "call-1",
		Name: "setStatus",
		Args: map[string]any{"state": "standby"},
	}
	gate.handleProposal(call)

	// Ack must have been sent BEFORE any confirmation. This is the
	// core unblock-Live assertion.
	if len(sess.toolResponses) != 1 {
		t.Fatalf("want exactly one tool response (the ack), got %d", len(sess.toolResponses))
	}
	ack := sess.toolResponses[0]
	if ack.id != "call-1" || ack.name != "setStatus" {
		t.Errorf("ack addressed wrong call: %+v", ack)
	}
	if got, _ := ack.result["status"].(string); got != "awaiting_confirmation" {
		t.Errorf("ack result: want status=awaiting_confirmation, got %q", got)
	}

	// Tool must NOT have run yet.
	if tool.runCount != 0 {
		t.Errorf("tool should not run until confirmation; runCount=%d", tool.runCount)
	}

	// Proposal is still pending in the gate.
	if gate.pending == nil || gate.pending.ID != "call-1" {
		t.Errorf("proposal should remain pending; got %+v", gate.pending)
	}
}

// TestConfirmationUnblocksAndRunsTool is the regression test the user
// asked for: proposal arrives, ack goes out, operator utterance arrives,
// real action runs, model is told via a SYSTEM NOTE SendText.
func TestConfirmationUnblocksAndRunsTool(t *testing.T) {
	sess := newFakeGateSession()
	tool := &fakeTool{
		name:            "setStatus",
		requiresConfirm: true,
		returnResult:    map[string]any{"status": "ok", "state": "standby"},
	}
	sess.tools["setStatus"] = tool

	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	gate.handleProposal(&genai.FunctionCall{
		ID: "c1", Name: "setStatus", Args: map[string]any{"state": "standby"},
	})

	if len(sess.toolResponses) != 1 {
		t.Fatalf("precondition: want ack after proposal, got %d responses", len(sess.toolResponses))
	}

	// Now simulate the operator's utterance arriving. In production
	// this comes via UserTranscripts; here we invoke handleUtterance
	// directly to isolate the ack-then-act logic from the channel loop.
	gate.handleUtterance("Atlas, do it")

	if tool.runCount != 1 {
		t.Fatalf("tool.Run should have been called exactly once after confirmation, got %d", tool.runCount)
	}
	if got, _ := tool.lastArgs["state"].(string); got != "standby" {
		t.Errorf("tool.Run received wrong args: %+v", tool.lastArgs)
	}

	// Still exactly one tool response (the original ack); confirmation
	// must NOT send a second one.
	if len(sess.toolResponses) != 1 {
		t.Errorf("confirmation must not send a second tool response; got %d", len(sess.toolResponses))
	}

	// Model is informed via SYSTEM NOTE text turn.
	if len(sess.sendTexts) != 1 {
		t.Fatalf("confirmation must send one SYSTEM NOTE; got %d", len(sess.sendTexts))
	}
	note := sess.sendTexts[0]
	if !strings.HasPrefix(note, "SYSTEM NOTE:") {
		t.Errorf("SendText should begin with SYSTEM NOTE:, got %q", note)
	}
	if !strings.Contains(note, "confirmed") || !strings.Contains(note, "setStatus") {
		t.Errorf("SendText should mention the confirmed tool; got %q", note)
	}
	if !strings.Contains(note, "state=standby") {
		t.Errorf("SendText should include the tool result; got %q", note)
	}

	if gate.pending != nil {
		t.Errorf("pending should be cleared after confirmation; got %+v", gate.pending)
	}
}

func TestRejectionDoesNotRunToolAndSendsSystemNote(t *testing.T) {
	sess := newFakeGateSession()
	tool := &fakeTool{name: "snapshotIncident", requiresConfirm: true}
	sess.tools["snapshotIncident"] = tool

	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "snapshotIncident"})
	if len(sess.toolResponses) != 1 {
		t.Fatalf("precondition: want ack, got %d responses", len(sess.toolResponses))
	}

	gate.handleUtterance("Atlas, cancel")

	if tool.runCount != 0 {
		t.Errorf("tool must not run on rejection; runCount=%d", tool.runCount)
	}
	if len(sess.toolResponses) != 1 {
		t.Errorf("rejection must not send a second tool response; got %d", len(sess.toolResponses))
	}
	if len(sess.sendTexts) != 1 || !strings.Contains(sess.sendTexts[0], "declined") {
		t.Errorf("rejection should notify model via SYSTEM NOTE 'declined'; got %+v", sess.sendTexts)
	}
}

func TestConfirmationIgnoredWithoutEngagement(t *testing.T) {
	// Core safety: a bare "yes" from the room with no name and no
	// open wake window must not fire a pending action.
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	// Wake is nil -> old behaviour: name required every utterance.
	gate := &Gate{Session: sess}

	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})
	gate.handleUtterance("yes") // no name, no window
	if tool.runCount != 0 {
		t.Errorf("bare 'yes' without engagement must not fire the tool; runCount=%d", tool.runCount)
	}
}

func TestConfirmationWithOpenWakeWindowSkipsNameRequirement(t *testing.T) {
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	wake := core.NewWakeWindow(1 * time.Minute)
	wake.Refresh() // simulate operator having previously addressed Atlas
	gate := &Gate{Session: sess, Wake: wake}

	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})
	gate.handleUtterance("yes") // no name, but window is open

	if tool.runCount != 1 {
		t.Errorf("confirmation inside an open wake window should fire; runCount=%d", tool.runCount)
	}
}

func TestConfirmationErrorStillNotifiesModel(t *testing.T) {
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true, returnErr: errors.New("disk full")}
	sess.tools["setStatus"] = tool
	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})
	gate.handleUtterance("Atlas, do it")

	if tool.runCount != 1 {
		t.Errorf("tool must have been attempted; runCount=%d", tool.runCount)
	}
	if len(sess.sendTexts) != 1 || !strings.Contains(sess.sendTexts[0], "errored") {
		t.Errorf("tool error should surface in SYSTEM NOTE; got %+v", sess.sendTexts)
	}
}

func TestReadOnlyToolStillBypassesConfirmGate(t *testing.T) {
	// Regression: read-only tools must still run immediately with a
	// real result in the tool response, NOT the awaiting_confirmation ack.
	sess := newFakeGateSession()
	tool := &fakeTool{
		name:            "getStreamStats",
		requiresConfirm: false,
		returnResult:    map[string]any{"state": "healthy"},
	}
	sess.tools["getStreamStats"] = tool
	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	gate.handleProposal(&genai.FunctionCall{ID: "r1", Name: "getStreamStats"})

	if tool.runCount != 1 {
		t.Errorf("read-only tool should run immediately; runCount=%d", tool.runCount)
	}
	if len(sess.toolResponses) != 1 {
		t.Fatalf("want one tool response, got %d", len(sess.toolResponses))
	}
	if got, _ := sess.toolResponses[0].result["state"].(string); got != "healthy" {
		t.Errorf("read-only tool response should carry the real result; got %+v", sess.toolResponses[0].result)
	}
}

func TestSupersedingDifferentProposalNotifiesModelViaText(t *testing.T) {
	// Regression: supersede still fires for genuinely different proposals.
	sess := newFakeGateSession()
	sess.tools["setStatus"] = &fakeTool{name: "setStatus", requiresConfirm: true}
	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	gate.handleProposal(&genai.FunctionCall{
		ID: "c1", Name: "setStatus", Args: map[string]any{"state": "standby"},
	})
	gate.handleProposal(&genai.FunctionCall{
		ID: "c2", Name: "setStatus", Args: map[string]any{"state": "live"},
	})

	// Two acks (one per proposal), plus one SYSTEM NOTE about the supersede.
	if len(sess.toolResponses) != 2 {
		t.Errorf("want two acks for two proposals, got %d", len(sess.toolResponses))
	}
	if len(sess.sendTexts) != 1 || !strings.Contains(sess.sendTexts[0], "superseded") {
		t.Errorf("supersede should emit a SYSTEM NOTE; got %+v", sess.sendTexts)
	}
	if gate.pending == nil || gate.pending.ID != "c2" {
		t.Errorf("after supersede the new proposal should be pending; got %+v", gate.pending)
	}
}

// -----------------------------------------------------------------------------
// Wake window + duplicate-proposal fixes
// -----------------------------------------------------------------------------

func TestProposalOpensWakeWindow(t *testing.T) {
	sess := newFakeGateSession()
	sess.tools["setStatus"] = &fakeTool{name: "setStatus", requiresConfirm: true}

	wake := core.NewWakeWindow(1 * time.Minute)
	gate := &Gate{Session: sess, Wake: wake}

	if wake.Active() {
		t.Fatal("precondition: fresh wake window must start closed")
	}
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})
	if !wake.Active() {
		t.Error("proposal must open the wake window so a bare 'yes' can confirm")
	}
}

func TestBareDoItAfterProposalFiresTool(t *testing.T) {
	// This is the regression for the bug: operator never says "Atlas"
	// again after Atlas asks "should I?", operator says "yes", action
	// must still run.
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	wake := core.NewWakeWindow(1 * time.Minute)
	gate := &Gate{Session: sess, Wake: wake}

	// Wake starts closed; proposal opens it.
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})

	// Bare "do it" — no "Atlas", relying entirely on the window
	// opened by the proposal.
	gate.handleUtterance("do it")

	if tool.runCount != 1 {
		t.Errorf("bare 'do it' after proposal should fire tool exactly once; runCount=%d", tool.runCount)
	}
}

func TestBareYesAfterProposalFiresTool(t *testing.T) {
	// The literal utterance from the bug report.
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})
	gate.handleUtterance("yes")

	if tool.runCount != 1 {
		t.Errorf("bare 'yes' after proposal should fire tool; runCount=%d", tool.runCount)
	}
}

func TestBareDoItWithoutWakeWindowDoesNothing(t *testing.T) {
	// Regression: with Wake nil we fall back to "name required every
	// utterance". The proposal has no window to open; a bare "do it"
	// without the name is correctly ignored.
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	gate := &Gate{Session: sess} // no Wake
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})
	gate.handleUtterance("do it")

	if tool.runCount != 0 {
		t.Errorf("without wake window, bare 'do it' must not fire; runCount=%d", tool.runCount)
	}
}

func TestDuplicateProposalKeepsExistingPending(t *testing.T) {
	sess := newFakeGateSession()
	sess.tools["setStatus"] = &fakeTool{name: "setStatus", requiresConfirm: true}

	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	gate.handleProposal(&genai.FunctionCall{
		ID: "c1", Name: "setStatus", Args: map[string]any{"state": "standby"},
	})
	beforeAcks := len(sess.toolResponses)
	beforeTexts := len(sess.sendTexts)
	firstPending := gate.pending

	// Model re-emits the exact same call (new ID, same name + args).
	gate.handleProposal(&genai.FunctionCall{
		ID: "c2", Name: "setStatus", Args: map[string]any{"state": "standby"},
	})

	// MUST NOT emit a supersede SYSTEM NOTE.
	if len(sess.sendTexts) != beforeTexts {
		t.Errorf("duplicate proposal must not emit a supersede SYSTEM NOTE; got new text(s): %+v",
			sess.sendTexts[beforeTexts:])
	}
	// MUST still ack the new call ID so Live does not block on it.
	if len(sess.toolResponses) != beforeAcks+1 {
		t.Errorf("duplicate proposal must ack the new call ID; got %d responses", len(sess.toolResponses))
	}
	newAck := sess.toolResponses[beforeAcks]
	if newAck.id != "c2" {
		t.Errorf("duplicate ack should target the new call ID; got id=%q", newAck.id)
	}
	if got, _ := newAck.result["status"].(string); got != "awaiting_confirmation" {
		t.Errorf("duplicate ack should carry awaiting_confirmation; got %q", got)
	}
	// Pending must NOT be swapped out.
	if gate.pending != firstPending {
		t.Errorf("pending must remain the original call; got %+v want %+v", gate.pending, firstPending)
	}
}

func TestSameProposalComparator(t *testing.T) {
	a := &genai.FunctionCall{Name: "setStatus", Args: map[string]any{"state": "standby"}}
	b := &genai.FunctionCall{Name: "setStatus", Args: map[string]any{"state": "standby"}}
	c := &genai.FunctionCall{Name: "setStatus", Args: map[string]any{"state": "live"}}
	d := &genai.FunctionCall{Name: "snapshotIncident", Args: map[string]any{"state": "standby"}}
	e := &genai.FunctionCall{Name: "setStatus"} // nil args

	if !sameProposal(a, b) {
		t.Error("identical name+args should match")
	}
	if sameProposal(a, c) {
		t.Error("different args should not match")
	}
	if sameProposal(a, d) {
		t.Error("different name should not match")
	}
	if !sameProposal(e, &genai.FunctionCall{Name: "setStatus", Args: map[string]any{}}) {
		t.Error("nil args should equal empty args map")
	}
	if sameProposal(nil, a) || sameProposal(a, nil) {
		t.Error("nil pointer should never match")
	}
}

// -----------------------------------------------------------------------------
// OnUtterance observer
// -----------------------------------------------------------------------------

// captureLog redirects the standard logger's output to a buffer for
// the duration of the test. Returns the buffer and a restore func.
func captureLog(t *testing.T) (*bytes.Buffer, func()) {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	return buf, func() { log.SetOutput(prev) }
}

func TestGateLogsDecisionForEveryEngagedUtterance(t *testing.T) {
	buf, restore := captureLog(t)
	defer restore()

	sess := newFakeGateSession()
	sess.tools["setStatus"] = &fakeTool{name: "setStatus", requiresConfirm: true}
	gate := &Gate{Session: sess, Wake: core.NewWakeWindow(1 * time.Minute)}

	// Open a proposal so the window is open and bare utterances are engaged.
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})

	cases := []struct {
		utter              string
		wantDecisionSubstr string
	}{
		{"maybe later", "decision=unclear"},
		{"confirm", "decision=confirm"},
		{"not sure", "decision=reject"},
	}

	// Reset the fake so the first confirm doesn't fire the tool
	// before we've seen all the log lines; we only care about the
	// decision log here.
	tool := sess.tools["setStatus"].(*fakeTool)
	tool.runCount = 0

	for i, tc := range cases {
		buf.Reset()
		gate.handleUtterance(tc.utter)
		got := buf.String()
		if !strings.Contains(got, tc.wantDecisionSubstr) {
			t.Errorf("case %d (%q): log missing %q; got: %s",
				i, tc.utter, tc.wantDecisionSubstr, got)
		}
		if !strings.Contains(got, tc.utter) {
			t.Errorf("case %d (%q): log should quote the utterance; got: %s",
				i, tc.utter, got)
		}
		// After the first confirm fires, re-open the proposal so
		// subsequent cases still have a pending slot (not strictly
		// required for the log assertion but keeps engagement live).
		if strings.Contains(tc.wantDecisionSubstr, "confirm") || strings.Contains(tc.wantDecisionSubstr, "reject") {
			gate.handleProposal(&genai.FunctionCall{ID: "c-again", Name: "setStatus"})
		}
	}
}

func TestGateDoesNotLogDecisionForIgnoredChatter(t *testing.T) {
	// Utterances outside engagement (no name, no window) must NOT
	// produce a decision log line — only the dashboard "you said"
	// trail, which is handled by OnUtterance separately.
	buf, restore := captureLog(t)
	defer restore()

	sess := newFakeGateSession()
	gate := &Gate{Session: sess} // no Wake

	gate.handleUtterance("yes please")
	if strings.Contains(buf.String(), "decision=") {
		t.Errorf("ignored chatter must not emit a decision log line; got: %s", buf.String())
	}
}

// -----------------------------------------------------------------------------
// Ordering / grace window
// -----------------------------------------------------------------------------

func TestGraceConfirmBeforeProposalFiresTool(t *testing.T) {
	// Operator's "do it" arrives at the gate BEFORE the proposal
	// does (same-frame race or cross-frame lag). The gate must cache
	// the confirmation and apply it when the matching proposal lands.
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	gate := &Gate{
		Session:     sess,
		Wake:        core.NewWakeWindow(1 * time.Minute),
		GraceWindow: 3 * time.Second,
	}
	gate.Wake.Refresh() // operator previously engaged

	// Confirmation lands first with no pending.
	gate.handleUtterance("do it")
	if tool.runCount != 0 {
		t.Fatalf("precondition: tool must not run before any proposal; runCount=%d", tool.runCount)
	}
	if gate.cachedDecision != core.DecisionConfirm {
		t.Fatalf("confirmation must be cached; got cachedDecision=%s", gate.cachedDecision)
	}

	// Proposal registers while cache is still fresh.
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})

	if tool.runCount != 1 {
		t.Errorf("grace window must auto-apply the cached confirm; runCount=%d", tool.runCount)
	}
	if gate.cachedDecision != core.DecisionUnclear {
		t.Errorf("cache must be cleared after grace-apply; got %s", gate.cachedDecision)
	}
}

func TestGraceRejectBeforeProposalCancels(t *testing.T) {
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	gate := &Gate{
		Session:     sess,
		Wake:        core.NewWakeWindow(1 * time.Minute),
		GraceWindow: 3 * time.Second,
	}
	gate.Wake.Refresh()

	gate.handleUtterance("cancel")
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})

	if tool.runCount != 0 {
		t.Errorf("cached rejection must prevent the tool from running; runCount=%d", tool.runCount)
	}
	// A SYSTEM NOTE should still be sent so the model knows.
	foundDeclined := false
	for _, msg := range sess.sendTexts {
		if strings.Contains(msg, "declined") {
			foundDeclined = true
			break
		}
	}
	if !foundDeclined {
		t.Errorf("cached rejection must emit a SYSTEM NOTE 'declined'; got %+v", sess.sendTexts)
	}
}

func TestGraceCacheExpiresAfterWindow(t *testing.T) {
	// Mock clock: operator confirms, then takes longer than the grace
	// window to repeat, then the proposal finally arrives. The cached
	// decision must NOT fire — it would be semantically disconnected.
	clock := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)

	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	gate := &Gate{
		Session:     sess,
		Wake:        core.NewWakeWindow(1 * time.Minute),
		GraceWindow: 3 * time.Second,
		Now:         func() time.Time { return clock },
	}
	gate.Wake.Refresh()

	gate.handleUtterance("do it")
	clock = clock.Add(5 * time.Second) // past grace
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})

	if tool.runCount != 0 {
		t.Errorf("stale cached decision must not auto-apply; runCount=%d", tool.runCount)
	}
	if gate.cachedDecision != core.DecisionUnclear {
		t.Error("stale cache must be cleared on expiry")
	}
}

func TestGraceDisabledWhenGraceWindowZero(t *testing.T) {
	// Regression: nil / zero GraceWindow must NOT cache a confirmation.
	sess := newFakeGateSession()
	tool := &fakeTool{name: "setStatus", requiresConfirm: true}
	sess.tools["setStatus"] = tool

	gate := &Gate{
		Session: sess,
		Wake:    core.NewWakeWindow(1 * time.Minute),
		// GraceWindow: 0 (disabled)
	}
	gate.Wake.Refresh()

	gate.handleUtterance("do it")
	if gate.cachedDecision != core.DecisionUnclear {
		t.Error("GraceWindow=0 must not cache decisions")
	}
	gate.handleProposal(&genai.FunctionCall{ID: "c1", Name: "setStatus"})
	if tool.runCount != 0 {
		t.Errorf("with grace disabled, the pre-proposal confirm must not fire; runCount=%d", tool.runCount)
	}
}

// TestSameFrameProposalAndConfirmFiresToolInBothOrderings pushes the
// proposal and the confirmation through the gate's actual Run loop and
// asserts the tool runs exactly once regardless of which channel wins
// the gate's select.
func TestSameFrameProposalAndConfirmFiresToolInBothOrderings(t *testing.T) {
	cases := []struct {
		name  string
		order []string // "call" or "utter"
	}{
		{"call then utter", []string{"call", "utter"}},
		{"utter then call", []string{"utter", "call"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := newFakeGateSession()
			tool := &fakeTool{name: "setStatus", requiresConfirm: true}
			sess.tools["setStatus"] = tool

			gate := &Gate{
				Session:     sess,
				Wake:        core.NewWakeWindow(1 * time.Minute),
				GraceWindow: 3 * time.Second,
			}
			gate.Wake.Refresh()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan struct{})
			go func() {
				gate.Run(ctx)
				close(done)
			}()

			for _, which := range tc.order {
				switch which {
				case "call":
					sess.toolCalls <- &genai.FunctionCall{ID: "c1", Name: "setStatus"}
				case "utter":
					sess.transcripts <- "do it"
				}
			}

			// Poll for the tool to have run exactly once.
			deadline := time.Now().Add(500 * time.Millisecond)
			for time.Now().Before(deadline) {
				if tool.runCount >= 1 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}

			if tool.runCount != 1 {
				t.Fatalf("tool must run exactly once regardless of channel order; runCount=%d", tool.runCount)
			}

			// Give the gate a moment, then cancel.
			time.Sleep(50 * time.Millisecond)
			cancel()
			close(sess.toolCalls)
			close(sess.transcripts)
			<-done
		})
	}
}

// -----------------------------------------------------------------------------

func TestOnUtteranceFiresBeforeEngagementCheck(t *testing.T) {
	// The dashboard observer must see every transcript, including
	// stray chatter that the gate ignores, so the operator can
	// actually debug why confirmations do not land.
	sess := newFakeGateSession()
	var seen []string
	gate := &Gate{
		Session:     sess,
		OnUtterance: func(text string) { seen = append(seen, text) },
	}

	// No pending, no Wake, no name — the gate ignores all of these
	// but the observer must still have been called.
	gate.handleUtterance("hey atlas")      // name only
	gate.handleUtterance("something else") // stray chatter
	gate.handleUtterance("yes")            // bare affirm

	if len(seen) != 3 {
		t.Fatalf("OnUtterance must fire for every utterance, got %d", len(seen))
	}
	for i, want := range []string{"hey atlas", "something else", "yes"} {
		if seen[i] != want {
			t.Errorf("seen[%d] = %q, want %q", i, seen[i], want)
		}
	}
}
