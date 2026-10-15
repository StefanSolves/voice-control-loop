package agent

import "google.golang.org/genai"

// Tool is the minimal contract between the agent session and the
// concrete tools the model is allowed to call. Declaration is passed
// verbatim to Gemini Live during session setup. Run executes the tool.
//
// RequiresConfirmation separates side-effecting tools (which must pass
// the human-in-the-loop confirm gate before running) from read-only
// query tools (which run immediately and return results to the model).
// The gate consults this method on every tool call to decide routing.
type Tool interface {
	Declaration() *genai.FunctionDeclaration
	Run(args map[string]any) (map[string]any, error)
	RequiresConfirmation() bool
}
