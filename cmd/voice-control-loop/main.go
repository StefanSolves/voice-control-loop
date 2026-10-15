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

	"voice-control-loop/internal/activity"
	"voice-control-loop/internal/agent"
	"voice-control-loop/internal/audio"
	"voice-control-loop/internal/dashboard"
	"voice-control-loop/internal/ingest"
	"voice-control-loop/internal/mic"
	"voice-control-loop/internal/monitor"
	"voice-control-loop/internal/state"
	"voice-control-loop/internal/stats"
	"voice-control-loop/internal/tools"
)

// selfHealNarration is the exact prompt we inject when the simulated
// pipeline self-heals. It tells Atlas to narrate the event to the
// operator truthfully (he did not fix it, the pipeline did) and then
// offer snapshotIncident as a follow-up.
const selfHealNarration = "SYSTEM EVENT: stream segments arrived out of order; " +
	"the pipeline self-healed and playback is stable. Tell the operator plainly " +
	"what happened. Do NOT claim you fixed it. Then offer a follow-up and, if " +
	"they confirm, call snapshotIncident."

// heartbeatPrompt tells Atlas to issue a brief status update. The
// actual framing (call getStreamStats, never invent numbers, stay
// brief if nothing changed) lives in the system instruction, so this
// prompt stays short.
const heartbeatPrompt = "QUIET HEARTBEAT. Give the operator a brief status update."

const monitorRecoverAfter = 2 * time.Second

// segmentTickEvery drives the segments-served counter in the stats
// layer. For the simulated monitor it is a toy value. In real-source
// mode the counter still ticks here (one unit of "healthy time"
// elapsed) rather than being driven by individual pacer `received`
// events; incident counts remain exact.
const segmentTickEvery = time.Second

// heartbeatQuietThreshold is how long the system must have been idle
// before the periodic heartbeat is allowed to fire. Any user utterance,
// Atlas utterance, tool run, monitor event, or pending proposal within
// this window suppresses the next heartbeat tick.
const heartbeatQuietThreshold = 15 * time.Second

// wakeWindowDuration is how long "active conversation" lasts after
// the operator addresses Atlas by name. Within this window follow-ups
// and confirmations are accepted without repeating the name. Any
// exchange refreshes the window.
const wakeWindowDuration = 25 * time.Second

// monitorSource is what main.go needs from either monitor
// implementation. Both *monitor.Monitor (simulated) and
// *monitor.PacerMonitor (real) satisfy it structurally.
type monitorSource interface {
	State() monitor.State
	TriggerAnomaly(ctx context.Context, message string)
}

