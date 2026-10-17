// Package ports is the single canonical definition of every interface
// (port) the domain core talks through, plus the shared value types those
// ports pass around. Nothing here imports a vendor SDK, net/http, an
// audio library, or any adapter. Every other package that needs one of
// these types imports it from here; nothing redeclares them.
//
// Driving (inbound) ports, implemented by adapters that push into the core:
//   - EventSource:   health / anomaly / recovery events
//   - OperatorInput: operator speech audio, typed utterances, commands
//
// Driven (outbound) ports, implemented by adapters the core calls out to:
//   - ConversationProvider: the "brain" (speech-to-speech or STT+LLM+TTS)
//   - Tool:                 an action executor the brain may call
//   - Notifier:             outbound domain notifications (dashboard, logs)
//   - AudioSink:            where the brain's speech is played
//
// Adapter-to-adapter control:
//   - AnomalyTrigger: lets an operator inject a synthetic anomaly into a source
//   - PushToTalk:     lets operator controls open/close the voice mic
package ports

import "context"

// EventSource emits health events (anomaly, recovery) into the core.
// The core does not know what is being monitored; streaming/HLS is just
// the first family of sources.
//
// Implemented today: simulated monitor, hls-orchestrator pacer SSE.
//
// Extension points (documented, not built):
//   - Webhook source: an HTTP handler that accepts POSTed alerts
//     (Alertmanager, Grafana, Datadog) and maps each to a HealthEvent.
//   - Kafka / NATS source: a consumer-group subscriber on a health topic
//     that decodes messages into HealthEvents. Run blocks on the consumer
//     loop; Events is the decoded stream.
//
// Both only need Run + Events + Name; no core change is required.
type EventSource interface {
	// Name is a short human label for logs ("sim", "pacer").
	Name() string
	// Run produces events until ctx is done. It must return promptly on
	// cancellation. Sources that are push-driven (no background work)
	// may simply block on ctx.Done().
	Run(ctx context.Context) error
	// Events is the stream of health transitions. Never closed while
	// Run is active.
	Events() <-chan HealthEvent
}

// AnomalyTrigger is implemented by event sources that accept a
// synthetic anomaly (demo button, 'b' key). The core type-asserts an
// EventSource against it when an operator asks for an injection.
type AnomalyTrigger interface {
	TriggerAnomaly(ctx context.Context, message string)
}

// OperatorInput delivers operator input into the core: raw speech
// audio for the brain, typed utterances that go through the confirm
// gate, and commands such as "inject an anomaly".
//
// Implemented today: voice (mic), dashboard button, HTTP POST,
// terminal keyboard.
type OperatorInput interface {
	Name() string
	// Commands is the input's stream. The core consumes it until ctx
	// is done or the channel is closed.
	Commands() <-chan OperatorCommand
}

// PushToTalk is the operator-facing control on the voice input's mic.
// The keyboard and dashboard adapters drive it; the voice adapter
// implements it.
type PushToTalk interface {
	Open()
	Close()
	Toggle() bool
}

// ConversationProvider is the brain. It is shaped around a turn-based
// conversation with audio in/out and tool calling so that both a native
// speech-to-speech model (Gemini Live) and a composed STT+LLM+TTS stack
// (Claude) can implement it.
//
// Media plane: SendAudio (operator speech in) and AudioOut (assistant
// speech out), 16 kHz / 24 kHz mono s16le PCM respectively.
//
// Control plane: SendText (inject a system/operator text turn),
// SendToolResult (answer a ToolCall), and Events (tool calls,
// transcripts, interruptions), delivered in the order they happened.
//
// Implementations must make all Send* methods safe for concurrent use.
type ConversationProvider interface {
	// Name is a short human label for logs ("gemini", "claude").
	Name() string
	// Connect opens the session. Must be called once, before any other
	// method. The session lives until ctx is done or Close is called.
	Connect(ctx context.Context, cfg ConversationConfig) error
	// SendAudio forwards one frame of operator speech.
	SendAudio(pcm []byte) error
	// SendText injects a text turn the brain should respond to.
	SendText(text string) error
	// SendToolResult answers a ToolCall the brain issued.
	SendToolResult(res ToolResult) error
	// Events is the ordered control-plane stream. Closed when the
	// session ends.
	Events() <-chan ConversationEvent
	// AudioOut is the assistant's speech. Closed when the session ends.
	AudioOut() <-chan []byte
	Close() error
}

// Tool is an action executor the brain may call. RequiresConfirmation
// separates side-effecting tools (which must pass the human-in-the-loop
// confirm gate) from read-only tools (which run immediately).
type Tool interface {
	Spec() ToolSpec
	RequiresConfirmation() bool
	Run(args map[string]any) (map[string]any, error)
}

// Notifier receives outbound domain notifications. Implementations
// must not block for long; fan out asynchronously if needed.
type Notifier interface {
	Notify(n Notification)
}

// AudioSink plays the assistant's speech.
type AudioSink interface {
	PlayAudio(pcm []byte) error
	// FlushAudio drops any queued audio (the brain was interrupted).
	FlushAudio()
}
