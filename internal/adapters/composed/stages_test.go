package composed

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWhisperTranscribesViaCLI(t *testing.T) {
	w := &Whisper{Bin: fakeBin(t, "whisper"), Model: writeFile(t, "ggml-fake.bin")}
	if err := w.Check(); err != nil {
		t.Fatalf("Check: %v", err)
	}
	got, err := w.Transcribe(context.Background(), speech(500*time.Millisecond))
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	// 0.5 s at 16 kHz; [BLANK_AUDIO] and (wind) stripped.
	if want := "heard 8000 samples"; got != want {
		t.Errorf("transcript = %q, want %q", got, want)
	}
}

func TestWhisperFailureSurfacesLastStderrLine(t *testing.T) {
	w := &Whisper{Bin: fakeBin(t, "fail"), Model: writeFile(t, "ggml-fake.bin")}
	_, err := w.Transcribe(context.Background(), speech(time.Second))
	if err == nil || !strings.Contains(err.Error(), "model exploded") {
		t.Errorf("want error carrying the CLI's last stderr line, got %v", err)
	}
}

func TestWhisperCheckGivesInstallHints(t *testing.T) {
	cases := []struct {
		name string
		w    *Whisper
		want string
	}{
		{"missing binary", &Whisper{Bin: "/nonexistent/whisper-cli", Model: "m.bin"}, "brew install whisper-cpp"},
		{"no model", &Whisper{Bin: fakeBin(t, "whisper")}, "WHISPER_MODEL"},
		{"unreadable model", &Whisper{Bin: fakeBin(t, "whisper"), Model: "/nonexistent/ggml.bin"}, "-whisper-model"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.w.Check()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Check() = %v, want mention of %q", err, tc.want)
			}
		})
	}
}

func TestCleanTranscript(t *testing.T) {
	cases := map[string]string{
		" Atlas, do it.\n":                "Atlas, do it.",
		"[BLANK_AUDIO]":                   "",
		" (silence) ":                     "",
		"[Music] Atlas\n  status  please": "Atlas status please",
	}
	for in, want := range cases {
		if got := cleanTranscript(in); got != want {
			t.Errorf("cleanTranscript(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSaySynthesizesAt24k(t *testing.T) {
	s := &Say{Bin: fakeBin(t, "say")}
	if err := s.Check(); err != nil {
		t.Fatalf("Check: %v", err)
	}
	pcm, err := s.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// 5 chars * 100 samples at the requested 24 kHz: no resampling.
	if want := 5 * 100 * bytesPerSample; len(pcm) != want {
		t.Errorf("len(pcm) = %d, want %d", len(pcm), want)
	}
}

func TestPiperResamplesTo24k(t *testing.T) {
	p := &Piper{Bin: fakeBin(t, "piper"), Voice: writeFile(t, "en_GB-fake.onnx")}
	if err := p.Check(); err != nil {
		t.Fatalf("Check: %v", err)
	}
	pcm, err := p.Synthesize(context.Background(), "hello")
	if err != nil {
		t.Fatalf("Synthesize: %v", err)
	}
	// 500 samples at 22.05 kHz -> 544 at 24 kHz.
	if want := 500 * 24000 / 22050 * bytesPerSample; len(pcm) != want {
		t.Errorf("len(pcm) = %d, want %d", len(pcm), want)
	}
}

func TestTTSCheckGivesInstallHints(t *testing.T) {
	cases := []struct {
		name  string
		stage Checker
		want  string
	}{
		{"say missing", &Say{Bin: "/nonexistent/say"}, "-tts=piper"},
		{"piper missing", &Piper{Bin: "/nonexistent/piper", Voice: "v.onnx"}, "piper-tts"},
		{"piper no voice", &Piper{Bin: fakeBin(t, "piper")}, "PIPER_VOICE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.stage.Check()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Check() = %v, want mention of %q", err, tc.want)
			}
		})
	}
}

func TestTTSFailureIsAnError(t *testing.T) {
	_, err := (&Say{Bin: fakeBin(t, "fail")}).Synthesize(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "model exploded") {
		t.Errorf("want error carrying stderr, got %v", err)
	}
}

func TestWAVRoundTrip(t *testing.T) {
	pcm := []byte{1, 2, 3, 4, 5, 6}
	var buf bytes.Buffer
	if err := writeWAV(&buf, pcm, 16000); err != nil {
		t.Fatal(err)
	}
	got, rate, err := readWAV(buf.Bytes())
	if err != nil || rate != 16000 || !bytes.Equal(got, pcm) {
		t.Errorf("readWAV = %v, %d, %v; want %v, 16000, nil", got, rate, err, pcm)
	}
}

func TestReadWAVSkipsPadChunkAndDownmixesStereo(t *testing.T) {
	got, rate, err := readWAV(wavWithPadChunk([]byte{9, 9}, 24000))
	if err != nil || rate != 24000 || !bytes.Equal(got, []byte{9, 9}) {
		t.Errorf("pad chunk: got %v, %d, %v", got, rate, err)
	}

	var buf bytes.Buffer
	_ = writeWAV(&buf, []byte{1, 0, 2, 0, 3, 0, 4, 0}, 8000)
	b := buf.Bytes()
	binary.LittleEndian.PutUint16(b[22:], 2) // channels = 2
	got, _, err = readWAV(b)
	if err != nil || !bytes.Equal(got, []byte{1, 0, 3, 0}) {
		t.Errorf("stereo downmix: got %v, %v; want left channel [1 0 3 0]", got, err)
	}
}

func TestReadWAVRejectsGarbage(t *testing.T) {
	if _, _, err := readWAV([]byte("not a wav at all")); err == nil {
		t.Error("want error for non-RIFF input")
	}
}

func TestResampleInterpolates(t *testing.T) {
	in := make([]byte, 4)
	binary.LittleEndian.PutUint16(in[0:], 0)
	binary.LittleEndian.PutUint16(in[2:], 100)
	out := resample(in, 1, 2) // 2 samples -> 4
	if len(out) != 8 {
		t.Fatalf("len = %d, want 8", len(out))
	}
	if mid := int16(binary.LittleEndian.Uint16(out[2:])); mid != 50 {
		t.Errorf("interpolated sample = %d, want 50", mid)
	}
	if same := resample(in, 24000, 24000); !bytes.Equal(same, in) {
		t.Error("same-rate resample must be a no-op")
	}
}

// writeFile creates a placeholder file standing in for a model or voice.
func writeFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