func main() {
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
		log.Fatal("GEMINI_API_KEY is not set. Copy .env.example to .env and fill it in, or export it in your shell.")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	log.Printf("voice-control-loop Phase 3-live step A (optional RTMP ingest) starting")
	log.Printf("tip: wear headphones. open-air mic+speaker will feed back.")

	hub := dashboard.NewHub()

	// Optional RTMP->HLS ingest. When off, the dashboard behaves
	// exactly as before (simulator path untouched).
	var streamDir string
	if *ingestEnabled {
		dir, err := os.MkdirTemp("", "vcl-hls-")
		if err != nil {
			log.Fatalf("ingest tmpdir: %v", err)
		}
		streamDir = dir
		defer os.RemoveAll(dir)

		sup, err := ingest.New(ingest.Options{
			OutputDir: dir,
			RTMPAddr:  *rtmpAddr,
			AppName:   "live",
		})
		if err != nil {
			log.Fatalf("ingest: %v", err)
		}
		go func() {
			if err := sup.Run(ctx); err != nil && err != context.Canceled {
				log.Printf("[ingest] supervisor exited: %v", err)
			}
		}()
		printOBSSetup(*rtmpAddr, *dashAddr)
	}

	// Pick the stream-health source. Both implementations publish the
	// same Event shape so the watcher, stats, gate, and dashboard are
	// agnostic to which one is attached.
	mon, monEvents, sourceLabel, err := buildMonitorSource(ctx, *source, *streamURL)
	if err != nil {
		log.Fatalf("source: %v", err)
	}
	log.Printf("[source] %s", sourceLabel)

	// Single authoritative stream-state store. Both the monitor's
	// transitions and the operator's setStatus write here; the stats
	// tool and the dashboard tile read here. This is the fix for the
	// setStatus-is-a-no-op bug: operator overrides now actually land.
	store := state.New("healthy")

	// Dashboard subscriber: every store change becomes a status event
	// on the hub, so the tile and getStreamStats stay in sync.
	store.Subscribe(func(snap state.Snapshot) {
		hub.Publish(dashboard.Event{
			Kind:    "status",
			State:   snap.State,
			Message: statusDetail(snap),
		})
		if snap.Source == "operator" {
			hub.Publish(dashboard.Event{
				Kind:    "event",
				Source:  "state",
				Level:   "info",
				Message: fmt.Sprintf("operator override: state=%q", snap.State),
			})
		}
	})

	// Stats layer tracks longitudinal counters (uptime, segments
	// served, incident count) that outlive any single state transition.
	// StateFn reads from the shared store so operator overrides surface
	// in getStreamStats immediately.
	st := stats.New(stats.Options{
		StateFn:   func() string { return store.Get().State },
		TickEvery: segmentTickEvery,
	})
	go st.Run(ctx)

	sess, err := agent.Connect(ctx, []agent.Tool{
		tools.StatusTool{Store: store},
		tools.SnapshotTool{},
		tools.StatsTool{Stats: st},
		tools.ShutdownTool{Cancel: func() {
			log.Printf("[shutdown] voice-initiated shutdown; cancelling root context")
			cancel()
		}},
	})
	if err != nil {
		log.Fatalf("live connect: %v", err)
	}
	defer func() {
		if err := sess.Close(); err != nil {
			log.Printf("live close: %v", err)
		}
	}()

	_, micOut, err := audio.StartCapture(ctx)
	if err != nil {
		log.Fatalf("mic: %v", err)
	}

	player, spkIn, err := audio.StartPlayback(ctx)
	if err != nil {
		log.Fatalf("speaker: %v", err)
	}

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
			hub.Publish(dashboard.Event{
				Kind:    "mic-state",
				State:   stateStr,
				Message: reason,
			})
		},
	})
	if micMode == mic.ModePTT {
		log.Printf("[mic] push-to-talk ENABLED; mic starts closed. Press 'm' in the terminal or hold the Talk button in the dashboard.")
	} else {
		log.Printf("[mic] push-to-talk DISABLED; mic always open (half-duplex still suppresses while Atlas speaks).")
	}

	// Mic frames -> Gemini Live sender channel, with the gate deciding
	// which frames to forward. Dropped frames are silently discarded;
	// logging each would be 50 lines/sec of noise.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-micOut:
				if !ok {
					return
				}
				if !micGate.ShouldForward() {
					continue
				}
				select {
				case sess.MicIn <- chunk:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	// Gemini Live model audio -> speaker channel. Every outbound chunk
	// also refreshes the half-duplex suppression window so Atlas's own
	// voice bleeding through the room speaker cannot self-interrupt.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-sess.SpkOut:
				if !ok {
					return
				}
				micGate.NotifyAtlasSpoke()
				select {
				case spkIn <- chunk:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	// Model interrupted -> drop queued speaker audio.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-sess.Interrupted:
				player.Flush()
			}
		}
	}()

	// Activity tracker + wake-then-converse window. The tracker is
	// pinged by the gate on every user utterance and transition, by
	// the AtlasTranscripts goroutine on every Atlas utterance, and by
	// the watcher on every monitor event. The heartbeat loop checks
	// it before injecting a prompt. The wake window gates engagement
	// so the operator does not have to say "Atlas" every sentence.
	tracker := activity.New()
	wake := agent.NewWakeWindow(wakeWindowDuration)

	// Atlas transcripts -> hub ("atlas-said"). Also refresh the wake
	// window (Atlas speaking counts as an exchange) and touch the
	// activity tracker so the heartbeat defers if Atlas is still
	// talking.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case text, ok := <-sess.AtlasTranscripts:
				if !ok {
					return
				}
				hub.Publish(dashboard.Event{Kind: "atlas-said", Text: text})
				tracker.Touch()
				if wake.Active() {
					wake.Refresh()
				}
			}
		}
	}()

	// Human-in-the-loop confirm gate for all tool calls, with
	// observer hooks that mirror the state machine to the dashboard.
	gate := &agent.Gate{
		Session: sess,
		OnEvent: func(e agent.GateEvent) { publishGateEvent(hub, e) },
		OnUtterance: func(text string) {
			hub.Publish(dashboard.Event{
				Kind:    "event",
				Source:  "user",
				Level:   "info",
				Message: "you said: " + text,
			})
		},
		Wake:        wake,
		Activity:    tracker,
		GraceWindow: 3 * time.Second,
	}
	go gate.Run(ctx)

	// Watcher: on self-heal, inject the narration prompt so Atlas
	// speaks proactively. Record anomalies in the stats layer. Forward
	// every event to the dashboard hub. The event channel is picked
	// from whichever source (sim or real) was selected above.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case e, ok := <-monEvents:
				if !ok {
					return
				}
				st.RecordEvent(e)
				publishMonitorEvent(hub, e)
				// Write to the shared store so the tile and
				// getStreamStats update in lockstep with the log line.
				if newState, ok := stateFromEvent(e); ok {
					store.Set(newState, "monitor", e.Message)
				}
				// Monitor events count as activity so the heartbeat
				// defers if Atlas is about to narrate the recovery.
				tracker.Touch()
				if e.Kind == monitor.EventSelfHeal {
					if err := sess.SendText(selfHealNarration); err != nil {
						log.Printf("[watcher] send text: %v", err)
						hub.Publish(dashboard.Event{Kind: "event", Source: "system", Level: "error",
							Message: "send text: " + err.Error()})
					} else {
						hub.Publish(dashboard.Event{Kind: "event", Source: "system", Level: "info",
							Message: "injected self-heal narration prompt"})
					}
				}
			}
		}
	}()

	// Dashboard HTTP server.
	dash := &dashboard.Server{
		Hub:        hub,
		Trigger:    mon,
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

	// Initial status event so the dashboard shows "healthy" immediately.
	// Routing it through the store makes the subscriber above fire,
	// which keeps the publish path uniform.
	store.Set("healthy", "initial", "steady")
	hub.Publish(dashboard.Event{Kind: "event", Source: "system", Level: "info",
		Message: "voice-control-loop ready"})

	// Periodic heartbeat: inject a status-update prompt. The system
	// instruction tells Atlas to call getStreamStats first and keep
	// the reply short. The ticker checks the activity tracker before
	// each tick and defers if the operator is still mid-conversation
	// or there is a pending proposal.
	if *heartbeatInterval > 0 {
		go runHeartbeat(ctx, *heartbeatInterval, sess, hub, tracker)
		log.Printf("[heartbeat] enabled, every %s (suppressed if <%s idle or proposal pending)",
			*heartbeatInterval, heartbeatQuietThreshold)
	} else {
		log.Printf("[heartbeat] disabled (-heartbeat 0)")
	}

	// Raw-mode keypress handling for 'b' = anomaly, 'q' / Ctrl-C = quit.
	restoreTerm, err := enterRawMode()
	if err != nil {
		log.Printf("[keys] terminal raw mode unavailable (%v); keypress trigger disabled, Ctrl-C still works", err)
	} else {
		defer restoreTerm()
		go watchKeys(ctx, cancel, mon, micGate)
	}

	log.Printf("ready: 'm' toggles mic (PTT), 'b' simulates anomaly. dashboard at http://localhost%s. 'q' or Ctrl-C to quit.", *dashAddr)
	<-ctx.Done()
	log.Printf("shutting down")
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

// runHeartbeat ticks every interval and injects a brief
// status-update prompt so Atlas calls getStreamStats and gives the
// operator a one-line update. Logic for the format lives in the system
// instruction, so this stays short.
//
// Each tick checks the activity tracker: if the operator spoke, Atlas
// spoke, a tool ran, a monitor event fired, or a proposal is pending
// within the quiet threshold, the heartbeat is deferred to the next
// tick. This prevents cutting off active conversation.
func runHeartbeat(ctx context.Context, interval time.Duration, sess *agent.Session, hub *dashboard.Hub, tracker *activity.Tracker) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if tracker.ShouldSuppressHeartbeat(heartbeatQuietThreshold) {
				reason := fmt.Sprintf("idle=%s", tracker.IdleFor().Round(time.Second))
				if tracker.ProposalPending() {
					reason = "proposal pending"
				}
				log.Printf("[heartbeat] deferred (%s)", reason)
				hub.Publish(dashboard.Event{Kind: "event", Source: "system", Level: "info",
					Message: "heartbeat deferred: " + reason})
				continue
			}
			if err := sess.SendText(heartbeatPrompt); err != nil {
				log.Printf("[heartbeat] send text: %v", err)
				hub.Publish(dashboard.Event{Kind: "event", Source: "system", Level: "error",
					Message: "heartbeat send failed: " + err.Error()})
				continue
			}
			tracker.Touch()
			log.Printf("[heartbeat] injected status-update prompt")
			hub.Publish(dashboard.Event{Kind: "event", Source: "system", Level: "info",
				Message: "heartbeat: requested status update"})
		}
	}
}

