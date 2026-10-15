package tools

import (
	"log"

	"google.golang.org/genai"
)

// SnapshotTool is a placeholder incident-capture tool. In a real system
// it would persist current state (last manifest, segment timeline,
// origin health, operator chat) for a postmortem. For P3a it logs and
// returns a stub snapshot id. Still routed through the human-in-the-loop
// confirm gate so Atlas cannot capture an incident without the operator
// saying so by name.
type SnapshotTool struct{}

func (SnapshotTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name: "snapshotIncident",
		Description: "Capture a snapshot of the current incident for the postmortem. " +
			"Call this when the operator asks to record what just happened after a " +
			"stream event. The user must still confirm by addressing Atlas by name " +
			"before the action takes effect.",
		Parameters: &genai.Schema{
			Type:       genai.TypeObject,
			Properties: map[string]*genai.Schema{},
		},
	}
}

// RequiresConfirmation returns true: capturing an incident is a
// side-effecting action and must pass the human-in-the-loop confirm gate.
func (SnapshotTool) RequiresConfirmation() bool { return true }

func (SnapshotTool) Run(args map[string]any) (map[string]any, error) {
	log.Printf("[tool] snapshotIncident (P3a placeholder, no external system wired)")
	return map[string]any{
		"status":      "ok",
		"snapshot_id": "snap-local-stub",
	}, nil
}
