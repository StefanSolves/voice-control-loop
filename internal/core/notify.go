package core

import (
	"fmt"

	"voice-control-loop/internal/ports"
)

// MultiNotifier fans one notification out to several notifiers, in
// order. Nil entries are skipped, and a nil or empty MultiNotifier
// discards everything.
type MultiNotifier []ports.Notifier

func (m MultiNotifier) Notify(n ports.Notification) {
	for _, target := range m {
		if target != nil {
			target.Notify(n)
		}
	}
}

// gateNotifications translates a gate transition into the
// notifications observers render. It never changes gate behaviour.
func gateNotifications(e GateEvent) []ports.Notification {
	logLine := func(source, level, msg string) ports.Notification {
		return ports.Notification{Kind: ports.NoteLog, Source: source, Level: level, Message: msg, When: e.When}
	}
	cleared := ports.Notification{Kind: ports.NoteCleared, When: e.When}

	switch e.Kind {
	case GateProposal:
		return []ports.Notification{
			{Kind: ports.NoteProposed, Tool: e.Tool, Args: e.Args, When: e.When},
			logLine("gate", ports.LevelInfo,
				fmt.Sprintf("proposal: %s%s | awaiting name + affirmative", e.Tool, argsString(e.Args))),
		}
	case GateConfirmation:
		return []ports.Notification{
			logLine("gate", ports.LevelOK, fmt.Sprintf("confirmed %s: %q", e.Tool, e.Text)),
		}
	case GateRejection:
		return []ports.Notification{
			logLine("gate", ports.LevelWarn, fmt.Sprintf("rejected %s: %q", e.Tool, e.Text)),
			cleared,
		}
	case GateSuperseded:
		return []ports.Notification{
			logLine("gate", ports.LevelInfo, fmt.Sprintf("superseded prior proposal: %s", e.Tool)),
		}
	case GateToolOK:
		verb := "executed"
		if e.Immediate {
			verb = "answered (read-only)"
		}
		out := []ports.Notification{
			logLine("tool", ports.LevelOK, fmt.Sprintf("%s %s: %s", e.Tool, verb, formatResult(e.Result))),
		}
		if !e.Immediate {
			out = append(out, cleared)
		}
		return out
	case GateToolError:
		errMsg := ""
		if e.Err != nil {
			errMsg = e.Err.Error()
		}
		verb := "error"
		if e.Immediate {
			verb = "read-only error"
		}
		out := []ports.Notification{
			logLine("tool", ports.LevelError, fmt.Sprintf("%s %s: %s", e.Tool, verb, errMsg)),
		}
		if !e.Immediate {
			out = append(out, cleared)
		}
		return out
	}
	return nil
}

func argsString(args map[string]any) string {
	if len(args) == 0 {
		return "()"
	}
	return "(" + formatResult(args) + ")"
}
