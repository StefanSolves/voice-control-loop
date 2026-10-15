// Package ingest supervises an ffmpeg process that accepts an RTMP
// stream from OBS and writes a live HLS playlist to a local directory.
// The dashboard server mounts that directory at /stream/ so hls.js can
// play the stream in the browser.
//
// Design:
//   - Pure process supervision; no media code in Go. ffmpeg does the
//     RTMP acceptance, demuxing, remuxing to HLS. We just start,
//     monitor, log, and restart.
//   - Each supervisor run starts with a clean output directory. If OBS
//     reconnects we accept a fresh session; the player will briefly
//     drop and resume on the new manifest.
//   - Graceful stop: SIGTERM, grace period, SIGKILL.
package ingest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Options configures a Supervisor. OutputDir and RTMPAddr are required.
type Options struct {
	// OutputDir is where ffmpeg writes index.m3u8 and seg_*.ts. The
	// supervisor wipes and recreates it on every ffmpeg start.
	OutputDir string

	// RTMPAddr is the host:port ffmpeg listens on (e.g. "0.0.0.0:1935").
	RTMPAddr string

	// AppName is the RTMP application path segment (defaults to "live").
	// OBS "Server" field is rtmp://<host>:<port>/<app>; the stream key
	// is anything.
	AppName string

	// FFmpegPath is the executable (defaults to "ffmpeg"). Overriding
	// is primarily useful for tests.
	FFmpegPath string

	// RestartBackoff is the wait between ffmpeg restarts after an exit
	// (defaults to 500ms).
	RestartBackoff time.Duration

	// StopGrace is how long we wait after SIGTERM before SIGKILL
	// (defaults to 3s).
	StopGrace time.Duration

	// LogPrefix is prepended to each ffmpeg stderr line (defaults to
	// "ffmpeg").
	LogPrefix string
}

// Supervisor owns one ffmpeg process at a time. Call Run and leave it
// running under a context; cancel the context to stop.
type Supervisor struct {
	opts Options

	mu       sync.Mutex
	exitCount int
}

// New constructs a Supervisor with the given options. Required fields
// are checked; defaults fill in the rest.
func New(opts Options) (*Supervisor, error) {
	if opts.OutputDir == "" {
		return nil, errors.New("ingest: OutputDir is required")
	}
	if opts.RTMPAddr == "" {
		return nil, errors.New("ingest: RTMPAddr is required")
	}
	if opts.AppName == "" {
		opts.AppName = "live"
	}
	if opts.FFmpegPath == "" {
		opts.FFmpegPath = "ffmpeg"
	}
	if opts.RestartBackoff <= 0 {
		opts.RestartBackoff = 500 * time.Millisecond
	}
	if opts.StopGrace <= 0 {
		opts.StopGrace = 3 * time.Second
	}
	if opts.LogPrefix == "" {
		opts.LogPrefix = "ffmpeg"
	}
	return &Supervisor{opts: opts}, nil
}

// Run blocks until ctx is cancelled, keeping one ffmpeg process alive.
// Returns ctx.Err() when done.
func (s *Supervisor) Run(ctx context.Context) error {
	for {
		if err := s.runOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("[ingest] ffmpeg exited: %v", err)
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			log.Printf("[ingest] ffmpeg exited cleanly; restarting")
		}

		s.mu.Lock()
		s.exitCount++
		s.mu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.opts.RestartBackoff):
		}
	}
}

// ExitCount returns how many times the supervised process has exited.
// Primarily exposed for tests.
func (s *Supervisor) ExitCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCount
}

func (s *Supervisor) runOnce(ctx context.Context) error {
	if err := s.resetOutputDir(); err != nil {
		return fmt.Errorf("reset output dir: %w", err)
	}

	args := BuildFFmpegArgs(s.opts.RTMPAddr, s.opts.AppName, s.opts.OutputDir)

	cmd := exec.Command(s.opts.FFmpegPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // own process group for clean kill

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("stderr pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", s.opts.FFmpegPath, err)
	}
	log.Printf("[ingest] ffmpeg started (pid=%d) listening rtmp://%s/%s",
		cmd.Process.Pid, s.opts.RTMPAddr, s.opts.AppName)

	// Pipe child's stderr/stdout into our logger.
	go pipeLines(stderr, s.opts.LogPrefix)
	go pipeLines(stdout, s.opts.LogPrefix)

	// Wait in a goroutine so we can also react to ctx.Done().
	waitErr := make(chan error, 1)
	go func() { waitErr <- cmd.Wait() }()

	select {
	case err := <-waitErr:
		return err
	case <-ctx.Done():
		s.stopGracefully(cmd)
		<-waitErr
		return ctx.Err()
	}
}

func (s *Supervisor) resetOutputDir() error {
	// Remove and recreate so stale segments from a previous ffmpeg
	// session don't confuse hls.js.
	if err := os.RemoveAll(s.opts.OutputDir); err != nil {
		return err
	}
	return os.MkdirAll(s.opts.OutputDir, 0o755)
}

func (s *Supervisor) stopGracefully(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// Send SIGTERM to the whole process group so any helper children die too.
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err == nil {
		_ = syscall.Kill(-pgid, syscall.SIGTERM)
	} else {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}

	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(s.opts.StopGrace):
		log.Printf("[ingest] ffmpeg did not exit within %s; sending SIGKILL", s.opts.StopGrace)
		if err == nil {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		} else {
			_ = cmd.Process.Kill()
		}
	}
}

// BuildFFmpegArgs returns the exact argv (without the program name)
// used to run ffmpeg. Exposed so tests can assert on it without
// invoking the process.
func BuildFFmpegArgs(rtmpAddr, appName, outputDir string) []string {
	manifest := filepath.Join(outputDir, "index.m3u8")
	segments := filepath.Join(outputDir, "seg_%05d.ts")
	rtmpURL := fmt.Sprintf("rtmp://%s/%s", rtmpAddr, strings.Trim(appName, "/"))

	return []string{
		"-hide_banner",
		"-loglevel", "warning",
		"-nostdin",

		// Input: RTMP listener. -timeout -1 waits forever for OBS.
		"-listen", "1",
		"-timeout", "-1",
		"-i", rtmpURL,

		// Video pass-through, audio to AAC.
		"-c:v", "copy",
		"-c:a", "aac",
		"-ar", "44100",
		"-b:a", "128k",

		// HLS output.
		"-f", "hls",
		"-hls_time", "2",
		"-hls_list_size", "6",
		"-hls_flags", "delete_segments+independent_segments+append_list+program_date_time+omit_endlist",
		"-hls_segment_filename", segments,
		manifest,
	}
}

func pipeLines(r io.Reader, prefix string) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 8*1024), 64*1024)
	for scanner.Scan() {
		log.Printf("[%s] %s", prefix, scanner.Text())
	}
}
