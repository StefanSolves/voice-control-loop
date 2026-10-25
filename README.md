# voice-control-loop

A real-time voice-in-the-loop agent. You talk, it talks back, and (in later phases) it only takes actions after you say yes. Personal open-source project and conference demo.

## Status

**Phase 3-live step A — RTMP ingest + live video player.** Enable with `-ingest`. A Go-supervised ffmpeg 8.1 accepts a single RTMP publisher from OBS on `rtmp://localhost:1935/live`, repackages to HLS, and the dashboard plays it live via hls.js. Everything else (simulator path, Atlas, gate, monitor) unchanged behind the default `-ingest=false`. Atlas health-watching of the real stream video is **step B** (not yet).

Not yet: Atlas watching the live video for health, barge-in tuning (P1).

## Stack

- Go 1.24+ (required by the genai SDK)
- [`google.golang.org/genai`](https://pkg.go.dev/google.golang.org/genai) v1.72.0 for the Gemini Live bidirectional audio API
- [`github.com/gen2brain/malgo`](https://pkg.go.dev/github.com/gen2brain/malgo) (miniaudio bindings) for cross-platform mic capture and speaker playback
- Model: `gemini-3.8-live` (API version `v1beta`), voice `Charon`
- Persona: **Atlas**, set in the server-side system instruction. The model is told to respond only when addressed as "Atlas", stay quiet otherwise, and treat an action as confirmed only when the user says "Atlas" plus an affirmative (e.g. "Atlas, do it"). From P2 onward the Go code enforces the same rule as a second line of defence before any tool actually runs.

## Setup

1. Install Go 1.24 or newer. (Your local toolchain will auto-upgrade on first `go mod tidy` if you have Go 1.21+ installed, via the `toolchain` directive.)
2. Get a Gemini API key at https://aistudio.google.com/apikey.
3. Export it in your shell:

   ```sh
   export GEMINI_API_KEY=your_key_here
   ```

   Or copy `.env.example` to `.env`, fill it in, and source it:

   ```sh
   cp .env.example .env
   # edit .env
   set -a; source .env; set +a
   ```

4. First mic access on macOS triggers a Microphone permission prompt for your terminal. Grant it. If you denied it previously, re-enable in **System Settings > Privacy & Security > Microphone**.

## Run

```sh
go mod tidy
go run ./cmd/voice-control-loop
```

Speak. Hear a reply. Ctrl-C stops cleanly.

## Providers

`-provider` picks the brain. Both implement the same `ports.ConversationProvider` port, so the core control loop, confirm gate, read-only vs side-effecting tool policy, tools and dashboard are identical either way.

| | `live` (default) | `composed` |
|---|---|---|
| Pipeline | Gemini Live, native speech-to-speech (`gemini-3.8-live`) | local whisper.cpp STT → Gemini Flash **text** (`GenerateContent`) → local TTS (`say` or Piper) |
| Billed | audio tokens in and out | text tokens only; STT and TTS are local and free |
| Turn-taking | streaming, server VAD, barge-in | push-to-talk delimits each turn, no barge-in |
| Use it for | stage demos (premium, most natural) | day-to-day development (cheap) |

**Why composed exists:** Live bills audio tokens, roughly 4x the text rate on input and 2.7x on output, for every second the mic is open and every word Atlas says. The composed provider sends only the transcript and the reply text to Gemini Flash, so iterating on prompts, tools and the gate costs a fraction as much. Keep `live` for the stage.

```sh
# Live (default): native audio
go run ./cmd/voice-control-loop

# Composed: local STT + Flash text + macOS say
go run ./cmd/voice-control-loop -provider=composed -whisper-model ~/models/ggml-base.en.bin

# Composed with Piper instead of say
go run ./cmd/voice-control-loop -provider=composed -whisper-model ~/models/ggml-base.en.bin \
  -tts=piper -piper-voice ~/models/en_GB-alan-medium.onnx
```

Composed-mode flags (ignored with `-provider=live`):

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `-text-model` | | `gemini-3.8-flash` | Gemini text model (GenerateContent, not Live) |
| `-whisper-bin` | `WHISPER_BIN` | `whisper-cli` | whisper.cpp CLI binary |
| `-whisper-model` | `WHISPER_MODEL` | (none) | path to a ggml model, e.g. `ggml-base.en.bin` |
| `-tts` | | `say` | `say` (macOS, zero setup) or `piper` |
| `-piper-bin` | `PIPER_BIN` | `piper` | Piper binary (only with `-tts=piper`) |
| `-piper-voice` | `PIPER_VOICE` | (none) | Piper `.onnx` voice; its `.onnx.json` must sit next to it |

The API key is the same `GEMINI_API_KEY` as Live mode (shell env or `.env`, see Setup), or use `-backend=vertex` with ADC (see [Vertex AI backend](#vertex-ai-backend)).

### Installing the local stages

- **whisper.cpp (required for speech input):**

  ```sh
  brew install whisper-cpp          # provides whisper-cli
  mkdir -p ~/models
  curl -L -o ~/models/ggml-base.en.bin \
    https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-base.en.bin
  ```

  `base.en` is a good speed/accuracy trade-off on Apple silicon; `small.en` is more accurate and slower.
- **say:** ships with macOS; nothing to install.
- **Piper (optional):** `pipx install piper-tts` (or a release from https://github.com/rhasspy/piper/releases), then download a voice (`.onnx` + `.onnx.json`) from https://huggingface.co/rhasspy/piper-voices.

Missing pieces never crash the app. At startup the composed provider checks each stage and logs exactly what to install. A missing whisper binary or model disables speech input (typed `/operator/say` turns, heartbeats and narration still work); a missing TTS binary or voice disables speech output (replies still appear on the dashboard). Only a failure to open the Gemini text session is fatal, same as Live.

### How a composed turn works

1. Open the mic (`m` in the terminal, or hold **Talk** in the dashboard) and speak. Frames are buffered while push-to-talk is open.
2. Close the mic. The utterance is written to a temp WAV and transcribed by `whisper-cli`. Taps shorter than 300 ms are ignored.
3. The transcript goes to the core as a user transcript (so the confirm gate sees it, exactly like Live) and to Gemini Flash as the next chat turn.
4. Tool calls from Flash go through the unchanged gate: read-only tools answer inline; side-effecting tools are acked `awaiting_confirmation` and only run after "Atlas, do it", with the outcome fed back as a `SYSTEM NOTE` turn.
5. Each reply is synthesised by `say` / Piper, resampled to 24 kHz and played through the normal speaker path, with the half-duplex mic gate still applied.

Push-to-talk is what ends a turn, so `-provider=composed` forces `-ptt` on.

## Vertex AI backend

Some GCP projects (including the org-governed Atlas AI Agent project) block plain Gemini API keys. `-backend=vertex` routes every genai call through Vertex AI instead, authenticated with **Application Default Credentials (ADC)** and billed to that project's credits. No `GEMINI_API_KEY` is needed or used.

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `-backend` | `GOOGLE_GENAI_USE_VERTEXAI=true` selects `vertex` | `gemini` | `gemini` = Gemini API + API key (unchanged); `vertex` = Vertex AI + ADC |
| `-gcp-project` | `GOOGLE_CLOUD_PROJECT` | (none) | project id billed for Vertex; required with `-backend=vertex` |
| `-gcp-location` | `GOOGLE_CLOUD_LOCATION` | `global` | Vertex location |

One-time setup:

```sh
gcloud services enable aiplatform.googleapis.com --project atlas-ai-agent-512712
gcloud auth application-default login
gcloud auth application-default set-quota-project atlas-ai-agent-512712
```

Run (composed mode, the priority on Vertex):

```sh
go run ./cmd/voice-control-loop -backend=vertex -gcp-project atlas-ai-agent-512712 \
  -provider=composed -heartbeat 0 -whisper-model ~/whisper-models/ggml-base.en.bin
```

Startup logs the active backend, e.g. `[backend] vertex (project=atlas-ai-agent-512712, location=global, auth=ADC)`. A missing project id fails fast with a clear message. If an API key is still exported in your shell, the SDK prints a warning that the explicit project/location takes precedence and ignores the key.

Notes:

- Both providers share one genai client constructor (`internal/adapters/gemini/client.go`), so the backend applies to Live and to the composed provider's Flash text brain alike. Model flags are unchanged (`-text-model` defaults to `gemini-3.8-flash`).
- **Live on Vertex is best-effort.** If the Live model is not offered in the chosen location, the app logs a clear error, keeps running (dashboard, monitor) without a conversation, and suggests `-provider=composed` or another `-gcp-location`.
- `403 ... aiplatform.googleapis.com has not been used in project ... or it is disabled` means the first setup step has not been done (or has not propagated yet; wait a few minutes).

## IMPORTANT: wear headphones

**P0 assumes you are wearing headphones for every test.** Open-air laptop mic + speaker will feed back: the model hears its own voice, cuts itself off, and the session becomes unusable within seconds.

A proper fix (headset detection, acoustic echo cancellation, or push-to-talk) is a P1 task. For now, headphones are the mitigation.

## Phases

- **P0 (done)** — audio loop end to end.
- **P1 (not yet)** — real VAD / barge-in tuning, plus a proper fix for the open-air feedback issue.
- **P2 (done)** — `setStatus` tool with Go-side confirm gate; "Atlas" + an affirmative required.
- **P3a (done)** — Atlas as proactive observer. Simulated stream-health monitor (`internal/monitor`) transitions healthy -> degraded -> self-healed; on self-heal the watcher in `main.go` calls `sess.SendText(...)` so Atlas narrates the event unprompted. Second stub tool `snapshotIncident` reuses the confirm gate.
- **Phase 2 (done)** — Web dashboard served by Go. `internal/dashboard` package exposes `/` (static page), `/events` (SSE), `/anomaly` (POST = same as `b` key). Visual style matches the `hls-orchestrator` sibling project: IBM Plex Sans/Mono, paper/ink/hairline neutrals, teal/amber/coral semantic palette, strip-based layout.
- **Phase 2.5 (done)** — Stats layer (`internal/stats`) with uptime, segments-served counter (ticks while healthy), incident count, last-incident time. New read-only `getStreamStats` tool bypasses the confirm gate. `Tool.RequiresConfirmation()` separates side-effecting tools (gated) from read-only tools (immediate). `-heartbeat` flag drives periodic status updates. System instruction tells Atlas to always ground numbers in `getStreamStats`.
- **Phase 3 (done)** — Real stream-health source. `internal/monitor.PacerMonitor` subscribes to the hls-orchestrator pacer SSE feed and emits the same `EventAnomaly`/`EventSelfHeal` events as the simulator. Choose with `-source=sim|real` plus `-stream-url=...`.
- **Phase 3-live step A (current)** — Optional RTMP ingest via Go-supervised `ffmpeg`. `-ingest` enables an RTMP listener on `0.0.0.0:1935` and serves the resulting HLS at `/stream/index.m3u8`. The dashboard plays it live via `hls.js`. OBS settings printed on startup. Default stays `-ingest=false`.
- **Phase 3-live step B (not yet)** — Atlas health-watching of the live video + pipeline animation.

## P2 confirm gate: how it works

1. You tell Atlas what you want (e.g. "Atlas, take us to standby").
2. The model emits a `setStatus(state="standby")` tool call plus a spoken proposal.
3. The Go gate logs the proposal and marks it **pending**. The tool does NOT run.
4. You confirm by saying something like "Atlas, do it" / "go ahead, Atlas" / "yes, Atlas".
5. The gate matches your utterance against the `MatchConfirmation` rule (requires the name AND an affirmative). On match, the tool runs and the result is sent back to the model, which acknowledges.
6. If you say "yes" without naming Atlas, nothing happens — gate stays pending.
7. If you reject ("Atlas, cancel" / "Atlas, don't"), the gate cancels the pending call and tells the model it was declined.

Logs to watch for:

```
[gate] proposal: setStatus(state="standby") from Atlas. awaiting confirmation (name + affirmative).
[gate] confirmation accepted: "Atlas, do it"
[tool] setStatus: state="standby" (P2 placeholder, no external system wired)
[gate] tool executed: setStatus
```

## P3a proactive narration: how it works

1. Press **`b`** in the terminal (raw mode, no Enter needed). The simulated monitor emits `EventAnomaly`.
2. ~2 seconds later the monitor auto-emits `EventSelfHeal` (mirroring a self-healing origin).
3. The watcher in `main.go` calls `sess.SendText(selfHealNarration)`. The injected prompt tells Atlas what happened, instructs him NOT to claim credit, and tells him to offer `snapshotIncident` as a follow-up.
4. Atlas speaks unprompted.
5. If you say "Atlas, snapshot it" (or "Atlas, do it"), the existing confirm gate fires `snapshotIncident`.
6. If you say nothing, or decline ("Atlas, cancel"), nothing runs.

Keypresses: **`b`** anomaly, **`q`** quit, **Ctrl-C** quit. In raw mode `isig` is off so Ctrl-C arrives as byte `0x03`; the keypress loop treats it as quit.

### Caveat on `SendText`

The Gemini SDK docs explicitly warn that interleaving `SendClientContent` (which `SendText` uses) with `SendRealtimeInput` (the mic stream) "may lead to unexpected behavior". For infrequent event injection this works in practice. If proactive narration starts producing weird turn-taking, we may need to switch to local TTS fed through the realtime audio path.

## Phase 2 dashboard: how it works

The Go HTTP server lives in `internal/dashboard`. Static assets (`index.html`, `styles.css`, `app.js`) are embedded via `//go:embed`, so the binary ships self-contained.

Routes:

- `GET /` — the single-page dashboard.
- `GET /events` — Server-Sent Events feed. Every monitor event, Atlas transcript, gate transition, and tool outcome flows through here.
- `POST /anomaly` — triggers the same simulated anomaly as pressing `b` in the terminal.

Event envelope on the wire (one JSON per SSE `data:` line):

```jsonc
{"kind":"status","state":"healthy|degraded|self-healed","message":"...","ts":"..."}
{"kind":"event","source":"monitor|atlas|gate|tool|system","level":"info|warn|error|ok","message":"...","ts":"..."}
{"kind":"atlas-said","text":"...","ts":"..."}
{"kind":"atlas-proposed","tool":"setStatus","args":{...},"ts":"..."}
{"kind":"atlas-cleared","ts":"..."}
```

The dashboard listens on `-dash :8081` by default; override with `go run ./cmd/voice-control-loop -dash :9000`.

The gate's `OnEvent` callback is the only new seam added to existing code; gate behaviour is unchanged (it still logs the same lines, still enforces the same confirm rule). `agent.Session` also now enables `OutputAudioTranscription` so the dashboard can show what Atlas actually said, not just what was proposed to him.

## Phase 3-live step A: live RTMP ingest from OBS

Requires `ffmpeg` on `PATH` (tested with 8.1).

```sh
go run ./cmd/voice-control-loop -ingest
```

On startup you'll see:

```
====================================================
 INGEST ENABLED. OBS stream settings:
   Server:     rtmp://localhost:1935/live
   Stream key: anything (e.g. 'stream')
 Live video served at: http://localhost:8081/stream/index.m3u8
====================================================
```

In OBS: **Settings > Stream > Service: Custom**, paste the Server, pick any Stream Key, click **Start Streaming**. Open **http://localhost:8081**. The "Live stream" panel appears, plays as soon as ffmpeg has produced the first segment or two (~2–4s after you click Start Streaming).

Under the hood:

- `internal/ingest.Supervisor` runs the ffmpeg command described below in a restart loop. Clean shutdown on `ctx.Done()` via SIGTERM then SIGKILL.
- Each ffmpeg start wipes the output directory so OBS reconnects produce a clean manifest instead of a frankenstein of two sessions.
- The dashboard server mounts `/stream/` on the ingest output dir with explicit MIME types (`application/vnd.apple.mpegurl` for `.m3u8`, `video/mp2t` for `.ts`); manifests are `no-cache`, segments are `max-age=3600, immutable`.
- `/config` returns `{"ingest": true|false}` so the browser knows whether to show the player.
- hls.js is loaded from a pinned CDN URL (`hls.js@1.5.17`); Safari falls back to native HLS.

The ffmpeg invocation:

```sh
ffmpeg -hide_banner -loglevel warning -nostdin \
  -listen 1 -timeout -1 -i rtmp://0.0.0.0:1935/live \
  -c:v copy \
  -c:a aac -ar 44100 -b:a 128k \
  -f hls -hls_time 2 -hls_list_size 6 \
  -hls_flags delete_segments+independent_segments+append_list+program_date_time+omit_endlist \
  -hls_segment_filename <outDir>/seg_%05d.ts \
  <outDir>/index.m3u8
```

Flags not available on your `ffmpeg` build would error at startup; verify with `ffmpeg -h muxer=hls` and `ffmpeg -h protocol=rtmp`.

Known limits of step A:
- Plain mpegts segments, not fMP4 + partial LL-HLS. End-to-end latency with hls.js low-latency mode is ~6–10s.
- One concurrent publisher. ffmpeg's `-listen 1` accepts one RTMP client at a time.
- Atlas does NOT yet observe the live stream for health; that's step B.

## Phase 3: picking the stream-health source

```sh
go run ./cmd/voice-control-loop                                     # default: sim
go run ./cmd/voice-control-loop -source=sim                         # explicit sim
go run ./cmd/voice-control-loop -source=real                        # real, default URL http://localhost:3000
go run ./cmd/voice-control-loop -source=real -stream-url=http://127.0.0.1:3000
```

**Sim mode (default).** `internal/monitor.Monitor` state machine; `b` key and dashboard "Break stream" button trigger a synthetic anomaly that auto-recovers in 2 seconds. No external dependency.

**Real mode.** `internal/monitor.PacerMonitor` opens an SSE connection to `${stream-url}/api/pacer/events` and parses the real pacer frames. Health classification:

| Pacer event | Our monitor's reaction |
|---|---|
| `delayed` (chaos out-of-order) | `EventAnomaly` with the detail string |
| `duplicated` (chaos duplicate post) | `EventAnomaly` with the detail string |
| `failed` (HTTP or network error) | `EventAnomaly` with the detail string |
| `received`, `produced`, `posting` | ignored (healthy flow) |
| `status` snapshot | ignored (not an event) |
| `: heartbeat` SSE comment | ignored |

Self-heal is a **quiet-timer heuristic**: after an anomaly, if no new anomaly arrives for 2 seconds, the monitor transitions to `StateSelfHealed` and emits `EventSelfHeal`. This mirrors the simulator so stats, Atlas narration, and dashboard event counts behave identically regardless of source.

Trade-off: self-heal fires on *silence*, not on positive evidence that the specific delayed segment landed. For the demo this is fine; for production you'd want per-segment resolution tracking. Noted and intentional.

In real mode, pressing `b` or clicking "Break stream" still works — it injects a synthetic anomaly through the same state machine path, so you can rehearse Atlas's narration flow without having to flip chaos on in the hls-orchestrator UI. All real anomalies continue to flow normally.

Reconnect: SSE drops are retried every 2 seconds. No state is lost; the monitor stays in whatever state it reached.

## Phase 2.5: read-only vs gated tools

Every `agent.Tool` reports `RequiresConfirmation() bool`:

| Tool | Confirmation? | What it does |
|---|---|---|
| `setStatus(state)` | yes | side-effecting; must pass the confirm gate |
| `snapshotIncident()` | yes | side-effecting; must pass the confirm gate |
| `getStreamStats()` | no | read-only; runs immediately, result returned to model inline |

The gate consults `RequiresConfirmation()` on every tool call. Read-only tools short-circuit the pending state entirely — no `atlas-proposed`/`atlas-cleared` events on the dashboard, just a single `[ok] getStreamStats answered (read-only): {state=healthy, uptime_seconds=42, ...}` line.

## Phase 2.5: heartbeat

```sh
go run ./cmd/voice-control-loop                     # 30s default
go run ./cmd/voice-control-loop -heartbeat 10s      # faster for demo
go run ./cmd/voice-control-loop -heartbeat 0        # disabled
```

Each tick injects `QUIET HEARTBEAT. Give the operator a brief status update.` via `sess.SendText`. The system instruction tells Atlas to call `getStreamStats` first, then say one short sentence; if nothing material has changed, keep it to a few words. Atlas is told NEVER to invent numbers.

## Tests

```sh
go test ./...
```

- `internal/agent/confirm_test.go` — 27 cases covering the confirm/reject/unclear matcher.
- `internal/monitor/monitor_test.go` — 4 cases covering state transitions, ignore-while-degraded, cycle, cancel-mid-flight (simulated monitor).
- `internal/monitor/pacer_test.go` — 7 cases for the real monitor: table-driven classifier against captured pacer frame shapes (11 subcases), SSE parse-and-skip-comments, quiet-window self-heal, burst collapse to single transition, retrigger after self-heal, synthetic trigger, end-to-end against a fake `httptest` SSE server.
- `internal/ingest/supervisor_test.go` — 5 cases: `BuildFFmpegArgs` includes expected flags, app-name slash trimming, `New` validates required fields, supervisor restarts after child exit (uses `/usr/bin/true` as a stand-in), supervisor stops on context cancel (uses `/bin/sleep`), output dir reset clears prior contents.
- `internal/dashboard/dashboard_test.go` (added) — `/config` reflects the ingest flag (both on and off), `/stream/*` absent when ingest disabled, HLS manifest served with `application/vnd.apple.mpegurl` and no-cache, HLS segment served with `video/mp2t` and max-age, directory traversal via `..%2f` cannot escape StreamDir.
- `internal/dashboard/dashboard_test.go` — 9 cases covering hub broadcast + slow-sub drop, `/anomaly` method gating, `/anomaly` trigger invocation, `/events` SSE round-trip, index + static asset serving.
- `internal/stats/stats_test.go` — 7 cases: initial snapshot, uptime tracks clock, tick increments only while healthy, anomaly bumps incident counter + timestamp, zero-time anomaly falls back to clock, self-heal is a no-op for the incident counter, defensive-copy of `LastIncidentAt`.
- `internal/tools/stats_test.go` — 4 cases: read-only flag, declaration basics, Run returns the expected shape with and without incidents.
- `internal/adapters/composed/*_test.go` — the composed provider with every external dependency faked once in `fakes_test.go`: in-memory STT/LLM/TTS stage doubles, and fake `whisper-cli` / `say` / `piper` binaries (the test binary re-invoked through a symlink). Covers the utterance pipeline, tool-call round trips and timeouts, graceful degradation when binaries are missing, WAV parsing/resampling, and an end-to-end run of the real core gate on top of the provider (read-only inline, gated ack, voice confirmation, SYSTEM NOTE).
- `internal/adapters/gemini/client_test.go` — genai client config per backend (Gemini API vs Vertex project/location/global default, never carrying credentials), startup validation (API key only for gemini, project only for vertex), `GOOGLE_GENAI_USE_VERTEXAI` handling, and an unconnected Live provider failing sends cleanly. No network.
- `internal/adapters/gemini/text_test.go` — reply parsing for the Flash text brain (thought parts never spoken, tool calls extracted, blocked prompts are errors).

## Layout

```
cmd/voice-control-loop/          entrypoint, flags, signal handling, wiring, Atlas persona
internal/ports/                  the canonical port interfaces + shared types (defined once)
internal/ports/portstest/        the single set of in-memory fakes for every port
internal/core/                   control loop, confirm gate, tool registry, status store, wake window, activity
internal/adapters/gemini/        Gemini Live provider + Flash text brain + the one genai client constructor (gemini | vertex)
internal/adapters/composed/      composed provider: whisper.cpp STT + text LLM + say/Piper TTS
internal/adapters/voice/         malgo mic capture, speaker playback, PTT / half-duplex mic gate
internal/adapters/sim/           simulated stream-health source
internal/adapters/pacer/         real stream-health source (hls-orchestrator pacer SSE)
internal/adapters/stats/         uptime, segment/incident counters
internal/adapters/tools/         setStatus, snapshotIncident, getStreamStats, shutdown
internal/adapters/dashboard/     Go HTTP server: static page, SSE, live HLS mount
internal/adapters/ingest/        ffmpeg RTMP->HLS supervisor
internal/adapters/keyboard/      raw-mode terminal keys
internal/adapters/httpinput/     typed operator utterances over HTTP
internal/adapters/logs/          log-line notifier
```

## Latency notes

Voice feels broken past about 500 ms end to end. P0 choices that affect this:

- 20 ms mic frames (640 bytes at 16 kHz mono s16le): low per-frame cost; small enough that barge-in in P1 will be responsive.
- Channel buffers of 16 to 32 frames: bounded queueing so a slow network surfaces as drops, not creeping lag.
- No manual resampling: miniaudio opens the OS devices at the exact rates the Gemini Live API wants (16 kHz in, 24 kHz out). The driver handles any native-rate conversion.

## Known limits in P0

- Session cap is 15 minutes (Gemini Live default). Fine for a demo; reconnection logic is a later phase.
- `SendRealtimeInput` is not goroutine-safe in the SDK; we fan audio through one sender goroutine.
- SDK marks the Live API as Preview. Pinned to v1.72.0.
