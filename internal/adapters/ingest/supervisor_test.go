package ingest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBuildFFmpegArgsIncludesExpectedFlags(t *testing.T) {
	args := BuildFFmpegArgs("0.0.0.0:1935", "live", "/tmp/vcl-out")

	joined := strings.Join(args, " ")
	for _, want := range []string{
		"-listen 1",
		"-timeout -1",
		"rtmp://0.0.0.0:1935/live",
		"-c:v copy",
		"-c:a aac",
		"-f hls",
		"-hls_time 2",
		"-hls_list_size 6",
		"-hls_flags delete_segments+independent_segments+append_list+program_date_time+omit_endlist",
		"-hls_segment_filename /tmp/vcl-out/seg_%05d.ts",
		"/tmp/vcl-out/index.m3u8",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing flag/segment %q in: %s", want, joined)
		}
	}
}

func TestBuildFFmpegArgsStripsAppNameSlashes(t *testing.T) {
	args := BuildFFmpegArgs("127.0.0.1:1936", "/live/", "/tmp/x")
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "rtmp://127.0.0.1:1936/live") {
		t.Errorf("app name slashes not trimmed; got: %s", joined)
	}
}

func TestNewValidatesRequiredFields(t *testing.T) {
	if _, err := New(Options{RTMPAddr: "0.0.0.0:1935"}); err == nil {
		t.Error("expected error when OutputDir is missing")
	}
	if _, err := New(Options{OutputDir: "/tmp/x"}); err == nil {
		t.Error("expected error when RTMPAddr is missing")
	}
	s, err := New(Options{OutputDir: "/tmp/x", RTMPAddr: "0.0.0.0:1935"})
	if err != nil {
		t.Fatalf("valid options rejected: %v", err)
	}
	if s.opts.AppName != "live" || s.opts.FFmpegPath != "ffmpeg" {
		t.Errorf("defaults not applied: %+v", s.opts)
	}
	if s.opts.RestartBackoff <= 0 || s.opts.StopGrace <= 0 {
		t.Errorf("time defaults not applied: %+v", s.opts)
	}
}

func TestSupervisorRestartsOnExit(t *testing.T) {
	// Use /usr/bin/true (immediate clean exit) as the "ffmpeg" so we
	// can measure how many times the supervisor restarts it.
	truePath, err := exec_lookup("true")
	if err != nil {
		t.Skipf("no 'true' on PATH: %v", err)
	}

	outDir := t.TempDir()
	sup, err := New(Options{
		OutputDir:      outDir,
		RTMPAddr:       "0.0.0.0:0",
		FFmpegPath:     truePath,
		RestartBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()

	<-done

	// We expect several restarts in 300ms with 10ms backoff.
	if got := sup.ExitCount(); got < 3 {
		t.Errorf("expected supervisor to restart several times, exitCount=%d", got)
	}
}

func TestSupervisorStopsOnContextCancel(t *testing.T) {
	// Use /bin/sleep: a long-running child so we can verify SIGTERM
	// takes it down promptly on context cancel.
	sleepPath, err := exec_lookup("sleep")
	if err != nil {
		t.Skipf("no 'sleep' on PATH: %v", err)
	}

	outDir := t.TempDir()
	sup, err := New(Options{
		OutputDir:      outDir,
		RTMPAddr:       "0.0.0.0:0",
		FFmpegPath:     sleepPath,
		RestartBackoff: 10 * time.Millisecond,
		StopGrace:      500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx) }()

	// Give the first "ffmpeg" (sleep) a moment to start.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != context.Canceled {
			t.Errorf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("supervisor did not shut down within 2s of cancel")
	}
}

func TestResetOutputDirClearsPriorContents(t *testing.T) {
	outDir := t.TempDir()
	stale := filepath.Join(outDir, "seg_00001.ts")
	if err := os.WriteFile(stale, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	sup := &Supervisor{opts: Options{OutputDir: outDir}}
	if err := sup.resetOutputDir(); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale file still present after reset: %v", err)
	}
	// Directory must still exist.
	if _, err := os.Stat(outDir); err != nil {
		t.Errorf("output dir missing after reset: %v", err)
	}
}

// exec_lookup wraps exec.LookPath; split out so arguments shadowing
// isn't needed.
func exec_lookup(name string) (string, error) {
	for _, p := range []string{"/usr/bin/" + name, "/bin/" + name} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", os.ErrNotExist
}
