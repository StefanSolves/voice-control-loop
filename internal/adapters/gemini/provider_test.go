package gemini

import (
	"testing"

	"google.golang.org/genai"

	"voice-control-loop/internal/ports"
)

// decideFlushes is the pure classifier that replaces the ad-hoc
// in-line flush logic in recvLoop. Tests here cover the input-flush
// fix for the "operator's spoken yes never reaches the gate" bug.

func TestDecideFlushes_NoServerContent_NoFlush(t *testing.T) {
	p := decideFlushes(nil, true, true)
	if p.input || p.output {
		t.Errorf("nil ServerContent must not request any flush, got %+v", p)
	}
}

func TestDecideFlushes_InputFinishedFlushesInput(t *testing.T) {
	sc := &genai.LiveServerContent{
		InputTranscription: &genai.Transcription{Text: "", Finished: true},
	}
	p := decideFlushes(sc, true, false)
	if !p.input {
		t.Error("InputTranscription.Finished with buffered input must flush input")
	}
	if p.output {
		t.Error("output buffer is empty, must not flush")
	}
}

func TestDecideFlushes_InputFinishedButEmptyBufferDoesNotFlush(t *testing.T) {
	// If we have nothing buffered, Finished must not produce an empty
	// transcript downstream (recvLoop also re-checks).
	sc := &genai.LiveServerContent{
		InputTranscription: &genai.Transcription{Finished: true},
	}
	p := decideFlushes(sc, false, false)
	if p.input {
		t.Error("Finished with no buffered input must not request an input flush")
	}
}

func TestDecideFlushes_InputChunkWithoutFinishedDoesNotFlush(t *testing.T) {
	// This is the bug the user hit: chunks arrive, Finished never
	// shows up, flush must come from a different signal.
	sc := &genai.LiveServerContent{
		InputTranscription: &genai.Transcription{Text: "yes", Finished: false},
	}
	p := decideFlushes(sc, true, false)
	if p.input {
		t.Error("input chunk alone (no Finished) must not request a flush; wait for a turn-end signal")
	}
}

func TestDecideFlushes_ModelTurnFlushesPendingInput(t *testing.T) {
	// The core fix: as soon as the model starts generating a response
	// (ModelTurn with parts arrives) the user's turn must have ended,
	// so flush any buffered input even though Finished was never set.
	sc := &genai.LiveServerContent{
		ModelTurn: &genai.Content{
			Parts: []*genai.Part{{InlineData: &genai.Blob{Data: []byte{0x00}}}},
		},
	}
	p := decideFlushes(sc, true, false)
	if !p.input {
		t.Error("ModelTurn starting while input is buffered must flush input")
	}
}

func TestDecideFlushes_OutputTranscriptStartingFlushesPendingInput(t *testing.T) {
	// Symmetric to ModelTurn: if the server is already streaming the
	// model's text output, the user's turn is over.
	sc := &genai.LiveServerContent{
		OutputTranscription: &genai.Transcription{Text: "I'll proceed"},
	}
	p := decideFlushes(sc, true, false)
	if !p.input {
		t.Error("OutputTranscription with text while input is buffered must flush input")
	}
}

func TestDecideFlushes_ModelTurnWithoutBufferedInputDoesNotFlush(t *testing.T) {
	sc := &genai.LiveServerContent{
		ModelTurn: &genai.Content{
			Parts: []*genai.Part{{InlineData: &genai.Blob{Data: []byte{0x00}}}},
		},
	}
	p := decideFlushes(sc, false, false)
	if p.input {
		t.Error("empty input buffer must never request a flush")
	}
}

func TestDecideFlushes_OutputFinishedFlushesOutput(t *testing.T) {
	sc := &genai.LiveServerContent{
		OutputTranscription: &genai.Transcription{Finished: true},
	}
	p := decideFlushes(sc, false, true)
	if !p.output {
		t.Error("OutputTranscription.Finished with buffered output must flush output")
	}
}

