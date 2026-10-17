package agent

import (
	"context"
	"fmt"
	"log"
	"reflect"
	"sort"
	"strings"
	"time"

	"google.golang.org/genai"

	"voice-control-loop/internal/core"
)

// GateSession is the subset of Session the gate uses. *Session
// satisfies it. Exposed so tests can supply a fake session that
// records SendToolResponse / SendText / Tool lookups without touching
// a real Live connection.
type GateSession interface {
	SendToolResponse(id, name string, result map[string]any) error
	SendText(text string) error
	Tool(name string) (Tool, bool)
	ToolCallChan() <-chan *genai.FunctionCall
	UserTranscriptChan() <-chan string
}

// GateEventKind labels a transition in the gate state machine. These
// are exposed via Gate.OnEvent so consumers (dashboards, metrics) can
// mirror the gate's log output without re-implementing the state
// machine. They do not change behaviour.
type GateEventKind int

const (
	GateProposal GateEventKind = iota
	GateConfirmation
	GateRejection
	GateSuperseded
	GateToolOK
	GateToolError
)

func (k GateEventKind) String() string {
	switch k {
	case GateProposal:
		return "proposal"
	case GateConfirmation:
		return "confirmation"
	case GateRejection:
		return "rejection"
	case GateSuperseded:
		return "superseded"
	case GateToolOK:
		return "tool_ok"
	case GateToolError:
		return "tool_error"
	default:
		return "unknown"
	}
}

// GateEvent is the payload passed to Gate.OnEvent.
//
// Immediate is set on tool-ok / tool-error events that fired for a
// read-only tool that bypassed the confirm gate. Consumers can style
// those differently in logs or dashboards.
type GateEvent struct {
	Kind      GateEventKind
	Tool      string
	Args      map[string]any
	Text      string
	Result    map[string]any
	Err       error
	Immediate bool
	When      time.Time
}

// Gate owns the human-in-the-loop confirmation flow for tool calls.
//
// Ack-then-act contract (the fix for the "pending proposal stalls
// Live" bug): when the model calls a confirm-required tool, the gate
// immediately returns a provisional {status:"awaiting_confirmation"}
// SendToolResponse so Live unblocks and keeps streaming user audio
// and transcripts. The real action runs later, triggered by the
// operator's confirmation utterance; the model is informed of the
// outcome via a SYSTEM NOTE SendText turn.
//
// Fields:
//
//   - OnEvent, if set, is called synchronously for each state transition.
//     Must not block for long; dashboards should fan out to a hub.
//   - Wake, if set, implements the wake-then-converse engagement window.
//     If nil, every utterance must mention the name (legacy behaviour).
//   - Activity, if set, is pinged on user utterances and on gate
//     transitions so the heartbeat loop can suppress itself during
//     active conversation.
type Gate struct {
	Session GateSession
	OnEvent func(GateEvent)
	// OnUtterance, if set, is called for every user transcript the
	// gate receives, BEFORE the engagement check. This lets the
	// dashboard show "you said: ..." even for utterances the gate
	// ignores (stray room chatter outside an open wake window), which
	// is essential for debugging why a confirmation did not land.
	OnUtterance func(string)
	Wake        *core.WakeWindow
	Activity    *core.Tracker

	// GraceWindow allows a confirmation that lands slightly BEFORE a
	// matching proposal to still fire the action. The gate caches the
	// most recent engaged confirm/reject decision and applies it when
	// a proposal registers within this duration. Zero disables.
	//
	// Covers two races:
	//   - recvLoop pushes ToolCall and UserTranscript to separate
	//     channels; the gate's select can pick the transcript first.
	//   - The server delivers the transcript frame before the tool-call
	//     frame.
	GraceWindow time.Duration
	// Now overrides the clock. Defaults to time.Now; useful in tests.
	Now func() time.Time

	pending         *genai.FunctionCall
	cachedDecision  core.Decision
	cachedUtterance string
	cachedAt        time.Time
}

