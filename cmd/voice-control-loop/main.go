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

	"voice-control-loop/internal/adapters/composed"
	"voice-control-loop/internal/adapters/dashboard"
	"voice-control-loop/internal/adapters/gemini"
	"voice-control-loop/internal/adapters/httpinput"
	"voice-control-loop/internal/adapters/ingest"
	"voice-control-loop/internal/adapters/keyboard"
	"voice-control-loop/internal/adapters/logs"
	"voice-control-loop/internal/adapters/pacer"
	"voice-control-loop/internal/adapters/sim"
	"voice-control-loop/internal/adapters/stats"
	"voice-control-loop/internal/adapters/tools"
	"voice-control-loop/internal/adapters/voice"
	"voice-control-loop/internal/core"
	"voice-control-loop/internal/ports"
)

const monitorRecoverAfter = 2 * time.Second

// segmentTickEvery drives the segments-served counter in the stats
// layer. For the simulated monitor it is a toy value. In real-source
// mode the counter still ticks here (one unit of "healthy time"
// elapsed) rather than being driven by individual pacer `received`
// events; incident counts remain exact.
const segmentTickEvery = time.Second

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
	backend := flag.String("backend", string(gemini.BackendFromEnv(os.Getenv)),
		"genai backend: 'gemini' = Gemini API with GEMINI_API_KEY; 'vertex' = Vertex AI with Application Default Credentials (env GOOGLE_GENAI_USE_VERTEXAI=true selects vertex)")
	gcpProject := flag.String("gcp-project", os.Getenv("GOOGLE_CLOUD_PROJECT"),
		"GCP project id billed for -backend=vertex (env GOOGLE_CLOUD_PROJECT)")
	gcpLocation := flag.String("gcp-location", envOr("GOOGLE_CLOUD_LOCATION", gemini.DefaultVertexLocation),
		"Vertex AI location for -backend=vertex (env GOOGLE_CLOUD_LOCATION)")
	providerName := flag.String("provider", "live",
		"conversation provider: 'live' = Gemini Live native audio (premium, for demos); 'composed' = local STT + Gemini Flash text + local TTS (cheap, for dev)")
	textModel := flag.String("text-model", gemini.DefaultTextModel,
		"Gemini text model for -provider=composed (GenerateContent, text tokens only)")
	whisperBin := flag.String("whisper-bin", envOr("WHISPER_BIN", composed.DefaultWhisperBin),
		"whisper.cpp CLI binary for -provider=composed speech-to-text (env WHISPER_BIN)")
	whisperModel := flag.String("whisper-model", os.Getenv("WHISPER_MODEL"),
		"path to a whisper.cpp ggml model, e.g. ggml-base.en.bin (env WHISPER_MODEL)")
	ttsName := flag.String("tts", "say",
		"text-to-speech for -provider=composed: 'say' (macOS, zero setup) or 'piper'")
	piperBin := flag.String("piper-bin", envOr("PIPER_BIN", composed.DefaultPiperBin),
		"piper binary for -tts=piper (env PIPER_BIN)")
	piperVoice := flag.String("piper-voice", os.Getenv("PIPER_VOICE"),
		"path to a Piper .onnx voice for -tts=piper (env PIPER_VOICE)")
	flag.Parse()

	client := gemini.ClientOptions{
		Backend:  gemini.Backend(*backend),
		Project:  *gcpProject,
		Location: *gcpLocation,
	}
	if err := client.Validate(os.Getenv); err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	log.Printf("voice-control-loop starting")
	log.Printf("[backend] %s", client)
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

	notifier := core.MultiNotifier{hub, st, &logs.Notifier{}}

	provider, comp, err := buildProvider(*providerName, client, composedFlags{
		textModel:    *textModel,
		whisperBin:   *whisperBin,
		whisperModel: *whisperModel,
		tts:          *ttsName,
		piperBin:     *piperBin,
		piperVoice:   *piperVoice,
	})
	if err != nil {
		return fmt.Errorf("provider: %w", err)
	}
	log.Printf("[provider] %s", provider.Name())
	if comp != nil && !*pttEnabled {
		// Composed mode is turn-based: push-to-talk delimits each
		// utterance, so an always-open mic would never end a turn.
		log.Printf("[provider] composed mode needs push-to-talk to delimit turns; ignoring -ptt=false")
		*pttEnabled = true
	}

	// Voice: mic -> PTT/half-duplex gate -> brain, brain -> speaker.
	vox, err := voice.Start(ctx, voice.Options{
		PTT: *pttEnabled,
		Observer: func(open bool, reason string) {
			stateStr := "closed"
			if open {
				stateStr = "open"
			}
			notifier.Notify(ports.Notification{Kind: ports.NoteMicState, State: stateStr, Message: reason})
			if comp != nil {
				if open {
					comp.BeginUtterance()
				} else {
					comp.EndUtterance()
				}
			}
		},
	})
	if err != nil {
		return err
	}
	if *pttEnabled {
		log.Printf("[mic] push-to-talk ENABLED; mic starts closed. Press 'm' in the terminal or hold the Talk button in the dashboard.")
	} else {
		log.Printf("[mic] push-to-talk DISABLED; mic always open (half-duplex still suppresses while Atlas speaks).")
	}

	// Typed operator utterances over HTTP, mounted on the dashboard.
	say := httpinput.New()

	// Dashboard HTTP server: SSE Notifier (hub) + button OperatorInput.
	dash := &dashboard.Server{
		Hub:        hub,
		Mic:        vox,
		Addr:       *dashAddr,
		StreamDir:  streamDir,
		PTTEnabled: *pttEnabled,
		Handlers:   map[string]http.Handler{"/operator/say": say},
	}

	keys := keyboard.New(vox, cancel)

	agent := core.New(core.Config{
		Provider:          provider,
		Tools:             registry,
		Sources:           []ports.EventSource{src},
		Inputs:            []ports.OperatorInput{vox, dash, say, keys},
		Notifier:          notifier,
		Audio:             vox,
		Store:             store,
		SystemInstruction: systemInstruction,
		Prompts:           prompts,
		HeartbeatEvery:    *heartbeatInterval,
	})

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

	// Raw-mode keypresses: 'b' = anomaly, 'm' = PTT, 'q' / Ctrl-C = quit.
	restoreTerm, err := keys.Start(ctx)
	if err != nil {
		log.Printf("[keys] terminal raw mode unavailable (%v); keypress trigger disabled, Ctrl-C still works", err)
	} else {
		defer restoreTerm()
	}

	log.Printf("ready: 'm' toggles mic (PTT), 'b' simulates anomaly. dashboard at http://localhost%s. 'q' or Ctrl-C to quit.", *dashAddr)
	if err := agent.Run(ctx); err != nil {
		return err
	}
	log.Printf("shutting down")
	return nil
}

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

