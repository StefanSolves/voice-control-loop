package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"voice-control-loop/internal/adapters/gemini"
	"voice-control-loop/internal/audio"
	"voice-control-loop/internal/core"
	"voice-control-loop/internal/dashboard"
	"voice-control-loop/internal/ingest"
	"voice-control-loop/internal/mic"
	"voice-control-loop/internal/monitor"
	"voice-control-loop/internal/ports"
	"voice-control-loop/internal/stats"
	"voice-control-loop/internal/tools"
)

const monitorRecoverAfter = 2 * time.Second

// segmentTickEvery drives the segments-served counter in the stats
// layer. For the simulated monitor it is a toy value. In real-source
// mode the counter still ticks here (one unit of "healthy time"
// elapsed) rather than being driven by individual pacer `received`
// events; incident counts remain exact.
const segmentTickEvery = time.Second

// eventSource is what main needs from either monitor: an EventSource
// that also accepts injected anomalies (keyboard, dashboard button).
type eventSource interface {
	ports.EventSource
	ports.AnomalyTrigger
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	dashAddr := flag.String("dash", ":8081", "HTTP address for the dashboard")
	heartbeatInterval := flag.Duration("heartbeat", 30*time.Second,
		"interval between Atlas status heartbeats; 0 disables")
	source := flag.String("source", "sim",
		"stream-health source: 'sim' uses the simulated monitor; 'real' subscribes to hls-orchestrator SSE")
	streamURL := flag.String("stream-url", "http://localhost:3000",
		"base URL of the hls-orchestrator web app (only used when -source=real)")
	ingestEnabled := flag.Bool("ingest", false,
		"enable local RTMP->HLS ingest via ffmpeg; serves live video in the dashboard")
	rtmpAddr := flag.String("rtmp-addr", "0.0.0.0:1935",
		"host:port ffmpeg listens on for RTMP (only used when -ingest=true)")
	pttEnabled := flag.Bool("ptt", true,
		"require push-to-talk to send mic audio (on by default for on-stage demos; -ptt=false for always-open)")
	flag.Parse()

	if os.Getenv("GEMINI_API_KEY") == "" && os.Getenv("GOOGLE_API_KEY") == "" {
		return errors.New("GEMINI_API_KEY is not set. Copy .env.example to .env and fill it in, or export it in your shell.")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	log.Printf("voice-control-loop starting")
	log.Printf("tip: wear headphones. open-air mic+speaker will feed back.")

	hub := dashboard.NewHub()

	// Optional RTMP->HLS ingest. When off, the dashboard behaves
	// exactly as before (simulator path untouched).
	var streamDir string
	if *ingestEnabled {
		dir, err := os.MkdirTemp("", "vcl-hls-")
		if err != nil {
			return fmt.Errorf("ingest tmpdir: %w", err)
		}
		streamDir = dir
		defer os.RemoveAll(dir)

		sup, err := ingest.New(ingest.Options{
			OutputDir: dir,
			RTMPAddr:  *rtmpAddr,
			AppName:   "live",
		})
		if err != nil {
			return fmt.Errorf("ingest: %w", err)
		}
		go func() {
			if err := sup.Run(ctx); err != nil && err != context.Canceled {
				log.Printf("[ingest] supervisor exited: %v", err)
			}
		}()
		printOBSSetup(*rtmpAddr, *dashAddr)
	}

	src, sourceLabel, err := buildEventSource(*source, *streamURL)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	log.Printf("[source] %s", sourceLabel)

	// Single authoritative state store, shared by the core (health
	// transitions) and setStatus (operator overrides).
	store := core.NewStatusStore(ports.HealthHealthy.String())

	// Stats layer tracks longitudinal counters (uptime, segments
	// served, incident count). It observes health events as a Notifier.
	st := stats.New(stats.Options{
		StateFn:   func() string { return store.Get().State },
		TickEvery: segmentTickEvery,
	})
	go st.Run(ctx)

	registry := core.NewRegistry(
		tools.StatusTool{Store: store},
		tools.SnapshotTool{},
		tools.StatsTool{Stats: st},
		tools.ShutdownTool{Cancel: func() {
			log.Printf("[shutdown] voice-initiated shutdown; cancelling root context")
			cancel()
		}},
	)

	notifier := core.MultiNotifier{hub, st}

	// Audio isolation gate for on-stage demos: PTT + half-duplex.
	micMode := mic.ModePTT
	if !*pttEnabled {
		micMode = mic.ModeAlwaysOpen
	}
	micGate := mic.New(mic.Options{
		Mode: micMode,
		Observer: func(open bool, reason string) {
			stateStr := "closed"
			if open {
				stateStr = "open"
			}
			log.Printf("[mic] %s (%s)", stateStr, reason)
			notifier.Notify(ports.Notification{Kind: ports.NoteMicState, State: stateStr, Message: reason})
		},
	})
	if micMode == mic.ModePTT {
		log.Printf("[mic] push-to-talk ENABLED; mic starts closed. Press 'm' in the terminal or hold the Talk button in the dashboard.")
	} else {
		log.Printf("[mic] push-to-talk DISABLED; mic always open (half-duplex still suppresses while Atlas speaks).")
	}

	_, micOut, err := audio.StartCapture(ctx)
	if err != nil {
		return fmt.Errorf("mic: %w", err)
	}
	player, spkIn, err := audio.StartPlayback(ctx)
	if err != nil {
		return fmt.Errorf("speaker: %w", err)
	}
	voiceIn := newMicInput(ctx, micOut, micGate)
	speaker := &speakerSink{ctx: ctx, player: player, in: spkIn, gate: micGate}

	agent := core.New(core.Config{
		Provider:          gemini.New(gemini.Options{}),
		Tools:             registry,
		Sources:           []ports.EventSource{src},
		Inputs:            []ports.OperatorInput{voiceIn},
		Notifier:          notifier,
		Audio:             speaker,
		Store:             store,
		SystemInstruction: systemInstruction,
		Prompts:           prompts,
		HeartbeatEvery:    *heartbeatInterval,
	})

	// Dashboard HTTP server.
	dash := &dashboard.Server{
		Hub:        hub,
		Trigger:    src,
		Mic:        micGate,
		Addr:       *dashAddr,
		StreamDir:  streamDir,
		PTTEnabled: *pttEnabled,
	}
	go func() {
		log.Printf("[dashboard] http://localhost%s", *dashAddr)
		if err := dash.Start(ctx); err != nil && err != http.ErrServerClosed {
			log.Printf("[dashboard] serve error: %v", err)
		}
	}()

	if *heartbeatInterval > 0 {
		log.Printf("[heartbeat] enabled, every %s (suppressed if <%s idle or proposal pending)",
			*heartbeatInterval, core.DefaultHeartbeatQuiet)
	} else {
		log.Printf("[heartbeat] disabled (-heartbeat 0)")
	}

	// Raw-mode keypress handling for 'b' = anomaly, 'q' / Ctrl-C = quit.
	restoreTerm, err := enterRawMode()
	if err != nil {
		log.Printf("[keys] terminal raw mode unavailable (%v); keypress trigger disabled, Ctrl-C still works", err)
	} else {
		defer restoreTerm()
		go watchKeys(ctx, cancel, src, micGate)
	}

	log.Printf("ready: 'm' toggles mic (PTT), 'b' simulates anomaly. dashboard at http://localhost%s. 'q' or Ctrl-C to quit.", *dashAddr)
	if err := agent.Run(ctx); err != nil {
		return err
	}
	log.Printf("shutting down")
	return nil
}

// micInput bridges the malgo capture channel to the OperatorInput port,
// dropping frames the mic gate does not forward.
type micInput struct{ out chan ports.OperatorCommand }

func newMicInput(ctx context.Context, frames <-chan []byte, gate *mic.Gate) *micInput {
	m := &micInput{out: make(chan ports.OperatorCommand, 16)}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-frames:
				if !ok {
					return
				}
				if !gate.ShouldForward() {
					continue
				}
				select {
				case m.out <- ports.OperatorCommand{Kind: ports.CommandAudio, Audio: chunk}:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return m
}

func (m *micInput) Name() string                           { return "voice" }
func (m *micInput) Commands() <-chan ports.OperatorCommand { return m.out }

// speakerSink bridges the AudioSink port to malgo playback. Every chunk
// refreshes the half-duplex window so Atlas cannot self-interrupt.
type speakerSink struct {
	ctx    context.Context
	player *audio.Playback
	in     chan<- []byte
	gate   *mic.Gate
}

func (s *speakerSink) PlayAudio(pcm []byte) error {
	s.gate.NotifyAtlasSpoke()
	select {
	case s.in <- pcm:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *speakerSink) FlushAudio() { s.player.Flush() }

// printOBSSetup logs the exact OBS stream settings to use when ingest
// is enabled. Printed once at startup so it's visible without needing
// to open the dashboard.
func printOBSSetup(rtmpAddr, dashAddr string) {
	host, port := splitHostPort(rtmpAddr)
	if host == "0.0.0.0" || host == "" {
		host = "localhost"
	}
	log.Printf("")
	log.Printf("====================================================")
	log.Printf(" INGEST ENABLED. OBS stream settings:")
	log.Printf("   Server:     rtmp://%s:%s/live", host, port)
	log.Printf("   Stream key: anything (e.g. 'stream')")
	log.Printf(" Live video served at: http://localhost%s/stream/index.m3u8", dashAddr)
	log.Printf("====================================================")
	log.Printf("")
}

func splitHostPort(addr string) (host, port string) {
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return addr, ""
	}
	return addr[:i], addr[i+1:]
}

// buildEventSource constructs the sim or real stream-health source
// based on the -source flag.
func buildEventSource(source, streamURL string) (eventSource, string, error) {
	switch source {
	case "", "sim":
		return monitor.New(monitorRecoverAfter),
			"simulated monitor (sim); press 'b' or dashboard button to trigger an anomaly", nil
	case "real":
		if streamURL == "" {
			return nil, "", errors.New("-source=real requires -stream-url to be set")
		}
		label := "real monitor (pacer SSE at " + streamURL + "/api/pacer/events); 'b' and dashboard button inject synthetic anomalies"
		return monitor.NewPacer(streamURL, monitorRecoverAfter), label, nil
	default:
		return nil, "", fmt.Errorf("unknown source %q; want 'sim' or 'real'", source)
	}
}
