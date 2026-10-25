package composed

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// DefaultWhisperBin is the whisper.cpp CLI binary name.
const DefaultWhisperBin = "whisper-cli"

var _ interface {
	Transcriber
	Checker
} = (*Whisper)(nil)

// Whisper is the speech-to-text stage: it writes each utterance to a
// temporary WAV file and shells out to whisper.cpp's whisper-cli.
type Whisper struct {
	// Bin is the whisper-cli path or name on PATH. Empty means
	// DefaultWhisperBin.
	Bin string
	// Model is the path to a ggml model file, e.g. ggml-base.en.bin.
	Model string
	// Language is passed as -l. Empty means "en".
	Language string
}

func (w *Whisper) bin() string {
	if w.Bin == "" {
		return DefaultWhisperBin
	}
	return w.Bin
}

// Check reports a missing binary or model with what to install.
func (w *Whisper) Check() error {
	if _, err := exec.LookPath(w.bin()); err != nil {
		return fmt.Errorf("whisper binary %q not found. Install whisper.cpp (macOS: `brew install whisper-cpp`) "+
			"or point -whisper-bin / WHISPER_BIN at whisper-cli", w.bin())
	}
	if w.Model == "" {
		return fmt.Errorf("no whisper model set. Download one, e.g. ggml-base.en.bin from " +
			"https://huggingface.co/ggerganov/whisper.cpp, and pass -whisper-model or set WHISPER_MODEL")
	}
	if _, err := os.Stat(w.Model); err != nil {
		return fmt.Errorf("whisper model %q not readable: %v. Pass -whisper-model or set WHISPER_MODEL", w.Model, err)
	}
	return nil
}

// Transcribe runs whisper-cli on one 16 kHz mono s16le utterance and
// returns the cleaned transcript.
func (w *Whisper) Transcribe(ctx context.Context, pcm []byte) (string, error) {
	dir, err := os.MkdirTemp("", "vcl-stt-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)

	wavPath := filepath.Join(dir, "utterance.wav")
	f, err := os.Create(wavPath)
	if err != nil {
		return "", err
	}
	if err := writeWAV(f, pcm, InputSampleRate); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}

	lang := w.Language
	if lang == "" {
		lang = "en"
	}
	outBase := filepath.Join(dir, "utterance")
	cmd := exec.CommandContext(ctx, w.bin(),
		"-m", w.Model,
		"-f", wavPath,
		"-l", lang,
		"-nt",   // no timestamps
		"-np",   // no progress / system prints
		"-otxt", // write the transcript to <outBase>.txt
		"-of", outBase,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%s: %w: %s", w.bin(), err, lastLine(out))
	}
	txt, err := os.ReadFile(outBase + ".txt")
	if err != nil {
		return "", fmt.Errorf("%s wrote no transcript: %w", w.bin(), err)
	}
	return cleanTranscript(string(txt)), nil
}

// nonSpeech matches whisper's non-speech annotations such as
// [BLANK_AUDIO], [Music] or (silence).
var nonSpeech = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\)`)

// cleanTranscript strips non-speech annotations and collapses
// whitespace, so a silent tap yields "".
func cleanTranscript(s string) string {
	return strings.Join(strings.Fields(nonSpeech.ReplaceAllString(s, " ")), " ")
}

// lastLine is the final non-empty line of a command's output, for
// compact error messages.
func lastLine(out []byte) string {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	return string(lines[len(lines)-1])
}
