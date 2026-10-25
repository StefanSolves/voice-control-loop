package composed

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"voice-control-loop/internal/core"
	"voice-control-loop/internal/ports"
	"voice-control-loop/internal/ports/portstest"
)

func TestUtteranceFlowsThroughSTTLLMTTS(t *testing.T) {
	stt := &fakeSTT{script: []string{"Atlas, status please"}}
	llm := &fakeLLM{}
	tts := &fakeTTS{}
	p, _ := connect(t, Options{STT: stt, LLM: llm, TTS: tts})

	say(p, 500*time.Millisecond)

	if ev := nextEvent(t, p); ev.Kind != ports.EventUserTranscript || ev.Text != "Atlas, status please" {
		t.Fatalf("first event = %+v, want the user transcript", ev)
	}
	ev := nextEvent(t, p)
	if ev.Kind != ports.EventAssistantTranscript || ev.Text != "echo: Atlas, status please" {
		t.Fatalf("second event = %+v, want the assistant transcript", ev)
	}
	if got, want := drainAudio(p), ttsBytesPerChar*len(ev.Text); got != want {
		t.Errorf("audio out = %d bytes, want %d", got, want)
	}
	if heard := stt.Heard(); len(heard) != 1 || len(heard[0]) != len(speech(500*time.Millisecond)) {
		t.Errorf("STT should hear the whole utterance once; got %d utterances", len(heard))
	}
}

func TestConnectOpensLLMWithConfig(t *testing.T) {
	llm := &fakeLLM{}
	connect(t, Options{LLM: llm})
	if llm.Config().SystemInstruction != "be Atlas" {
		t.Errorf("LLM opened with %+v, want the system instruction passed through", llm.Config())
	}
}

func TestConnectFailsOnlyWithoutUsableLLM(t *testing.T) {
	if err := New(Options{}).Connect(context.Background(), ports.ConversationConfig{}); err == nil {
		t.Error("Connect without an LLM must fail")
	}
	llm := &fakeLLM{OpenErr: errors.New("bad key")}
	if err := New(Options{LLM: llm}).Connect(context.Background(), ports.ConversationConfig{}); err == nil {
		t.Error("Connect must surface an LLM open error")
	}
}

func TestShortUtteranceIgnored(t *testing.T) {
	stt := &fakeSTT{script: []string{"should not be heard"}}
	p, _ := connect(t, Options{STT: stt, LLM: &fakeLLM{}})

	say(p, 100*time.Millisecond) // below DefaultMinUtterance
	time.Sleep(50 * time.Millisecond)
	if n := len(stt.Heard()); n != 0 {
		t.Errorf("STT ran %d times on an accidental tap, want 0", n)
	}
}

func TestBeginUtteranceDropsStaleAudio(t *testing.T) {
	stt := &fakeSTT{script: []string{"hi"}}
	p, _ := connect(t, Options{STT: stt, LLM: &fakeLLM{}})

	_ = p.SendAudio(speech(time.Second)) // trailing frames from an old turn
	say(p, 500*time.Millisecond)
	nextEvent(t, p)
	if heard := stt.Heard(); len(heard) != 1 || len(heard[0]) != len(speech(500*time.Millisecond)) {
		t.Errorf("STT heard %d bytes, want only the new 0.5 s utterance", len(heard[0]))
	}
}

func TestTextTurnsSkipSTT(t *testing.T) {
	stt := &fakeSTT{}
	llm := &fakeLLM{}
	p, _ := connect(t, Options{STT: stt, LLM: llm})

	_ = p.SendText("QUIET HEARTBEAT.")
	if ev := nextEvent(t, p); ev.Kind != ports.EventAssistantTranscript {
		t.Fatalf("text turn must go straight to the LLM; got %+v", ev)
	}
	if len(stt.Heard()) != 0 {
		t.Error("text turns must not run STT")
	}
}

