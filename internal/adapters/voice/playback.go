package voice

import (
	"context"
	"fmt"
	"sync"

	"github.com/gen2brain/malgo"
)

const (
	playbackSampleRate = 24000
	playbackChannels   = 1
)

// Playback owns a malgo output device and drains PCM chunks pushed onto
// its input channel. Expected format: 24 kHz mono signed 16-bit
// little-endian PCM (the ConversationProvider audio-out format).
type Playback struct {
	mctx   *malgo.AllocatedContext
	device *malgo.Device
	in     chan []byte

	mu       sync.Mutex
	residual []byte
}

// StartPlayback opens the default system output device and returns a
// channel the caller writes PCM bytes into.
func StartPlayback(ctx context.Context) (*Playback, chan<- []byte, error) {
	mctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, func(string) {})
	if err != nil {
		return nil, nil, fmt.Errorf("malgo init context: %w", err)
	}

	cfg := malgo.DefaultDeviceConfig(malgo.Playback)
	cfg.Playback.Format = malgo.FormatS16
	cfg.Playback.Channels = playbackChannels
	cfg.SampleRate = playbackSampleRate
	cfg.PeriodSizeInMilliseconds = 20
	cfg.Periods = 3
	cfg.Alsa.NoMMap = 1

	p := &Playback{
		mctx: mctx,
		in:   make(chan []byte, 32),
	}

	onSend := func(pOutput, _ []byte, frameCount uint32) {
		need := int(frameCount) * playbackChannels * 2
		written := 0

		p.mu.Lock()
		if len(p.residual) > 0 {
			n := copy(pOutput[written:need], p.residual)
			p.residual = p.residual[n:]
			written += n
		}
		p.mu.Unlock()

		for written < need {
			select {
			case chunk, ok := <-p.in:
				if !ok {
					zeroFill(pOutput[written:need])
					return
				}
				n := copy(pOutput[written:need], chunk)
				written += n
				if n < len(chunk) {
					p.mu.Lock()
					p.residual = append(p.residual, chunk[n:]...)
					p.mu.Unlock()
				}
			default:
				// No audio ready, output silence for the rest of this period.
				zeroFill(pOutput[written:need])
				return
			}
		}
	}

	device, err := malgo.InitDevice(mctx.Context, cfg, malgo.DeviceCallbacks{Data: onSend})
	if err != nil {
		_ = mctx.Uninit()
		mctx.Free()
		return nil, nil, fmt.Errorf("malgo init playback device: %w", err)
	}
	if err := device.Start(); err != nil {
		device.Uninit()
		_ = mctx.Uninit()
		mctx.Free()
		return nil, nil, fmt.Errorf("malgo start playback device: %w", err)
	}

	p.device = device

	go func() {
		<-ctx.Done()
		device.Uninit()
		_ = mctx.Uninit()
		mctx.Free()
	}()

	return p, p.in, nil
}

// Flush drops any buffered output. Call on a model-interrupted event
// to stop stale audio from continuing to play.
func (p *Playback) Flush() {
	p.mu.Lock()
	p.residual = p.residual[:0]
	p.mu.Unlock()
	for {
		select {
		case <-p.in:
		default:
			return
		}
	}
}

func zeroFill(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
