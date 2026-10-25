package composed

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Default text-to-speech binaries.
const (
	DefaultSayBin   = "say"
	DefaultPiperBin = "piper"
)

var (
	_ interface {
		Synthesizer
		Checker
	} = (*Say)(nil)
	_ interface {
		Synthesizer
		Checker
	} = (*Piper)(nil)
)

// Say is the zero-setup macOS text-to-speech stage.
type Say struct {
	// Bin is the say path or name on PATH. Empty means DefaultSayBin.
	Bin string
	// Voice is passed as -v when set (see `say -v '?'`).
	Voice string
}

func (s *Say) bin() string {
	if s.Bin == "" {
		return DefaultSayBin
	}
	return s.Bin
}

// Check reports a missing say binary.
func (s *Say) Check() error {
	if _, err := exec.LookPath(s.bin()); err != nil {
		return fmt.Errorf("%q not found. `say` ships with macOS; on other systems install Piper and use -tts=piper", s.bin())
	}
	return nil
}

// Synthesize speaks text into a 24 kHz WAV and returns its PCM.
func (s *Say) Synthesize(ctx context.Context, text string) ([]byte, error) {
	return synthesizeWAV(text, func(out string) *exec.Cmd {
		// Text arrives on stdin, so a reply starting with "-" is never
		// mistaken for a flag.
		args := []string{"-o", out, "--file-format=WAVE", fmt.Sprintf("--data-format=LEI16@%d", OutputSampleRate)}
		if s.Voice != "" {
			args = append(args, "-v", s.Voice)
		}
		return exec.CommandContext(ctx, s.bin(), args...)
	})
}

// Piper is the optional local neural text-to-speech stage
// (https://github.com/rhasspy/piper).
type Piper struct {
	// Bin is the piper path or name on PATH. Empty means DefaultPiperBin.
	Bin string
	// Voice is the path to a Piper .onnx voice model (its .onnx.json
	// config must sit next to it).
	Voice string
}

func (p *Piper) bin() string {
	if p.Bin == "" {
		return DefaultPiperBin
	}
	return p.Bin
}

// Check reports a missing binary or voice model with what to install.
func (p *Piper) Check() error {
	if _, err := exec.LookPath(p.bin()); err != nil {
		return fmt.Errorf("piper binary %q not found. Install it (`pipx install piper-tts`, or a release from "+
			"https://github.com/rhasspy/piper/releases) or point -piper-bin / PIPER_BIN at it", p.bin())
	}
	if p.Voice == "" {
		return fmt.Errorf("no piper voice set. Download a voice (.onnx + .onnx.json) from " +
			"https://huggingface.co/rhasspy/piper-voices and pass -piper-voice or set PIPER_VOICE")
	}
	if _, err := os.Stat(p.Voice); err != nil {
		return fmt.Errorf("piper voice %q not readable: %v. Pass -piper-voice or set PIPER_VOICE", p.Voice, err)
	}
	return nil
}

// Synthesize speaks text with Piper and returns 24 kHz PCM. Piper
// voices are usually 22.05 kHz, so the output is resampled.
func (p *Piper) Synthesize(ctx context.Context, text string) ([]byte, error) {
	return synthesizeWAV(text, func(out string) *exec.Cmd {
		return exec.CommandContext(ctx, p.bin(), "--model", p.Voice, "--output_file", out)
	})
}

// synthesizeWAV runs the command built by build with text on stdin,
// reads the WAV it wrote and returns mono PCM at OutputSampleRate.
func synthesizeWAV(text string, build func(outPath string) *exec.Cmd) ([]byte, error) {
	dir, err := os.MkdirTemp("", "vcl-tts-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	out := filepath.Join(dir, "reply.wav")
	cmd := build(out)
	cmd.Stdin = strings.NewReader(text)
	if output, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%s: %w: %s", filepath.Base(cmd.Path), err, lastLine(output))
	}
	b, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("%s wrote no audio: %w", filepath.Base(cmd.Path), err)
	}
	pcm, rate, err := readWAV(b)
	if err != nil {
		return nil, err
	}
	return resample(pcm, rate, OutputSampleRate), nil
}
