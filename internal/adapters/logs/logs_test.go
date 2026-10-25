package logs

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"voice-control-loop/internal/ports"
)

func TestNotifierWritesOperatorLinesAndSkipsDuplicates(t *testing.T) {
	var buf bytes.Buffer
	n := &Notifier{Logger: log.New(&buf, "", 0)}

	n.Notify(ports.Notification{Kind: ports.NoteAssistantSaid, Text: "all good"})
	n.Notify(ports.Notification{Kind: ports.NoteMicState, State: "open", Message: "open"})
	n.Notify(ports.Notification{Kind: ports.NoteStatus, State: "degraded", Message: "out of order"})
	n.Notify(ports.Notification{Kind: ports.NoteLog, Source: "monitor", Level: "warn", Message: "anomaly: x"})
	// Skipped: duplicated by the gate's own logs, or by the line above.
	n.Notify(ports.Notification{Kind: ports.NoteLog, Source: "gate", Level: "info", Message: "proposal"})
	n.Notify(ports.Notification{Kind: ports.NoteHealth, Health: &ports.HealthEvent{}})
	n.Notify(ports.Notification{Kind: ports.NoteCleared})

	want := []string{
		`[atlas] "all good"`,
		"[mic] open (open)",
		"[status] degraded (out of order)",
		"[monitor] warn: anomaly: x",
	}
	got := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(got) != len(want) {
		t.Fatalf("want %d lines, got %d:\n%s", len(want), len(got), buf.String())
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d: want %q, got %q", i, want[i], got[i])
		}
	}
}