func TestDecideFlushes_TurnCompleteFlushesBothIfBuffered(t *testing.T) {
	sc := &genai.LiveServerContent{TurnComplete: true}
	p := decideFlushes(sc, true, true)
	if !p.input || !p.output {
		t.Errorf("TurnComplete should flush both buffered sides, got %+v", p)
	}
}

func TestDecideFlushes_GenerationCompleteFlushesBothIfBuffered(t *testing.T) {
	sc := &genai.LiveServerContent{GenerationComplete: true}
	p := decideFlushes(sc, true, true)
	if !p.input || !p.output {
		t.Errorf("GenerationComplete should flush both buffered sides, got %+v", p)
	}
}

func TestDecideFlushes_InterruptedFlushesOutputOnly(t *testing.T) {
	// Interrupted means the model was cut mid-sentence. The partial
	// Atlas reply should be flushed so "Last said" shows it. Input is
	// still being transcribed, we do NOT flush it on Interrupted.
	sc := &genai.LiveServerContent{Interrupted: true}
	p := decideFlushes(sc, true, true)
	if p.input {
		t.Error("Interrupted must not flush input")
	}
	if !p.output {
		t.Error("Interrupted must flush any buffered Atlas reply")
	}
}

// Full user-turn scenario, step by step:
//  1. Several InputTranscription chunks arrive, no Finished.
//  2. Server starts the model turn with a ModelTurn message.
//  3. decideFlushes requests an input flush at step 2.
func TestDecideFlushes_RegressionYesNeverFlushed(t *testing.T) {
	// Simulate step 1: chunks arriving, no Finished — no flush.
	plan := decideFlushes(
		&genai.LiveServerContent{
			InputTranscription: &genai.Transcription{Text: "yes"},
		},
		true, false,
	)
	if plan.input {
		t.Fatal("step 1 (chunk, no Finished): must not flush yet")
	}

	// Step 2: model begins response. This is the moment the flush
	// MUST request so the operator's "yes" reaches the gate.
	plan = decideFlushes(
		&genai.LiveServerContent{
			ModelTurn: &genai.Content{
				Parts: []*genai.Part{{InlineData: &genai.Blob{Data: []byte{0x00}}}},
			},
		},
		true, false,
	)
	if !plan.input {
		t.Fatal("step 2 (ModelTurn starts): MUST flush buffered input or operator's confirmation is lost")
	}
}

func TestFunctionDeclarationsTranslatesNeutralSpecs(t *testing.T) {
	decls := functionDeclarations([]ports.ToolSpec{
		{
			Name:        "setStatus",
			Description: "set it",
			Parameters: &ports.Schema{
				Type: ports.TypeObject,
				Properties: map[string]*ports.Schema{
					"state": {Type: ports.TypeString, Description: "label"},
				},
				Required: []string{"state"},
			},
		},
		{Name: "noParams"},
	})
	if len(decls) != 2 {
		t.Fatalf("want 2 declarations, got %d", len(decls))
	}
	d := decls[0]
	if d.Name != "setStatus" || d.Description != "set it" {
		t.Errorf("name/description not carried: %+v", d)
	}
	if d.Parameters.Type != genai.TypeObject {
		t.Errorf("object type not mapped: %v", d.Parameters.Type)
	}
	prop := d.Parameters.Properties["state"]
	if prop == nil || prop.Type != genai.TypeString || prop.Description != "label" {
		t.Errorf("property not mapped: %+v", prop)
	}
	if len(d.Parameters.Required) != 1 || d.Parameters.Required[0] != "state" {
		t.Errorf("required not mapped: %v", d.Parameters.Required)
	}
	// A spec with no parameters still gets an empty object schema; the
	// Live API rejects function declarations with nil parameters.
	if p := decls[1].Parameters; p == nil || p.Type != genai.TypeObject {
		t.Errorf("nil parameters should become an empty object schema, got %+v", p)
	}
}
