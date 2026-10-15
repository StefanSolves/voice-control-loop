package main

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"

	"golang.org/x/term"
)

// anomalyTrigger is the subset of a monitor needed by the keypress
// loop. Both the simulated and real monitors satisfy it.
type anomalyTrigger interface {
	TriggerAnomaly(ctx context.Context, message string)
}

// micToggler is the subset of mic.Gate the keypress loop drives. Zero
// value is not useful; nil is tolerated (no 'm' handling).
type micToggler interface {
	Toggle() bool
}

// enterRawMode puts stdin in cbreak-like mode so a single keystroke is
// readable without pressing Enter. It also wraps the log writer to add
// \r before each \n, otherwise log lines staircase down the terminal in
// raw mode. Returns a restore function to be called on shutdown.
func enterRawMode() (restore func(), err error) {
	fd := int(os.Stdin.Fd())
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	originalLogWriter := log.Writer()
	log.SetOutput(&crlfWriter{w: originalLogWriter})

	return func() {
		_ = term.Restore(fd, oldState)
		log.SetOutput(originalLogWriter)
	}, nil
}

// watchKeys reads single keystrokes until ctx is cancelled or the user
// presses Ctrl-C or 'q'. 'b' injects a simulated stream anomaly via
// whichever monitor source is attached. 'm' toggles the mic gate if a
// micToggler is wired.
func watchKeys(ctx context.Context, cancel context.CancelFunc, mon anomalyTrigger, mic micToggler) {
	buf := make([]byte, 1)
	for {
		if ctx.Err() != nil {
			return
		}
		n, err := os.Stdin.Read(buf)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("[keys] stdin read error: %v", err)
			}
			return
		}
		if n == 0 {
			continue
		}
		switch buf[0] {
		case 'b', 'B':
			mon.TriggerAnomaly(ctx, "stream segments arrived out of order")
		case 'm', 'M':
			if mic != nil {
				mic.Toggle()
			}
		case 'q', 'Q', 0x03:
			log.Printf("[keys] exit key pressed")
			cancel()
			return
		}
	}
}

// crlfWriter rewrites bare \n as \r\n so log output stays legible when
// the terminal is in raw mode (which disables onlcr translation).
type crlfWriter struct{ w io.Writer }

func (c *crlfWriter) Write(p []byte) (int, error) {
	if _, err := c.w.Write(bytes.ReplaceAll(p, []byte("\n"), []byte("\r\n"))); err != nil {
		return 0, err
	}
	return len(p), nil
}