// composedFlags carries the flags that configure -provider=composed.
type composedFlags struct {
	textModel    string
	whisperBin   string
	whisperModel string
	tts          string
	piperBin     string
	piperVoice   string
}

// buildProvider constructs the conversation provider named by the
// -provider flag. The composed provider is also returned concretely so
// push-to-talk can mark utterance boundaries on it; it is nil for live.
func buildProvider(name string, client gemini.ClientOptions, cf composedFlags) (ports.ConversationProvider, *composed.Provider, error) {
	switch name {
	case "", "live":
		return gemini.New(gemini.Options{Client: client}), nil, nil
	case "composed":
		var tts composed.Synthesizer
		switch cf.tts {
		case "", "say":
			tts = &composed.Say{}
		case "piper":
			tts = &composed.Piper{Bin: cf.piperBin, Voice: cf.piperVoice}
		default:
			return nil, nil, fmt.Errorf("unknown tts %q; want 'say' or 'piper'", cf.tts)
		}
		comp := composed.New(composed.Options{
			STT: &composed.Whisper{Bin: cf.whisperBin, Model: cf.whisperModel},
			LLM: gemini.NewText(gemini.TextOptions{Model: cf.textModel, Client: client}),
			TTS: tts,
		})
		return comp, comp, nil
	default:
		return nil, nil, fmt.Errorf("unknown provider %q; want 'live' or 'composed'", name)
	}
}

// envOr returns the environment variable key, or def when it is unset.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// buildEventSource constructs the sim or real stream-health source
// based on the -source flag.
func buildEventSource(source, streamURL string) (ports.EventSource, string, error) {
	switch source {
	case "", "sim":
		return sim.New(monitorRecoverAfter),
			"simulated monitor (sim); press 'b' or dashboard button to trigger an anomaly", nil
	case "real":
		if streamURL == "" {
			return nil, "", errors.New("-source=real requires -stream-url to be set")
		}
		label := "real monitor (pacer SSE at " + streamURL + "/api/pacer/events); 'b' and dashboard button inject synthetic anomalies"
		return pacer.New(streamURL, monitorRecoverAfter), label, nil
	default:
		return nil, "", fmt.Errorf("unknown source %q; want 'sim' or 'real'", source)
	}
}
