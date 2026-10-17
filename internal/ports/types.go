package ports

import "time"

// HealthState is the externally observable health of whatever an
// EventSource watches.
type HealthState int

const (
	HealthHealthy HealthState = iota
	HealthDegraded
	HealthSelfHealed
)

func (s HealthState) String() string {
	switch s {
	case HealthHealthy:
		return "healthy"
	case HealthDegraded:
		return "degraded"
	case HealthSelfHealed:
		return "self-healed"
	default:
		return "unknown"
	}
}

// HealthKind distinguishes anomaly notifications from recovery
// notifications.
type HealthKind int

const (
	HealthAnomaly HealthKind = iota
	HealthRecovered
)

func (k HealthKind) String() string {
	switch k {
	case HealthAnomaly:
		return "anomaly"
	case HealthRecovered:
		return "self-heal"
	default:
		return "unknown"
	}
}

// HealthEvent is what an EventSource publishes.
type HealthEvent struct {
	Kind    HealthKind
	Message string
	When    time.Time
}

// OperatorCommandKind labels what an OperatorCommand carries.
type OperatorCommandKind int

const (
	// CommandAudio carries one frame of operator speech for the brain.
	CommandAudio OperatorCommandKind = iota
	// CommandUtterance carries text the operator said or typed. It goes
	// through the confirm gate exactly like a spoken transcript.
	CommandUtterance
	// CommandInjectAnomaly asks the attached event sources to inject a
	// synthetic anomaly. Text is the anomaly message.
	CommandInjectAnomaly
)

// OperatorCommand is what an OperatorInput publishes.
type OperatorCommand struct {
	Kind  OperatorCommandKind
	Text  string
	Audio []byte
	// Source labels the originating input for logs ("dashboard", "http").
	Source string
}

// ConversationConfig is everything a provider needs to open a session.
type ConversationConfig struct {
	SystemInstruction string
	Tools             []ToolSpec
}

// ConversationEventKind labels a control-plane event from the brain.
type ConversationEventKind int

const (
	// EventToolCall: the brain wants a tool run. Call is set.
	EventToolCall ConversationEventKind = iota
	// EventUserTranscript: finalised transcript of the operator's speech.
	EventUserTranscript
	// EventAssistantTranscript: finalised transcript of the brain's speech.
	EventAssistantTranscript
	// EventInterrupted: the brain was cut off; queued audio should be dropped.
	EventInterrupted
)

// ConversationEvent is one item on ConversationProvider.Events.
type ConversationEvent struct {
	Kind ConversationEventKind
	Text string
	Call *ToolCall
}

// ToolCall is a request from the brain to run a tool.
type ToolCall struct {
	ID   string
	Name string
	Args map[string]any
}

// ToolResult answers a ToolCall.
type ToolResult struct {
	ID     string
	Name   string
	Result map[string]any
}

// ToolSpec is the provider-neutral declaration of a tool. Adapters
// translate it into their vendor's function-declaration format.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  *Schema
}

// SchemaType is a JSON-schema primitive type name.
type SchemaType string

const (
	TypeObject  SchemaType = "object"
	TypeString  SchemaType = "string"
	TypeNumber  SchemaType = "number"
	TypeInteger SchemaType = "integer"
	TypeBoolean SchemaType = "boolean"
	TypeArray   SchemaType = "array"
)

// Schema is the JSON-schema subset tools use to describe parameters.
type Schema struct {
	Type        SchemaType
	Description string
	Properties  map[string]*Schema
	Required    []string
	Items       *Schema
}

// NotificationKind labels an outbound notification. The string values
// are the dashboard SSE wire discriminators, so the browser client is
// unchanged.
type NotificationKind string

const (
	// NoteStatus: authoritative state changed. State, Message.
	NoteStatus NotificationKind = "status"
	// NoteLog: a log-style line. Source, Level, Message.
	NoteLog NotificationKind = "event"
	// NoteAssistantSaid: the brain said something. Text.
	NoteAssistantSaid NotificationKind = "atlas-said"
	// NoteProposed: a gated tool call is awaiting confirmation. Tool, Args.
	NoteProposed NotificationKind = "atlas-proposed"
	// NoteCleared: the pending proposal resolved.
	NoteCleared NotificationKind = "atlas-cleared"
	// NoteMicState: push-to-talk opened or closed. State, Message.
	NoteMicState NotificationKind = "mic-state"
	// NoteHealth: a raw health event, for observers such as stats. Health.
	NoteHealth NotificationKind = "health"
)

// Notification levels for NoteLog.
const (
	LevelInfo  = "info"
	LevelWarn  = "warn"
	LevelError = "error"
	LevelOK    = "ok"
)

// Notification is the single outbound envelope. Fields that do not
// apply to a kind are left zero.
type Notification struct {
	Kind    NotificationKind
	State   string
	Source  string
	Level   string
	Tool    string
	Args    map[string]any
	Text    string
	Message string
	Health  *HealthEvent
	When    time.Time
}
