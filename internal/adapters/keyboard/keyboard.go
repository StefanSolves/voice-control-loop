// Package keyboard is the terminal OperatorInput: single keystrokes in
// raw mode. 'b' injects a synthetic anomaly through the core, 'm'
// toggles push-to-talk, and 'q' / Ctrl-C quits.
package keyboard

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"

	"golang.org/x/term"

	"voice-control-loop/internal/ports"
)

var _ ports.OperatorInput = (*Keyboard)(nil)

// Keyboard reads keystrokes and turns them into operator commands.
type Keyboard struct {
	// PTT, if set, is toggled by 'm'.
	PTT ports.PushToTalk
	// OnQuit, if set, is called on 'q' or Ctrl-C.
	OnQuit func()

	cmds chan ports.OperatorCommand
}

// New returns a Keyboard. Either argument may be nil.
func New(ptt ports.PushToTalk, onQuit func()) *Keyboard {
	return &Keyboard{PTT: ptt, OnQuit: onQuit, cmds: make(chan ports.OperatorCommand, 8)}
}

func (k *Keyboard) Name() string                            { return "keyboard" }
func (k *Keyboard) Commands() <-chan ports.OperatorCommand { return k.cmds }

// Start puts stdin in raw mode and reads keystrokes until ctx is done
// or the operator quits. The returned restore function must be called
// on shutdown. If raw mode is unavailable (not a terminal) Start
// returns the error and reads nothing.
func (k *Keyboard) Start(ctx context.Context) (restore func(), err error) {
	restore, err = enterRawMode()
	if err != nil {
		return nil, err
	}
	go k.Read(ctx, os.Stdin)
	return restore, nil
}

// Read consumes single keystrokes from r until ctx is cancelled, r
// fails, or the operator presses 'q' / Ctrl-C.
func (k *Keyboard) Read(ctx context.Context, r io.Reader) {
	buf := make([]byte, 1)
	for {
		if ctx.Err() != nil {
			return
		}
		n, err := r.Read(buf)
		if err != nil {
			if ctx.Err() == nil && err != io.EOF {
				log.Printf("[keys] stdin read error: %v", err)
			}
			return
		}
		if n == 0 {
			continue
		}
		switch buf[0] {
		case 'b', 'B':
			select {
			case k.cmds <- ports.OperatorCommand{
				Kind:   ports.CommandInjectAnomaly,
				Text:   "stream segments arrived out of order",
				Source: "keyboard",
			}:
			case <-ctx.Done():
				return
			}
		case 'm', 'M':
			if k.PTT != nil {
				k.PTT.Toggle()
			}
		case 'q', 'Q', 0x03:
			log.Printf("[keys] exit key pressed")
			if k.OnQuit != nil {
				k.OnQuit()
			}
			return
		}
	}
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

// crlfWriter rewrites bare \n as \r\n so log output stays legible when
// the terminal is in raw mode (which disables onlcr translation).
type crlfWriter struct{ w io.Writer }

func (c *crlfWriter) Write(p []byte) (int, error) {
	if _, err := c.w.Write(bytes.ReplaceAll(p, []byte("\n"), []byte("\r\n"))); err != nil {
		return 0, err
	}
	return len(p), nil
}
