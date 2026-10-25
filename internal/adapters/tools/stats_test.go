package tools

import (
	"testing"
	"time"

	"voice-control-loop/internal/ports"
	"voice-control-loop/internal/adapters/stats"
)

func healthy() string { return stats.StateHealthy }

func TestStatsToolIsReadOnly(t *testing.T) {
	tool := StatsTool{}
	if tool.RequiresConfirmation() {
		t.Fatal("StatsTool.RequiresConfirmation() must be false; read-only tools skip the confirm gate")
	}
}

func TestStatsToolDeclarationBasics(t *testing.T) {
	tool := StatsTool{}
	d := tool.Spec()
	if d.Name != "getStreamStats" {
		t.Errorf("want name=getStreamStats, got %q", d.Name)
	}
	if d.Description == "" {
		t.Error("description must not be empty; the model uses it to decide when to call")
	}
	if d.Parameters == nil {
		t.Fatal("parameters schema should be set (even if empty)")
	}
}

func TestStatsToolRunReturnsLiveFigures(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	clock := now
	s := stats.New(stats.Options{
		StateFn:   healthy,
		TickEvery: time.Second,
		Now:       func() time.Time { return clock },
	})

	// Trigger an incident at a known time via the public RecordEvent path.
	incidentAt := now.Add(10 * time.Second)
	s.RecordEvent(ports.HealthEvent{Kind: ports.HealthAnomaly, When: incidentAt})

	// Advance the clock so uptime > 0.
	clock = now.Add(45 * time.Second)

	tool := StatsTool{Stats: s}
	result, err := tool.Run(nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got, _ := result["state"].(string); got != "healthy" {
		t.Errorf("state: want healthy, got %q", got)
	}
	if got, _ := result["uptime_seconds"].(int64); got != 45 {
		t.Errorf("uptime_seconds: want 45, got %v", result["uptime_seconds"])
	}
	if got, _ := result["incident_count"].(int64); got != 1 {
		t.Errorf("incident_count: want 1, got %v", result["incident_count"])
	}
	if _, ok := result["last_incident_at"].(string); !ok {
		t.Errorf("last_incident_at: want RFC3339 string, got %T", result["last_incident_at"])
	}
}

func TestStatsToolRunWithoutIncidentOmitsIncidentFields(t *testing.T) {
	s := stats.New(stats.Options{
		StateFn: healthy,
	})
	tool := StatsTool{Stats: s}
	result, err := tool.Run(nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, present := result["last_incident_at"]; present {
		t.Error("last_incident_at should be absent when no incident has fired")
	}
	if _, present := result["seconds_since_last_incident"]; present {
		t.Error("seconds_since_last_incident should be absent when no incident has fired")
	}
}
