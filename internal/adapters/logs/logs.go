// Package logs is the log Notifier: it writes the operator-relevant
// notifications to the standard logger, giving a terminal-only view of
// the same stream the dashboard renders.
package logs

import (
	"fmt"
	"log"

	"voice-control-loop/internal/ports"
)

var _ ports.Notifier = (*Notifier)(nil)

// Notifier logs notifications. Gate and tool lines are skipped because
// the core's gate already logs every transition in more detail; raw
// health notifications are skipped because the matching log-style
// notification says the same thing.
type Notifier struct {
	// Logger defaults to the standard logger.
	Logger *log.Logger
}

func (n *Notifier) Notify(note ports.Notification) {
	line, ok := Format(note)
	if !ok {
		return
	}
	if n.Logger != nil {
		n.Logger.Print(line)
		return
	}
	log.Print(line)
}

// Format renders a notification as one log line, or reports false if
// this notifier skips it.
func Format(n ports.Notification) (string, bool) {
	switch n.Kind {
	case ports.NoteLog:
		if n.Source == "gate" || n.Source == "tool" {
			return "", false
		}
		return fmt.Sprintf("[%s] %s: %s", n.Source, n.Level, n.Message), true
	case ports.NoteStatus:
		return fmt.Sprintf("[status] %s (%s)", n.State, n.Message), true
	case ports.NoteAssistantSaid:
		return fmt.Sprintf("[atlas] %q", n.Text), true
	case ports.NoteMicState:
		return fmt.Sprintf("[mic] %s (%s)", n.State, n.Message), true
	}
	return "", false
}
