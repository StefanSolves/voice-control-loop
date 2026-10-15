package tools

import (
	"log"
	"time"

	"google.golang.org/genai"

	"voice-control-loop/internal/stats"
)

// StatsTool is a read-only tool that returns live stream statistics
// from the stats layer. It bypasses the human-in-the-loop confirm gate
// so Atlas can call it inline during a status update and ground every
// figure he says in real data.
type StatsTool struct {
	Stats *stats.Stats
}

func (t StatsTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name: "getStreamStats",
		Description: "Return the current stream statistics: state, uptime in seconds, " +
			"segments served since start, total incident count, and the time of the " +
			"last incident. Call this whenever you need real numbers for a status " +
			"update. Never invent these figures.",
		Parameters: &genai.Schema{
			Type:       genai.TypeObject,
			Properties: map[string]*genai.Schema{},
		},
	}
}

// RequiresConfirmation returns false: getStreamStats is read-only and
// must run immediately so Atlas can quote the real numbers in his
// response rather than waiting on a confirm turn.
func (t StatsTool) RequiresConfirmation() bool { return false }

func (t StatsTool) Run(_ map[string]any) (map[string]any, error) {
	if t.Stats == nil {
		return nil, nil
	}
	snap := t.Stats.Snapshot()
	result := map[string]any{
		"state":           snap.State,
		"uptime_seconds":  snap.UptimeSeconds,
		"segments_served": snap.SegmentsServed,
		"incident_count":  snap.IncidentCount,
		"started_at":      snap.StartedAt.UTC().Format(time.RFC3339),
	}
	if snap.LastIncidentAt != nil {
		result["last_incident_at"] = snap.LastIncidentAt.UTC().Format(time.RFC3339)
		result["seconds_since_last_incident"] = int64(time.Since(*snap.LastIncidentAt).Seconds())
	}
	log.Printf("[tool] getStreamStats: state=%s uptime=%ds segments=%d incidents=%d",
		snap.State, snap.UptimeSeconds, snap.SegmentsServed, snap.IncidentCount)
	return result, nil
}