func (g *Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Run blocks until ctx is done, consuming tool-call proposals and user
// transcripts from the session.
func (g *Gate) Run(ctx context.Context) {
	toolCalls := g.Session.ToolCallChan()
	userTranscripts := g.Session.UserTranscriptChan()
	for {
		select {
		case <-ctx.Done():
			return
		case call, ok := <-toolCalls:
			if !ok {
				return
			}
			g.handleProposal(call)
		case utterance, ok := <-userTranscripts:
			if !ok {
				return
			}
			g.handleUtterance(utterance)
		}
	}
}

func (g *Gate) handleProposal(call *genai.FunctionCall) {
	// Read-only tools skip the confirm gate and run immediately so
	// Atlas has their result in time to speak it. The pending slot is
	// reserved for side-effecting tools and is left untouched here.
	if tool, ok := g.Session.Tool(call.Name); ok && !tool.RequiresConfirmation() {
		g.runImmediate(call, tool)
		return
	}

	// Duplicate proposal (same tool + same args) from a model that
	// re-emitted the call while waiting: keep the existing pending,
	// just ack the new call ID so Live does not block on it. No
	// supersede event, no SYSTEM NOTE, no churn.
	if g.pending != nil && sameProposal(g.pending, call) {
		log.Printf("[gate] duplicate proposal for %s; keeping existing pending", call.Name)
		if err := g.Session.SendToolResponse(call.ID, call.Name, map[string]any{
			"status": "awaiting_confirmation",
			"note":   "Duplicate of a proposal already pending; waiting on the same confirmation.",
		}); err != nil {
			log.Printf("[gate] send ack (duplicate): %v", err)
		}
		return
	}

	if g.pending != nil {
		log.Printf("[gate] superseding previous pending proposal: %s", g.pending.Name)
		g.emit(GateEvent{Kind: GateSuperseded, Tool: g.pending.Name, Args: g.pending.Args})
		// Inform the model that the earlier ack is no longer binding.
		// We cannot send a second SendToolResponse for the old call
		// (we already acked it); the SYSTEM NOTE is how the model
		// learns the outcome.
		if err := g.Session.SendText(fmt.Sprintf(
			"SYSTEM NOTE: previous proposal %q was superseded by a newer proposal. No action was taken on the previous one.",
			g.pending.Name)); err != nil {
			log.Printf("[gate] send text (superseded): %v", err)
		}
	}
	g.pending = call

	// Opening the wake window on a proposal lets the operator reply
	// with a bare "yes" / "do it" without having to repeat "Atlas".
	// Without this the operator naturally answers "yes" to Atlas's
	// question, the gate ignores it (no name, window not open), and
	// the action never runs.
	if g.Wake != nil {
		g.Wake.Refresh()
	}

	stateArg, _ := call.Args["state"].(string)
	log.Printf("[gate] proposal: %s(state=%q) from Atlas. awaiting confirmation (name + affirmative, or window + affirmative).",
		call.Name, stateArg)
	g.emit(GateEvent{Kind: GateProposal, Tool: call.Name, Args: call.Args})

	// Ack-then-act: immediately respond so the Live session unblocks
	// and the operator's spoken "yes" can flow through as a user
	// transcript. The real action runs when the operator confirms.
	if err := g.Session.SendToolResponse(call.ID, call.Name, map[string]any{
		"status": "awaiting_confirmation",
		"note":   "Operator has been asked to confirm. Narrate the proposal and keep listening.",
	}); err != nil {
		log.Printf("[gate] send ack: %v", err)
	}

	// If the operator confirmed/rejected JUST BEFORE this proposal
	// registered (same-frame race, or cross-frame lag), apply that
	// decision now rather than waiting for them to repeat.
	g.applyCachedDecisionIfFresh()
}

// sameProposal reports whether two proposals carry the same tool and
// semantically-equal args. Nil-safe: nil arg maps are treated as empty.
func sameProposal(a, b *genai.FunctionCall) bool {
	if a == nil || b == nil {
		return false
	}
	if a.Name != b.Name {
		return false
	}
	aArgs := a.Args
	if aArgs == nil {
		aArgs = map[string]any{}
	}
	bArgs := b.Args
	if bArgs == nil {
		bArgs = map[string]any{}
	}
	return reflect.DeepEqual(aArgs, bArgs)
}

func (g *Gate) runImmediate(call *genai.FunctionCall, tool Tool) {
	log.Printf("[gate] immediate (read-only) tool: %s", call.Name)
	result, err := tool.Run(call.Args)
	if err != nil {
		log.Printf("[gate] immediate tool error: %v", err)
		g.emit(GateEvent{Kind: GateToolError, Tool: call.Name, Args: call.Args, Err: err, Immediate: true})
		if sendErr := g.Session.SendToolResponse(call.ID, call.Name, map[string]any{
			"status": "error",
			"error":  err.Error(),
		}); sendErr != nil {
			log.Printf("[gate] send tool response (immediate error): %v", sendErr)
		}
		return
	}
	log.Printf("[gate] immediate tool executed: %s", call.Name)
	g.emit(GateEvent{Kind: GateToolOK, Tool: call.Name, Args: call.Args, Result: result, Immediate: true})
	if err := g.Session.SendToolResponse(call.ID, call.Name, result); err != nil {
		log.Printf("[gate] send tool response (immediate ok): %v", err)
	}
}

func (g *Gate) handleUtterance(text string) {
	// Every received utterance counts as "the user spoke" for the
	// activity tracker (heartbeat suppression) and gets surfaced to
	// the dashboard observer BEFORE the engagement check so the
	// operator can see what the gate received even when the gate
	// chooses to ignore it.
	if g.Activity != nil {
		g.Activity.Touch()
	}
	if g.OnUtterance != nil {
		g.OnUtterance(text)
	}

	// Engagement: the operator must either address Atlas by name OR
	// already be inside an open wake window. Stray room chatter with
	// no name and no open window is ignored even if it contains
	// affirmative or negative words.
	hasName := core.NameMentioned(text)
	windowActive := g.Wake != nil && g.Wake.Active()
	if !hasName && !windowActive {
		return
	}
	if g.Wake != nil {
		g.Wake.Refresh()
	}

	// Log the matcher decision for every engaged utterance, even if
	// nothing is pending, so STT mishears are visible in the logs and
	// on the dashboard transcript trail.
	decision := core.MatchConfirmation(text)
	log.Printf("[gate] decision=%s for %q", decision, text)

	if g.pending == nil {
		// Grace: cache a confirm or reject that landed BEFORE a
		// matching proposal registered. applyCachedDecision on the
		// next handleProposal picks it up if still fresh.
		if g.GraceWindow > 0 && (decision == core.DecisionConfirm || decision == core.DecisionReject) {
			g.cachedDecision = decision
			g.cachedUtterance = text
			g.cachedAt = g.now()
			log.Printf("[gate] cached %s for %q (no pending; grace=%s)",
				decision, text, g.GraceWindow)
		}
		return
	}
	g.processDecision(decision, text)
}

// processDecision runs the confirm / reject body for a decision when a
// proposal is pending. Shared between the normal path (handleUtterance
// with pending set) and the grace-apply path (handleProposal picking
// up a cached pre-proposal decision).
func (g *Gate) processDecision(decision core.Decision, text string) {
	switch decision {
	case core.DecisionConfirm:
		log.Printf("[gate] confirmation accepted: %q", text)
		call := g.pending
		g.pending = nil
		g.emit(GateEvent{Kind: GateConfirmation, Tool: call.Name, Args: call.Args, Text: text})

		tool, ok := g.Session.Tool(call.Name)
		if !ok {
			err := fmt.Errorf("unknown tool at confirmation time: %s", call.Name)
			log.Printf("[gate] %v", err)
			g.emit(GateEvent{Kind: GateToolError, Tool: call.Name, Args: call.Args, Err: err})
			if sendErr := g.Session.SendText(fmt.Sprintf(
				"SYSTEM NOTE: operator confirmed %s but the client could not find a handler for it. No action was taken.",
				call.Name)); sendErr != nil {
				log.Printf("[gate] send text (unknown tool): %v", sendErr)
			}
			return
		}

		result, err := tool.Run(call.Args)
		if err != nil {
			log.Printf("[gate] tool error: %v. tool did NOT execute cleanly.", err)
			g.emit(GateEvent{Kind: GateToolError, Tool: call.Name, Args: call.Args, Err: err})
			if sendErr := g.Session.SendText(fmt.Sprintf(
				"SYSTEM NOTE: operator confirmed %s but it errored: %s. Tell the operator briefly what failed.",
				call.Name, err.Error())); sendErr != nil {
				log.Printf("[gate] send text (tool error): %v", sendErr)
			}
			return
		}
		log.Printf("[gate] tool executed: %s", call.Name)
		g.emit(GateEvent{Kind: GateToolOK, Tool: call.Name, Args: call.Args, Result: result})

		if err := g.Session.SendText(fmt.Sprintf(
			"SYSTEM NOTE: operator confirmed and %s was applied. Result: %s. Acknowledge briefly.",
			call.Name, formatResult(result))); err != nil {
			log.Printf("[gate] send text (ok): %v", err)
		}
	case core.DecisionReject:
		log.Printf("[gate] confirmation rejected: %q. tool NOT executed.", text)
		call := g.pending
		g.pending = nil
		g.emit(GateEvent{Kind: GateRejection, Tool: call.Name, Args: call.Args, Text: text})
		if err := g.Session.SendText(fmt.Sprintf(
			"SYSTEM NOTE: operator declined %s. No action was taken. Acknowledge briefly.",
			call.Name)); err != nil {
			log.Printf("[gate] send text (reject): %v", err)
		}
	case core.DecisionUnclear:
		// Neither confirms nor rejects. Stay pending; next utterance decides.
	}
}

// applyCachedDecisionIfFresh runs any cached decision from a
// confirmation that landed just before a proposal, as long as it's
// still inside the grace window. Called from handleProposal AFTER the
// ack has been sent, so the model stays coherent on tool-response IDs.
func (g *Gate) applyCachedDecisionIfFresh() {
	if g.cachedDecision == core.DecisionUnclear {
		return
	}
	age := g.now().Sub(g.cachedAt)
	if age > g.GraceWindow {
		log.Printf("[gate] cached %s for %q expired (%s > grace %s); dropping",
			g.cachedDecision, g.cachedUtterance, age, g.GraceWindow)
		g.cachedDecision = core.DecisionUnclear
		g.cachedUtterance = ""
		return
	}
	decision := g.cachedDecision
	utter := g.cachedUtterance
	g.cachedDecision = core.DecisionUnclear
	g.cachedUtterance = ""
	log.Printf("[gate] grace-apply: cached %s for %q within window (age=%s)",
		decision, utter, age)
	g.processDecision(decision, utter)
}

func (g *Gate) emit(e GateEvent) {
	// Mirror pending/resolve transitions into the activity tracker so
	// the heartbeat loop can detect "proposal in flight" without
	// peeking at Gate's internal state.
	if g.Activity != nil {
		g.Activity.Touch()
		switch e.Kind {
		case GateProposal:
			g.Activity.SetProposalPending(true)
		case GateConfirmation, GateRejection, GateToolOK, GateToolError:
			g.Activity.SetProposalPending(false)
		}
	}
	if g.OnEvent == nil {
		return
	}
	if e.When.IsZero() {
		e.When = time.Now()
	}
	g.OnEvent(e)
}

// formatResult renders a tool-result map in a compact, deterministic
// form suitable for inclusion in a SYSTEM NOTE text turn. Keys are
// sorted so repeated runs produce identical prompts.
func formatResult(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, m[k]))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
