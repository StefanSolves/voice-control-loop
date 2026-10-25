// Package voice is the operator's voice. Mic capture (16 kHz) flows
// through the mic-isolation Gate into the core as an OperatorInput
// (audio commands), and the brain's speech (24 kHz) is played through
// the speaker as an AudioSink. Push-to-talk control is exposed as
// ports.PushToTalk for the keyboard and dashboard adapters.
package voice

import (
	"context"
	"fmt"

	"voice-control-loop/internal/ports"
)

var (
	_ ports.OperatorInput = (*Voice)(nil)
	_ ports.AudioSink     = (*Voice)(nil)
	_ ports.PushToTalk    = (*Voice)(nil)
)

// Options configures the voice adapter.
type Options struct {
	// PTT requires push-to-talk to send mic audio. When false the mic
	// is always open (half-duplex still applies).
	PTT bool
	// Observer, if set, is called on PTT open <-> closed transitions.
	Observer Observer
}

// Voice owns the mic and speaker devices and the gate between them.
type Voice struct {
	ctx    context.Context
	gate   *Gate
	player *Playback
	spkIn  chan<- []byte
	cmds   chan ports.OperatorCommand
}

// Start opens the mic and speaker and begins forwarding gated mic
// frames as audio commands. Devices close when ctx is done.
func Start(ctx context.Context, opts Options) (*Voice, error) {
	mode := ModePTT
	if !opts.PTT {
		mode = ModeAlwaysOpen
	}
	gate := NewGate(GateOptions{Mode: mode, Observer: opts.Observer})

	_, micOut, err := StartCapture(ctx)
	if err != nil {
		return nil, fmt.Errorf("mic: %w", err)
	}
	player, spkIn, err := StartPlayback(ctx)
	if err != nil {
		return nil, fmt.Errorf("speaker: %w", err)
	}

	v := &Voice{
		ctx:    ctx,
		gate:   gate,
		player: player,
		spkIn:  spkIn,
		cmds:   make(chan ports.OperatorCommand, 16),
	}
	go v.forwardMic(micOut)
	return v, nil
}

// forwardMic turns gated mic frames into audio commands. Dropped frames
// are silently discarded; logging each would be 50 lines/sec of noise.
func (v *Voice) forwardMic(frames <-chan []byte) {
	for {
		select {
		case <-v.ctx.Done():
			return
		case chunk, ok := <-frames:
			if !ok {
				return
			}
			if !v.gate.ShouldForward() {
				continue
			}
			select {
			case v.cmds <- ports.OperatorCommand{Kind: ports.CommandAudio, Audio: chunk}:
			case <-v.ctx.Done():
				return
			}
		}
	}
}

func (v *Voice) Name() string                            { return "voice" }
func (v *Voice) Commands() <-chan ports.OperatorCommand { return v.cmds }

// PlayAudio queues one chunk on the speaker. Every chunk refreshes the
// half-duplex window so Atlas's own voice bleeding through the room
// speaker cannot self-interrupt.
func (v *Voice) PlayAudio(pcm []byte) error {
	v.gate.NotifyAtlasSpoke()
	select {
	case v.spkIn <- pcm:
		return nil
	case <-v.ctx.Done():
		return v.ctx.Err()
	}
}

// FlushAudio drops queued speaker audio (the brain was interrupted).
func (v *Voice) FlushAudio() { v.player.Flush() }

func (v *Voice) Open()        { v.gate.Open() }
func (v *Voice) Close()       { v.gate.Close() }
func (v *Voice) Toggle() bool { return v.gate.Toggle() }

// PTTEnabled reports whether push-to-talk gates the mic.
func (v *Voice) PTTEnabled() bool { return v.gate.Mode() == ModePTT }
