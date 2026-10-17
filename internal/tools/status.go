package tools

import (
	"log"

	"google.golang.org/genai"

	"voice-control-loop/internal/core"
)

// StatusTool is the operator's write handle on the single authoritative
// stream state. When Atlas confirms a setStatus call, Run writes to the
// shared state.Store with source "operator", which the dashboard
// subscribes to (status tile updates) and the stats tool reads from
// (getStreamStats returns the new state).
//
// Until a monitor event fires (anomaly or self-heal), the operator's
// value remains the authoritative state Atlas reports.
type StatusTool struct {
	Store *core.StatusStore
}

// Declaration returns the FunctionDeclaration advertised to Gemini Live.
func (t StatusTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name: "setStatus",
		Description: "Set the current operational status label. Call this when the user " +
			"has clearly asked for the status to change (for example 'standby', 'live', " +
			"'incident'). The user must still confirm by addressing Atlas by name before " +
			"the action takes effect. The new state becomes the authoritative value for " +
			"the dashboard and for getStreamStats until the next monitor event.",
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"state": {
					Type:        genai.TypeString,
					Description: "Short status label such as 'standby', 'live', or 'incident'.",
				},
			},
			Required: []string{"state"},
		},
	}
}

// RequiresConfirmation returns true: changing operational status is
// side-effecting and must pass the human-in-the-loop confirm gate.
func (StatusTool) RequiresConfirmation() bool { return true }

// Run writes the requested state to the shared store. If no store has
// been wired, Run still returns success so the demo keeps working, but
// logs a warning: the gate thinks the tool ran yet nothing on the
// dashboard or in getStreamStats will change.
func (t StatusTool) Run(args map[string]any) (map[string]any, error) {
	stateArg, _ := args["state"].(string)

	if t.Store == nil {
		log.Printf("[tool] setStatus: state=%q (no store wired; dashboard will NOT reflect this)", stateArg)
		return map[string]any{"status": "ok", "state": stateArg}, nil
	}

	snap := t.Store.Set(stateArg, "operator", "")
	log.Printf("[tool] setStatus: state=%q committed to store (source=operator)", snap.State)
	return map[string]any{
		"status": "ok",
		"state":  snap.State,
	}, nil
}
