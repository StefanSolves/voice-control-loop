package composed

// The single set of fakes for this package's tests: in-memory stage
// doubles (fakeSTT, fakeLLM, fakeTTS) and stand-ins for the external
// whisper-cli / say / piper binaries.
//
// The fake binaries are this test binary itself. fakeBin symlinks it
// under a recognisable name; TestMain sees that name in os.Args[0] and
// behaves like the real tool instead of running tests.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"voice-control-loop/internal/ports"
)

const fakeBinPrefix = "fake-bin-"

func TestMain(m *testing.M) {
	if name := filepath.Base(os.Args[0]); strings.HasPrefix(name, fakeBinPrefix) {
		os.Exit(runFakeBin(strings.TrimPrefix(name, fakeBinPrefix), os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeBin returns the path of a fake external binary of the given kind
// ("whisper", "say", "piper" or "fail").
func fakeBin(t *testing.T, kind string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), fakeBinPrefix+kind)
	if err := os.Symlink(self, path); err != nil {
		t.Fatal(err)
	}
	return path
}

// runFakeBin emulates the external tools closely enough to exercise
// the real argument building, temp-file handling and WAV parsing.
func runFakeBin(kind string, args []string) int {
	flagVal := func(name string) string {
		for i, a := range args {
			if a == name && i+1 < len(args) {
				return args[i+1]
			}
			if v, ok := strings.CutPrefix(a, name+"="); ok {
				return v
			}
		}
		return ""
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(os.Stderr, format+"\n", a...)
		return 1
	}

	switch kind {
	case "whisper":
		// whisper-cli -m model -f in.wav ... -otxt -of base: reports
		// how many samples it heard, wrapped in non-speech noise the
		// adapter must strip.
		b, err := os.ReadFile(flagVal("-f"))
		if err != nil {
			return fail("read input: %v", err)
		}
		pcm, rate, err := readWAV(b)
		if err != nil || rate != InputSampleRate {
			return fail("bad input wav: rate=%d err=%v", rate, err)
		}
		txt := fmt.Sprintf(" [BLANK_AUDIO]\n heard %d samples (wind)\n", len(pcm)/bytesPerSample)
		if err := os.WriteFile(flagVal("-of")+".txt", []byte(txt), 0o644); err != nil {
			return fail("write txt: %v", err)
		}
		return 0
	case "say", "piper":
		// Text on stdin; 100 samples of tone per character at the
		// requested rate (say) or Piper's usual 22.05 kHz, written as
		// a WAV with an extra chunk before "data" like real say.
		text, _ := io.ReadAll(os.Stdin)
		rate, out := 22050, flagVal("--output_file")
		if kind == "say" {
			out = flagVal("-o")
			_, r, _ := strings.Cut(flagVal("--data-format"), "@")
			rate, _ = strconv.Atoi(r)
		}
		if out == "" || rate == 0 {
			return fail("missing output path or rate")
		}
		pcm := bytes.Repeat([]byte{0x10, 0x20}, 100*len(strings.TrimSpace(string(text))))
		if err := os.WriteFile(out, wavWithPadChunk(pcm, rate), 0o644); err != nil {
			return fail("write wav: %v", err)
		}
		return 0
	case "fail":
		return fail("fake failure\nmodel exploded")
	}
	return fail("unknown fake bin %q", kind)
}

// wavWithPadChunk builds a WAV whose data chunk follows an odd-sized
// FLLR chunk, mimicking macOS say and exercising word alignment.
func wavWithPadChunk(pcm []byte, rate int) []byte {
	var buf bytes.Buffer
	_ = writeWAV(&buf, pcm, rate)
	b := buf.Bytes()
	pad := []byte("FLLR\x03\x00\x00\x00abc\x00")
	out := append([]byte{}, b[:36]...)
	out = append(out, pad...)
	return append(out, b[36:]...)
}

// -----------------------------------------------------------------------------
// Stage doubles
// -----------------------------------------------------------------------------

// fakeSTT returns scripted transcripts in order, then "".
type fakeSTT struct {
	mu      sync.Mutex
	script  []string
	heard   [][]byte
	checkEr error
}

func (f *fakeSTT) Check() error { return f.checkEr }

func (f *fakeSTT) Transcribe(_ context.Context, pcm []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heard = append(f.heard, pcm)
	if len(f.script) == 0 {
		return "", nil
	}
	s := f.script[0]
	f.script = f.script[1:]
	return s, nil
}

func (f *fakeSTT) Heard() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.heard...)
}

