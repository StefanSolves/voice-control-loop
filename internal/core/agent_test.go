package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"voice-control-loop/internal/ports"
	"voice-control-loop/internal/ports/portstest"
)

const waitFor = time.Second

// agentFixture wires an Agent to nothing but port fakes.
type agentFixture struct {
	provider *portstest.Provider
	source   *portstest.Source
	input    *portstest.Input
	notes    *portstest.Notifier
	audio    *portstest.AudioSink
	gated    *portstest.Tool
	readOnly *portstest.Tool
	agent    *Agent
	cancel   context.CancelFunc
	done     chan error
}

func startAgent(t *testing.T, mutate func(*Config)) *agentFixture {
	t.Helper()
	f := &agentFixture{
		provider: portstest.NewProvider(),
		source:   portstest.NewSource(),
		input:    portstest.NewInput(),
		notes:    &portstest.Notifier{},
		audio:    &portstest.AudioSink{},
		gated:    &portstest.Tool{ToolName: "setStatus", NeedsConfirm: true},
		readOnly: &portstest.Tool{ToolName: "getStreamStats", Result: map[string]any{"state": "healthy"}},
		done:     make(chan error, 1),
	}
	cfg := Config{
		Provider:          f.provider,
		Tools:             NewRegistry(f.gated, f.readOnly),
		Sources:           []ports.EventSource{f.source},
		Inputs:            []ports.OperatorInput{f.input},
		Notifier:          f.notes,
		Audio:             f.audio,
		SystemInstruction: "you are a test brain",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	f.agent = New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	f.cancel = cancel
	go func() { f.done <- f.agent.Run(ctx) }()
	if !portstest.Eventually(waitFor, func() bool { ok, _ := f.provider.Connected(); return ok }) {
		t.Fatal("agent never connected the provider")
	}
	t.Cleanup(f.stop)
	return f
}

func (f *agentFixture) stop() {
	f.cancel()
	<-f.done
}

func textsContain(p *portstest.Provider, substr string) bool {
	for _, txt := range p.Texts() {
		if strings.Contains(txt, substr) {
			return true
		}
	}
	return false
}

// TestAgentEndToEndWithOnlyFakes proves the domain core runs a full
// operator session with no real provider, transport, audio or source:
// connect, health anomaly + recovery narration, gated proposal + spoken
// confirmation, read-only tool, audio in/out, interruption, injection.
func TestAgentEndToEndWithOnlyFakes(t *testing.T) {
	f := startAgent(t, nil)

	// Connect carried the system instruction and every registered tool.
	_, cfg := f.provider.Connected()
	if cfg.SystemInstruction != "you are a test brain" {
		t.Errorf("system instruction not passed through: %q", cfg.SystemInstruction)
	}
	if len(cfg.Tools) != 2 || cfg.Tools[0].Name != "setStatus" || cfg.Tools[1].Name != "getStreamStats" {
		t.Errorf("tool specs not advertised in registration order: %+v", cfg.Tools)
	}

	// Health: anomaly then recovery. Status flips and the brain is
	// asked to narrate, mentioning the original anomaly.
	f.source.Emit(ports.HealthAnomaly, "segments out of order")
	if !portstest.Eventually(waitFor, func() bool { return f.agent.Store().Get().State == "degraded" }) {
		t.Fatalf("anomaly should set degraded, got %q", f.agent.Store().Get().State)
	}
	f.source.Emit(ports.HealthRecovered, "pipeline self-healed")
	if !portstest.Eventually(waitFor, func() bool { return textsContain(f.provider, "segments out of order") }) {
		t.Fatalf("recovery narration should mention the anomaly; texts=%q", f.provider.Texts())
	}
	if got := f.agent.Store().Get().State; got != "self-healed" {
		t.Errorf("recovery should set self-healed, got %q", got)
	}

	// Gated tool: proposal is acked, nothing runs until the operator
	// confirms by voice.
	f.provider.EmitToolCall("c1", "setStatus", map[string]any{"state": "standby"})
	if !portstest.Eventually(waitFor, func() bool { return len(f.provider.ToolResults()) == 1 }) {
		t.Fatal("proposal should be acked immediately")
	}
	if f.gated.RunCount() != 0 {
		t.Fatal("gated tool must not run before confirmation")
	}
	f.provider.EmitUserTranscript("Atlas, do it")
	if !portstest.Eventually(waitFor, func() bool { return f.gated.RunCount() == 1 }) {
		t.Fatal("spoken confirmation should run the gated tool")
	}
	if !portstest.Eventually(waitFor, func() bool { return textsContain(f.provider, "SYSTEM NOTE: operator confirmed") }) {
		t.Error("brain should be told the outcome via SYSTEM NOTE")
	}

	// Read-only tool bypasses the gate and answers with its result.
	f.provider.EmitToolCall("r1", "getStreamStats", nil)
	if !portstest.Eventually(waitFor, func() bool { return f.readOnly.RunCount() == 1 }) {
		t.Fatal("read-only tool should run immediately")
	}
	if !portstest.Eventually(waitFor, func() bool {
		res := f.provider.ToolResults()
		return len(res) == 2 && res[1].ID == "r1" && res[1].Result["state"] == "healthy"
	}) {
		t.Errorf("read-only result should be returned to the brain; got %+v", f.provider.ToolResults())
	}

	// Media plane: operator audio reaches the brain, brain audio reaches
	// the sink, interruption flushes the sink.
	f.input.Send(ports.OperatorCommand{Kind: ports.CommandAudio, Audio: []byte{1, 2}})
	if !portstest.Eventually(waitFor, func() bool { return len(f.provider.AudioIn()) == 1 }) {
		t.Error("operator audio should be forwarded to the provider")
	}
	f.provider.EmitAudio([]byte{3, 4})
	if !portstest.Eventually(waitFor, func() bool { return len(f.audio.Played()) == 1 }) {
		t.Error("assistant audio should be played")
	}
	f.provider.Emit(ports.ConversationEvent{Kind: ports.EventInterrupted})
	if !portstest.Eventually(waitFor, func() bool { return f.audio.Flushes() == 1 }) {
		t.Error("interruption should flush the audio sink")
	}

	// Assistant transcript reaches observers.
	f.provider.Emit(ports.ConversationEvent{Kind: ports.EventAssistantTranscript, Text: "all good"})
	if !portstest.Eventually(waitFor, func() bool { return len(f.notes.OfKind(ports.NoteAssistantSaid)) == 1 }) {
		t.Error("assistant transcript should be notified")
	}

	// Operator injection is routed to sources that accept it.
	f.input.Send(ports.OperatorCommand{Kind: ports.CommandInjectAnomaly, Text: "button pressed"})
	if !portstest.Eventually(waitFor, func() bool { return len(f.source.Triggers()) == 1 }) {
		t.Error("inject command should reach the source's AnomalyTrigger")
	}

	// Observers saw the proposal and its clearing.
	if len(f.notes.OfKind(ports.NoteProposed)) != 1 || len(f.notes.OfKind(ports.NoteCleared)) != 1 {
		t.Errorf("want one proposed + one cleared notification, got %d / %d",
			len(f.notes.OfKind(ports.NoteProposed)), len(f.notes.OfKind(ports.NoteCleared)))
	}
	if len(f.notes.OfKind(ports.NoteHealth)) < 2 {
		t.Error("raw health events should be notified for observers such as stats")
	}
}

// TestAgentProposalAndConfirmInEitherOrder: the operator's "do it" can
// reach the core before or after the tool-call frame; either way the
// tool runs exactly once (the grace window covers the early case).
func TestAgentProposalAndConfirmInEitherOrder(t *testing.T) {
	for _, callFirst := range []bool{true, false} {
		name := "utter then call"
		if callFirst {
			name = "call then utter"
		}
		t.Run(name, func(t *testing.T) {
			f := startAgent(t, nil)
			// Open the wake window so a bare "do it" is engaged.
			f.provider.EmitUserTranscript("atlas")

			if callFirst {
				f.provider.EmitToolCall("c1", "setStatus", nil)
				f.provider.EmitUserTranscript("do it")
			} else {
				f.provider.EmitUserTranscript("do it")
				f.provider.EmitToolCall("c1", "setStatus", nil)
			}
			if !portstest.Eventually(waitFor, func() bool { return f.gated.RunCount() == 1 }) {
				t.Fatalf("tool must run exactly once; runs=%d", f.gated.RunCount())
			}
			time.Sleep(20 * time.Millisecond)
			if got := f.gated.RunCount(); got != 1 {
				t.Fatalf("tool must run exactly once; runs=%d", got)
			}
		})
	}
}

// TestAgentTypedUtteranceConfirms: a typed utterance from a non-voice
// input (HTTP, dashboard) is forwarded to the brain and goes through
// the same confirm gate as speech.
func TestAgentTypedUtteranceConfirms(t *testing.T) {
	f := startAgent(t, nil)
	f.provider.EmitToolCall("c1", "setStatus", nil)
	if !portstest.Eventually(waitFor, func() bool { return len(f.provider.ToolResults()) == 1 }) {
		t.Fatal("proposal should be acked")
	}
	f.input.Say("Atlas, go ahead")
	if !portstest.Eventually(waitFor, func() bool { return f.gated.RunCount() == 1 }) {
		t.Fatal("typed confirmation should run the gated tool")
	}
	if !textsContain(f.provider, "Atlas, go ahead") {
		t.Errorf("typed utterance should be forwarded to the brain; texts=%q", f.provider.Texts())
	}
}

// TestAgentStrayChatterDoesNotConfirm: without the name or an open
// window, an affirmative is ignored and the tool stays pending.
func TestAgentStrayChatterDoesNotConfirm(t *testing.T) {
	f := startAgent(t, func(c *Config) { c.WakeWindow = time.Nanosecond })
	f.provider.EmitToolCall("c1", "setStatus", nil)
	time.Sleep(5 * time.Millisecond) // let the proposal's window lapse
	f.provider.EmitUserTranscript("yes")
	time.Sleep(30 * time.Millisecond)
	if f.gated.RunCount() != 0 {
		t.Fatal("stray 'yes' outside the wake window must not run a gated tool")
	}
}

// TestAgentHeartbeatInjectsPromptWhenIdle: the heartbeat prompt reaches
// the brain when nothing else is happening.
func TestAgentHeartbeatInjectsPromptWhenIdle(t *testing.T) {
	f := startAgent(t, func(c *Config) {
		c.HeartbeatEvery = 10 * time.Millisecond
		c.HeartbeatQuiet = time.Nanosecond
		c.Prompts.Heartbeat = "HEARTBEAT-TEST"
	})
	if !portstest.Eventually(waitFor, func() bool { return textsContain(f.provider, "HEARTBEAT-TEST") }) {
		t.Fatal("heartbeat prompt should be injected when idle")
	}
}

// TestAgentHeartbeatSuppressedWhileProposalPending: never interrupt an
// operator's confirm turn with a status update.
func TestAgentHeartbeatSuppressedWhileProposalPending(t *testing.T) {
	f := startAgent(t, func(c *Config) {
		c.HeartbeatEvery = 10 * time.Millisecond
		c.HeartbeatQuiet = time.Nanosecond
		c.Prompts.Heartbeat = "HEARTBEAT-TEST"
	})
	f.provider.EmitToolCall("c1", "setStatus", nil)
	// Wait until the proposal is registered before sampling.
	if !portstest.Eventually(waitFor, func() bool { return len(f.provider.ToolResults()) == 1 }) {
		t.Fatal("proposal should be acked")
	}
	before := len(f.provider.Texts())
	time.Sleep(60 * time.Millisecond)
	for _, txt := range f.provider.Texts()[before:] {
		if txt == "HEARTBEAT-TEST" {
			t.Fatal("heartbeat must not fire while a proposal is pending")
		}
	}
}

func TestRegistryRejectsDuplicatesAndAllowsCustomTools(t *testing.T) {
	reg := NewRegistry(&portstest.Tool{ToolName: "a"})
	if err := reg.Register(&portstest.Tool{ToolName: "custom"}); err != nil {
		t.Fatalf("custom tool should register: %v", err)
	}
	if err := reg.Register(&portstest.Tool{ToolName: "a"}); err == nil {
		t.Error("duplicate name must be rejected")
	}
	if err := reg.Register(&portstest.Tool{}); err == nil {
		t.Error("empty name must be rejected")
	}
	if _, ok := reg.Lookup("custom"); !ok {
		t.Error("registered custom tool should be found")
	}
	if specs := reg.Specs(); len(specs) != 2 || specs[1].Name != "custom" {
		t.Errorf("specs should list tools in registration order, got %+v", specs)
	}
}
