package keyboard

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"voice-control-loop/internal/ports"
	"voice-control-loop/internal/ports/portstest"
)

func TestKeysMapToCommandsPTTAndQuit(t *testing.T) {
	ptt := &portstest.PushToTalk{}
	quits := 0
	k := New(ptt, func() { quits++ })

	// 'x' is ignored; 'q' stops reading, so the trailing 'b' is never seen.
	k.Read(context.Background(), strings.NewReader("bmMxBqb"))

	if _, _, toggles := ptt.Counts(); toggles != 2 {
		t.Errorf("'m'/'M' should toggle PTT twice, got %d", toggles)
	}
	if quits != 1 {
		t.Errorf("'q' should quit once, got %d", quits)
	}
	if got := len(k.cmds); got != 2 {
		t.Fatalf("want 2 inject commands before quit, got %d", got)
	}
	cmd := <-k.Commands()
	if cmd.Kind != ports.CommandInjectAnomaly || cmd.Source != "keyboard" || cmd.Text == "" {
		t.Errorf("unexpected command: %+v", cmd)
	}
}

func TestCtrlCQuits(t *testing.T) {
	quit := false
	New(nil, func() { quit = true }).Read(context.Background(), bytes.NewReader([]byte{0x03}))
	if !quit {
		t.Error("Ctrl-C (0x03) should quit")
	}
}

func TestCRLFWriter(t *testing.T) {
	var buf bytes.Buffer
	n, err := (&crlfWriter{w: &buf}).Write([]byte("a\nb\n"))
	if err != nil || n != 4 {
		t.Fatalf("Write: n=%d err=%v; want n=len(input)", n, err)
	}
	if got := buf.String(); got != "a\r\nb\r\n" {
		t.Errorf("want CRLF line endings, got %q", got)
	}
}