func TestToolCallWaitsForResultThenContinues(t *testing.T) {
	llm := &fakeLLM{
		OnText: func(string) (string, []ports.ToolCall) {
			return "Checking.", []ports.ToolCall{{Name: "getStreamStats"}}
		},
		OnResults: func(res []ports.ToolResult) (string, []ports.ToolCall) {
			return "All healthy.", nil
		},
	}
	p, _ := connect(t, Options{LLM: llm})
	_ = p.SendText("Atlas, status?")

	ev := nextEvent(t, p)
	if ev.Kind != ports.EventToolCall || ev.Call.Name != "getStreamStats" || ev.Call.ID == "" {
		t.Fatalf("want a tool call with a minted ID, got %+v", ev)
	}
	if ev := nextEvent(t, p); ev.Text != "Checking." {
		t.Fatalf("want the pre-tool reply spoken, got %+v", ev)
	}
	_ = p.SendToolResult(ports.ToolResult{ID: ev.Call.ID, Name: "getStreamStats", Result: map[string]any{"state": "healthy"}})
	_ = p.SendToolResult(ports.ToolResult{ID: "stale", Name: "x"}) // ignored
	if ev := nextEvent(t, p); ev.Text != "All healthy." {
		t.Fatalf("want the follow-up reply, got %+v", ev)
	}
	res := llm.Results()
	if len(res) != 1 || len(res[0]) != 1 || res[0][0].Result["state"] != "healthy" {
		t.Errorf("LLM got tool results %+v, want the one answer", res)
	}
}

func TestToolTimeoutEndsTurn(t *testing.T) {
	llm := &fakeLLM{OnText: func(text string) (string, []ports.ToolCall) {
		if text == "first" {
			return "", []ports.ToolCall{{ID: "c1", Name: "getStreamStats"}}
		}
		return "second reply", nil
	}}
	p, _ := connect(t, Options{LLM: llm, ToolTimeout: 20 * time.Millisecond})
	_ = p.SendText("first")
	nextEvent(t, p) // tool call, never answered
	_ = p.SendText("second")
	if ev := nextEvent(t, p); ev.Text != "second reply" {
		t.Fatalf("worker must move on after the tool timeout; got %+v", ev)
	}
	if len(llm.Results()) != 0 {
		t.Error("no results should reach the LLM for a timed-out call")
	}
}

func TestMissingSTTDegradesGracefully(t *testing.T) {
	stt := &fakeSTT{checkEr: errors.New("whisper-cli not found; brew install whisper-cpp")}
	p, _ := connect(t, Options{STT: stt, LLM: &fakeLLM{}})

	say(p, 500*time.Millisecond)
	_ = p.SendText("typed turn")
	if ev := nextEvent(t, p); ev.Kind != ports.EventAssistantTranscript || ev.Text != "echo: typed turn" {
		t.Fatalf("typed turns must still work without STT; got %+v", ev)
	}
	if len(stt.Heard()) != 0 {
		t.Error("a stage that failed Check must not be called")
	}
}

func TestMissingRealBinariesDegradeGracefully(t *testing.T) {
	p, _ := connect(t, Options{
		STT: &Whisper{Bin: "/nonexistent/whisper-cli", Model: "/nonexistent/m.bin"},
		LLM: &fakeLLM{},
		TTS: &Say{Bin: "/nonexistent/say"},
	})
	_ = p.SendText("hello")
	if ev := nextEvent(t, p); ev.Text != "echo: hello" {
		t.Fatalf("reply transcript must still arrive without TTS; got %+v", ev)
	}
	if n := drainAudio(p); n != 0 {
		t.Errorf("no audio expected without TTS, got %d bytes", n)
	}
}

