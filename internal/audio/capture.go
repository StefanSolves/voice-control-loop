package audio

import (
	"context"
	"fmt"

	"github.com/gen2brain/malgo"
)

const (
	captureSampleRate = 16000
	captureChannels   = 1
)

// Capture owns a malgo input device and streams 16 kHz mono s16le PCM
// frames onto its output channel. The channel is closed when the
// context passed to StartCapture is cancelled.
type Capture struct {
	mctx   *malgo.AllocatedContext
	device *malgo.Device
	out    chan []byte
}

// StartCapture opens the default system input device at 16 kHz mono
// signed 16-bit little-endian PCM and begins streaming frames.
func StartCapture(ctx context.Context) (*Capture, <-chan []byte, error) {
	mctx, err := malgo.InitContext(nil, malgo.ContextConfig{}, func(string) {})
	if err != nil {
		return nil, nil, fmt.Errorf("malgo init context: %w", err)
	}

	cfg := malgo.DefaultDeviceConfig(malgo.Capture)
	cfg.Capture.Format = malgo.FormatS16
	cfg.Capture.Channels = captureChannels
	cfg.SampleRate = captureSampleRate
	cfg.PeriodSizeInMilliseconds = 20
	cfg.Periods = 3
	cfg.Alsa.NoMMap = 1

	out := make(chan []byte, 16)

	onRecv := func(_, pInput []byte, _ uint32) {
		// malgo reuses the backing buffer across callbacks, so copy
		// before handing the bytes to another goroutine.
		buf := make([]byte, len(pInput))
		copy(buf, pInput)
		select {
		case out <- buf:
		case <-ctx.Done():
		default:
			// Drop the frame rather than block the audio thread.
			// A full channel means the sender is stalled and
			// buffering further would only grow latency.
		}
	}

	device, err := malgo.InitDevice(mctx.Context, cfg, malgo.DeviceCallbacks{Data: onRecv})
	if err != nil {
		_ = mctx.Uninit()
		mctx.Free()
		return nil, nil, fmt.Errorf("malgo init capture device: %w", err)
	}

	if err := device.Start(); err != nil {
		device.Uninit()
		_ = mctx.Uninit()
		mctx.Free()
		return nil, nil, fmt.Errorf("malgo start capture device: %w", err)
	}

	c := &Capture{mctx: mctx, device: device, out: out}

	go func() {
		<-ctx.Done()
		device.Uninit()
		_ = mctx.Uninit()
		mctx.Free()
		close(out)
	}()

	return c, out, nil
}