// publishMonitorEvent emits the log-style event line for a monitor
// transition. The status tile update is driven by the store subscriber
// (via stateFromEvent + store.Set), so this handler no longer emits a
// kind=status event itself.
func publishMonitorEvent(hub *dashboard.Hub, e monitor.Event) {
	switch e.Kind {
	case monitor.EventAnomaly:
		hub.Publish(dashboard.Event{Kind: "event", Source: "monitor", Level: "warn",
			Message: "anomaly: " + e.Message})
	case monitor.EventSelfHeal:
		hub.Publish(dashboard.Event{Kind: "event", Source: "monitor", Level: "ok",
			Message: "self-heal: " + e.Message})
	}
}

// stateFromEvent maps a monitor transition to a state-store string.
// Returns false for events that should not change state (future
// EventKind values).
func stateFromEvent(e monitor.Event) (string, bool) {
	switch e.Kind {
	case monitor.EventAnomaly:
		return "degraded", true
	case monitor.EventSelfHeal:
		return "self-healed", true
	}
	return "", false
}

// statusDetail picks the subtitle text for a status event based on the
// snapshot's source. Monitor-sourced events keep the anomaly detail;
// operator-sourced events say so; the initial event uses "steady".
func statusDetail(snap state.Snapshot) string {
	switch snap.Source {
	case "operator":
		return "set by operator"
	case "monitor":
		if snap.Detail != "" {
			return snap.Detail
		}
		return ""
	case "initial":
		if snap.Detail != "" {
			return snap.Detail
		}
		return "steady"
	}
	return snap.Detail
}