func TestCloseEndsSession(t *testing.T) {
	p, _ := connect(t, Options{LLM: &fakeLLM{}})
	_ = p.Close()
	select {
	case _, ok := <-p.Events():
		if ok {
			t.Fatal("unexpected event after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("Events must close after Close")
	}
}

// TestCoreGateDrivesComposedProvider runs the unchanged core (gate,
// read-only vs side-effecting policy, registry) on top of the composed
// provider: a read-only tool answers inline, a gated tool is acked as
// awaiting confirmation and only runs once the operator says "Atlas,
// do it", after which the LLM receives the SYSTEM NOTE.
func TestCoreGateDrivesComposedProvider(t *testing.T) {
	stats := &portstest.Tool{ToolName: "getStreamStats", Result: map[string]any{"state": "healthy"}}
	setStatus := &portstest.Tool{ToolName: "setStatus", NeedsConfirm: true}

	stt := &fakeSTT{script: []string{"Atlas, status?", "Atlas, go to standby", "Atlas, do it"}}
	llm := &fakeLLM{
		OnText: func(text string) (string, []ports.ToolCall) {
			switch text {
			case "Atlas, status?":
				return "", []ports.ToolCall{{Name: "getStreamStats"}}
			case "Atlas, go to standby":
				return "Standby, shall I?", []ports.ToolCall{{Name: "setStatus", Args: map[string]any{"state": "standby"}}}
			}
			return "Okay.", nil
		},
		OnResults: func(res []ports.ToolResult) (string, []ports.ToolCall) {
			if res[0].Name == "getStreamStats" {
				return "We're healthy.", nil
			}
			return "", nil
		},
	}
	sink := &portstest.AudioSink{}
	notes := &portstest.Notifier{}
	p := New(Options{STT: stt, LLM: llm, TTS: &fakeTTS{}, SettleDelay: 5 * time.Millisecond})
	agent := core.New(core.Config{
		Provider:          p,
		Tools:             core.NewRegistry(stats, setStatus),
		Notifier:          notes,
		Audio:             sink,
		SystemInstruction: "be Atlas",
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Run(ctx) }()
	if !portstest.Eventually(time.Second, func() bool { return llm.Config().SystemInstruction != "" }) {
		t.Fatal("core never connected the provider")
	}
	if got := len(llm.Config().Tools); got != 2 {
		t.Errorf("LLM opened with %d tools, want the registry's 2", got)
	}

	// Read-only: runs immediately, result goes back to the LLM.
	say(p, 500*time.Millisecond)
	if !portstest.Eventually(2*time.Second, func() bool { return len(llm.Results()) == 1 }) {
		t.Fatal("read-only tool result never reached the LLM")
	}
	if stats.RunCount() != 1 || llm.Results()[0][0].Result["state"] != "healthy" {
		t.Errorf("read-only tool: runs=%d results=%+v", stats.RunCount(), llm.Results())
	}

	// Side-effecting: the gate acks, the tool does NOT run yet.
	say(p, 500*time.Millisecond)
	if !portstest.Eventually(2*time.Second, func() bool { return len(llm.Results()) == 2 }) {
		t.Fatal("gated tool ack never reached the LLM")
	}
	if got := llm.Results()[1][0].Result["status"]; got != "awaiting_confirmation" {
		t.Errorf("gated tool answered with status %v, want awaiting_confirmation", got)
	}
	if setStatus.RunCount() != 0 {
		t.Fatal("gated tool ran before the operator confirmed")
	}
	if len(notes.OfKind(ports.NoteProposed)) != 1 {
		t.Error("dashboard should show one pending proposal")
	}

	// Operator confirms by voice: the gate runs it and tells the LLM.
	say(p, 500*time.Millisecond)
	if !portstest.Eventually(2*time.Second, func() bool { return setStatus.RunCount() == 1 }) {
		t.Fatal("confirmed tool never ran")
	}
	if setStatus.LastArgs()["state"] != "standby" {
		t.Errorf("tool ran with %v, want state=standby", setStatus.LastArgs())
	}
	if !portstest.Eventually(2*time.Second, func() bool {
		for _, text := range llm.Texts() {
			if strings.HasPrefix(text, "SYSTEM NOTE: operator confirmed") {
				return true
			}
		}
		return false
	}) {
		t.Errorf("LLM never received the confirmation SYSTEM NOTE; texts=%q", llm.Texts())
	}
	if !portstest.Eventually(time.Second, func() bool { return len(sink.Played()) > 0 }) {
		t.Error("replies should be played through the audio sink")
	}
}