// fakeLLM answers via OnText / OnResults; by default it echoes text
// turns and stays silent after tool results. It records every input.
type fakeLLM struct {
	OnText    func(text string) (string, []ports.ToolCall)
	OnResults func(res []ports.ToolResult) (string, []ports.ToolCall)
	OpenErr   error

	mu      sync.Mutex
	cfg     ports.ConversationConfig
	texts   []string
	results [][]ports.ToolResult
}

func (f *fakeLLM) Open(_ context.Context, cfg ports.ConversationConfig) error {
	f.mu.Lock()
	f.cfg = cfg
	f.mu.Unlock()
	return f.OpenErr
}

func (f *fakeLLM) SendText(_ context.Context, text string) (string, []ports.ToolCall, error) {
	f.mu.Lock()
	f.texts = append(f.texts, text)
	f.mu.Unlock()
	if f.OnText != nil {
		reply, calls := f.OnText(text)
		return reply, calls, nil
	}
	return "echo: " + text, nil, nil
}

func (f *fakeLLM) SendToolResults(_ context.Context, res []ports.ToolResult) (string, []ports.ToolCall, error) {
	f.mu.Lock()
	f.results = append(f.results, res)
	f.mu.Unlock()
	if f.OnResults != nil {
		reply, calls := f.OnResults(res)
		return reply, calls, nil
	}
	return "", nil, nil
}

func (f *fakeLLM) Config() ports.ConversationConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cfg
}

func (f *fakeLLM) Texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.texts...)
}

func (f *fakeLLM) Results() [][]ports.ToolResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]ports.ToolResult(nil), f.results...)
}

// fakeTTS returns ttsBytesPerChar bytes of PCM per character spoken.
type fakeTTS struct {
	mu     sync.Mutex
	spoken []string
}

const ttsBytesPerChar = 100

func (f *fakeTTS) Synthesize(_ context.Context, text string) ([]byte, error) {
	f.mu.Lock()
	f.spoken = append(f.spoken, text)
	f.mu.Unlock()
	return make([]byte, ttsBytesPerChar*len(text)), nil
}

func (f *fakeTTS) Spoken() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.spoken...)
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

// speech is d of 16 kHz operator audio.
func speech(d time.Duration) []byte { return make([]byte, pcmBytes(InputSampleRate, d)) }

// say pushes one PTT utterance through p the way the voice adapter and
// its observer do: open, 20 ms frames, close.
func say(p *Provider, d time.Duration) {
	p.BeginUtterance()
	pcm := speech(d)
	frame := pcmBytes(InputSampleRate, 20*time.Millisecond)
	for len(pcm) > 0 {
		n := min(frame, len(pcm))
		_ = p.SendAudio(pcm[:n])
		pcm = pcm[n:]
	}
	p.EndUtterance()
}

// connect builds and connects a provider with fast test timings.
func connect(t *testing.T, opts Options) (*Provider, context.CancelFunc) {
	t.Helper()
	if opts.SettleDelay == 0 {
		opts.SettleDelay = 5 * time.Millisecond
	}
	p := New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := p.Connect(ctx, ports.ConversationConfig{SystemInstruction: "be Atlas"}); err != nil {
		t.Fatalf("connect: %v", err)
	}
	return p, cancel
}

// nextEvent waits for one control-plane event.
func nextEvent(t *testing.T, p *Provider) ports.ConversationEvent {
	t.Helper()
	select {
	case ev := <-p.Events():
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a conversation event")
		return ports.ConversationEvent{}
	}
}

// drainAudio counts AudioOut bytes until it has been quiet for 50 ms.
func drainAudio(p *Provider) int {
	total := 0
	for {
		select {
		case pcm := <-p.AudioOut():
			total += len(pcm)
		case <-time.After(50 * time.Millisecond):
			return total
		}
	}
}