// buildMonitorSource constructs the sim or real stream-health monitor
// based on the -source flag. Both expose an Events channel and satisfy
// the monitorSource interface so downstream wiring is identical.
func buildMonitorSource(ctx context.Context, source, streamURL string) (monitorSource, chan monitor.Event, string, error) {
	switch source {
	case "", "sim":
		sm := monitor.New(monitorRecoverAfter)
		return sm, sm.Events, "simulated monitor (sim); press 'b' or dashboard button to trigger an anomaly", nil
	case "real":
		if streamURL == "" {
			return nil, nil, "", errors.New("-source=real requires -stream-url to be set")
		}
		pm := monitor.NewPacer(streamURL, monitorRecoverAfter)
		go pm.Run(ctx)
		label := "real monitor (pacer SSE at " + streamURL + "/api/pacer/events); 'b' and dashboard button inject synthetic anomalies"
		return pm, pm.Events, label, nil
	default:
		return nil, nil, "", fmt.Errorf("unknown source %q; want 'sim' or 'real'", source)
	}
}

// publishGateEvent translates an agent.GateEvent into one or more
// dashboard events. It never changes gate behaviour.
func publishGateEvent(hub *dashboard.Hub, e agent.GateEvent) {
	switch e.Kind {
	case agent.GateProposal:
		hub.Publish(dashboard.Event{Kind: "atlas-proposed", Tool: e.Tool, Args: e.Args})
		hub.Publish(dashboard.Event{Kind: "event", Source: "gate", Level: "info",
			Message: fmt.Sprintf("proposal: %s%s | awaiting name + affirmative", e.Tool, argsString(e.Args))})
	case agent.GateConfirmation:
		hub.Publish(dashboard.Event{Kind: "event", Source: "gate", Level: "ok",
			Message: fmt.Sprintf("confirmed %s: %q", e.Tool, e.Text)})
	case agent.GateRejection:
		hub.Publish(dashboard.Event{Kind: "event", Source: "gate", Level: "warn",
			Message: fmt.Sprintf("rejected %s: %q", e.Tool, e.Text)})
		hub.Publish(dashboard.Event{Kind: "atlas-cleared"})
	case agent.GateSuperseded:
		hub.Publish(dashboard.Event{Kind: "event", Source: "gate", Level: "info",
			Message: fmt.Sprintf("superseded prior proposal: %s", e.Tool)})
	case agent.GateToolOK:
		verb := "executed"
		if e.Immediate {
			verb = "answered (read-only)"
		}
		hub.Publish(dashboard.Event{Kind: "event", Source: "tool", Level: "ok",
			Message: fmt.Sprintf("%s %s: %s", e.Tool, verb, mapString(e.Result))})
		if !e.Immediate {
			hub.Publish(dashboard.Event{Kind: "atlas-cleared"})
		}
	case agent.GateToolError:
		errMsg := ""
		if e.Err != nil {
			errMsg = e.Err.Error()
		}
		verb := "error"
		if e.Immediate {
			verb = "read-only error"
		}
		hub.Publish(dashboard.Event{Kind: "event", Source: "tool", Level: "error",
			Message: fmt.Sprintf("%s %s: %s", e.Tool, verb, errMsg)})
		if !e.Immediate {
			hub.Publish(dashboard.Event{Kind: "atlas-cleared"})
		}
	}
}

func argsString(args map[string]any) string {
	if len(args) == 0 {
		return "()"
	}
	return "(" + mapString(args) + ")"
}

func mapString(m map[string]any) string {
	if len(m) == 0 {
		return "{}"
	}
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, fmt.Sprintf("%s=%v", k, v))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}
