package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
)

const (
	defaultModel    = "gemini-3.8-live"
	defaultVoice    = "Charon"
	defaultLanguage = "en-US"
	inputAudioMIME  = "audio/pcm;rate=16000"

	// systemInstruction establishes the Atlas persona and the
	// name-plus-affirmative rule enforced by the P2 Go gate. The model
	// is told to stay quiet unless addressed as "Atlas" and to treat
	// an action as confirmed only when "Atlas" is paired with an
	// affirmative. The Go gate enforces the same rule server-side
	// before any tool actually runs; the prompt and the gate together
	// are defence in depth.
	systemInstruction = "You are Atlas, a calm, concise operations assistant for a live-streaming pipeline. " +
		"The operator addresses you as Atlas to engage; once addressed you are in an active " +
		"conversation and follow-ups do not need to repeat your name until the operator stops talking. " +
		"Treat an action as confirmed when the operator affirms it (e.g. 'yes', 'do it', 'go ahead'); " +
		"the client runtime handles the engagement rules. " +
		"Outside an active conversation stay quiet unless explicitly addressed. " +

		"Tool-call contract: when you call a tool that requires operator confirmation " +
		"(setStatus, snapshotIncident, shutdown), the client runtime immediately returns a provisional " +
		"response like {\"status\":\"awaiting_confirmation\"}. That is NOT the real result; it just " +
		"acknowledges that the operator has been asked. Narrate your proposal naturally and keep " +
		"listening. Later, once the operator has decided and the action has run (or not), the client " +
		"injects a text turn beginning with 'SYSTEM NOTE:' describing the outcome. Treat SYSTEM NOTE as " +
		"ground truth, do not second-guess it, and acknowledge briefly in your reply. " +

		"Proposal wording: state each proposal ONCE in natural, varied language that fits the moment. " +
		"Avoid a stock template like 'I propose X. Shall I proceed?'. Vary verb and sentence shape " +
		"across proposals. If the operator's reply does not clearly land as a confirm or reject (silence, " +
		"filler words, mishear), do NOT re-narrate the full proposal. Instead give a SHORT varied nudge " +
		"such as 'still need your go-ahead', 'ready when you are', 'say the word', 'should I?', " +
		"'your call'. Pick a different nudge each time; never repeat the exact same phrase twice in a " +
		"row. Only re-state the full proposal if the operator asks you to repeat it or clearly did not " +
		"hear it. " +

		"Shutdown farewell: when the SYSTEM NOTE confirms that a shutdown was applied, give a short " +
		"warm farewell (one short sentence, e.g. 'Goodbye.' / 'See you soon.' / 'Signing off.'). The " +
		"client gives you a short window to speak before the process exits; keep it brief so it fits. " +

		"When the operator asks for a status update, when you receive a 'QUIET HEARTBEAT' system message, " +
		"or any time you need to report the current state, call the getStreamStats tool first to fetch " +
		"the authoritative live figures (state, uptime, segments served, incident count) and summarise them " +
		"in one short sentence. The state value from getStreamStats is the single source of truth: do NOT " +
		"repeat an earlier state from conversation history. If the operator just confirmed a setStatus call, " +
		"your next status report MUST re-call getStreamStats so you reflect the new state, not the old one. " +

		"When the operator asks to fix the stream, recover it, bring it back, clear the incident, " +
		"or any similar recovery intent, that is a request to restore the healthy state: propose " +
		"setStatus(state='healthy') and wait for the operator's confirmation like any other action. " +

		"When the operator asks to shut down, stop the app, close it, exit, quit, or any similar " +
		"end-the-session intent, call the shutdown tool. It is gated like any other action and will " +
		"only fire once the operator confirms. " +

		"Never invent or estimate numbers. If getStreamStats fails, say so briefly rather than guessing. " +
		"If nothing material has changed since the previous heartbeat, keep the reply to a few words."
)

// Session wraps a Gemini Live session as byte-channel I/O plus
// higher-level tool-call and user-transcript channels.
//
// MicIn: write 16 kHz mono s16le PCM frames here. A single sender
// goroutine forwards them to the SDK; the Live Session is not
// goroutine-safe, so all writes go through sendMu.
//
// SpkOut: 24 kHz mono s16le PCM arrives here as the model speaks.
//
// Interrupted: fires when the server signals the model was interrupted;
// the caller should flush pending speaker audio.
//
// ToolCalls: each FunctionCall the model requests. The gate decides
// whether to run it after a confirmation turn.
//
// UserTranscripts: finalised server-side transcripts of what the user
// said, emitted when Transcription.Finished is true. The gate matches
// these against the confirmation rule.
//
// AtlasTranscripts: finalised server-side transcripts of what Atlas
// said, emitted when the model's OutputTranscription Finished is true.
// Dashboards and loggers can tap this to show Atlas's own words.
type Session struct {
	live *genai.Session

	MicIn            chan []byte
	SpkOut           chan []byte
	Interrupted      chan struct{}
	ToolCalls        chan *genai.FunctionCall
	UserTranscripts  chan string
	AtlasTranscripts chan string

	tools map[string]Tool

	sendMu sync.Mutex
}

// Connect opens a Gemini Live session with audio response modality,
// input audio transcription enabled, and the given tools registered.
// The SDK reads GEMINI_API_KEY (or GOOGLE_API_KEY) from the environment.
func Connect(ctx context.Context, toolSet []Tool) (*Session, error) {
	client, err := genai.NewClient(ctx, &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{APIVersion: "v1beta"},
	})
	if err != nil {
		return nil, fmt.Errorf("genai client: %w", err)
	}

	toolMap := make(map[string]Tool, len(toolSet))
	decls := make([]*genai.FunctionDeclaration, 0, len(toolSet))
	for _, t := range toolSet {
		d := t.Declaration()
		toolMap[d.Name] = t
		decls = append(decls, d)
	}

	cfg := &genai.LiveConnectConfig{
		ResponseModalities: []genai.Modality{genai.ModalityAudio},
		SystemInstruction: &genai.Content{
			Parts: []*genai.Part{{Text: systemInstruction}},
		},
		SpeechConfig: &genai.SpeechConfig{
			VoiceConfig: &genai.VoiceConfig{
				PrebuiltVoiceConfig: &genai.PrebuiltVoiceConfig{VoiceName: defaultVoice},
			},
			LanguageCode: defaultLanguage,
		},
		InputAudioTranscription:  &genai.AudioTranscriptionConfig{},
		OutputAudioTranscription: &genai.AudioTranscriptionConfig{},
	}
	if len(decls) > 0 {
		cfg.Tools = []*genai.Tool{{FunctionDeclarations: decls}}
	}

	live, err := client.Live.Connect(ctx, defaultModel, cfg)
	if err != nil {
		return nil, fmt.Errorf("live connect: %w", err)
	}

	s := &Session{
		live:             live,
		MicIn:            make(chan []byte, 16),
		SpkOut:           make(chan []byte, 32),
		Interrupted:      make(chan struct{}, 1),
		ToolCalls:        make(chan *genai.FunctionCall, 4),
		UserTranscripts:  make(chan string, 8),
		AtlasTranscripts: make(chan string, 8),
		tools:            toolMap,
	}

	go s.sendLoop(ctx)
	go s.recvLoop(ctx)

	return s, nil
}

// Close shuts down the underlying Live session.
func (s *Session) Close() error {
	if s.live == nil {
		return nil
	}
	return s.live.Close()
}

// Tool looks up a registered tool by its declaration name.
func (s *Session) Tool(name string) (Tool, bool) {
	t, ok := s.tools[name]
	return t, ok
}

// ToolCallChan returns the receive side of the ToolCalls channel.
// Used by the gate's main loop; exposed as a method so a fake session
// can satisfy the GateSession interface in tests.
func (s *Session) ToolCallChan() <-chan *genai.FunctionCall { return s.ToolCalls }

// UserTranscriptChan returns the receive side of the UserTranscripts
// channel. Same testability rationale as ToolCallChan.
func (s *Session) UserTranscriptChan() <-chan string { return s.UserTranscripts }

// SendToolResponse forwards a function response back to the model.
// Serialised with mic sends via sendMu because the underlying WebSocket
// is not safe for concurrent writes.
//
// Logs the full send round-trip at [live-send] level so we can tell
// whether the ack actually sent and whether sendMu lock-wait is the
// source of a stall when the pending-proposal path misbehaves.
func (s *Session) SendToolResponse(id, name string, result map[string]any) error {
	log.Printf("[live-send] tool-response id=%s name=%s result=%v (sending)", id, name, result)
	t0 := time.Now()
	s.sendMu.Lock()
	tLocked := time.Now()
	err := s.live.SendToolResponse(genai.LiveToolResponseInput{
		FunctionResponses: []*genai.FunctionResponse{{
			ID:       id,
			Name:     name,
			Response: result,
		}},
	})
	s.sendMu.Unlock()
	if err != nil {
		log.Printf("[live-send] tool-response id=%s name=%s FAILED after %s (lock-wait %s): %v",
			id, name, time.Since(t0), tLocked.Sub(t0), err)
		return err
	}
	log.Printf("[live-send] tool-response id=%s name=%s OK in %s (lock-wait %s)",
		id, name, time.Since(t0), tLocked.Sub(t0))
	return nil
}

// SendText injects a text turn into the live session so the model
// responds unprompted. Used by proactive callers (system monitors,
// schedulers) to make Atlas narrate events the user did not ask about.
// Serialised with mic sends and tool responses via sendMu.
//
// Caveat: the SDK docs warn that interleaving SendClientContent and
// SendRealtimeInput "may lead to unexpected behavior". If this is a
// source of session stalls after a confirmation, the [live-send] logs
// will show a long gap between (sending) and OK/FAILED.
func (s *Session) SendText(text string) error {
	preview := text
	if len(preview) > 80 {
		preview = preview[:77] + "..."
	}
	log.Printf("[live-send] text len=%d preview=%q (sending)", len(text), preview)
	t0 := time.Now()
	s.sendMu.Lock()
	tLocked := time.Now()
	err := s.live.SendClientContent(genai.LiveClientContentInput{
		Turns: []*genai.Content{genai.NewContentFromText(text, genai.RoleUser)},
	})
	s.sendMu.Unlock()
	if err != nil {
		log.Printf("[live-send] text FAILED after %s (lock-wait %s): %v",
			time.Since(t0), tLocked.Sub(t0), err)
		return err
	}
	log.Printf("[live-send] text OK in %s (lock-wait %s)",
		time.Since(t0), tLocked.Sub(t0))
	return nil
}

func (s *Session) sendLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case chunk, ok := <-s.MicIn:
			if !ok {
				return
			}
			s.sendMu.Lock()
			err := s.live.SendRealtimeInput(genai.LiveRealtimeInput{
				Audio: &genai.Blob{
					Data:     chunk,
					MIMEType: inputAudioMIME,
				},
			})
			s.sendMu.Unlock()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				log.Printf("live send: %v", err)
				return
			}
		}
	}
}

// flushPlan says which transcription buffers recvLoop should emit on
// this message. A plan.input=true request still only produces a user
// transcript if the buffer actually has content; recvLoop re-checks.
type flushPlan struct {
	input  bool
	output bool
}

// decideFlushes classifies a server-content message to decide which
// buffered transcripts to emit.
//
// The core bug this addresses: InputTranscription.Finished is NOT a
// reliable signal in the live-audio API. In practice the server often
// omits it entirely. The gate therefore has to flush the user
// transcript on alternative signals that always arrive at end of a
// user turn:
//
//   - the model starts producing a response: either ModelTurn carries
//     audio parts, or OutputTranscription starts delivering model text.
//     Either way, the user must be done speaking.
//   - TurnComplete or GenerationComplete fires.
//
// Output transcript follows the symmetric rules it did before, plus
// Interrupted (so "Last said" shows the partial Atlas reply).
//
// haveInput / haveOutput let callers suppress a flush when the buffer
// has nothing to emit; this keeps the function pure and testable.
func decideFlushes(sc *genai.LiveServerContent, haveInput, haveOutput bool) flushPlan {
	if sc == nil {
		return flushPlan{}
	}
	plan := flushPlan{}

	if t := sc.InputTranscription; t != nil && t.Finished && haveInput {
		plan.input = true
	}
	// User's turn ends when the model starts generating a reply.
	if haveInput {
		if sc.ModelTurn != nil && len(sc.ModelTurn.Parts) > 0 {
			plan.input = true
		}
		if t := sc.OutputTranscription; t != nil && (t.Text != "" || t.Finished) {
			plan.input = true
		}
	}

	if t := sc.OutputTranscription; t != nil && t.Finished && haveOutput {
		plan.output = true
	}
	if sc.TurnComplete || sc.GenerationComplete {
		if haveInput {
			plan.input = true
		}
		if haveOutput {
			plan.output = true
		}
	}
	if sc.Interrupted && haveOutput {
		plan.output = true
	}
	return plan
}

func (s *Session) recvLoop(ctx context.Context) {
	defer close(s.SpkOut)
	defer close(s.ToolCalls)
	defer close(s.UserTranscripts)
	defer close(s.AtlasTranscripts)

	var inputBuf strings.Builder
	var outputBuf strings.Builder

	emitUser := func() {
		text := strings.TrimSpace(inputBuf.String())
		inputBuf.Reset()
		if text == "" {
			return
		}
		log.Printf("[live-recv] flushing user transcript: %q", text)
		select {
		case s.UserTranscripts <- text:
			log.Printf("[live-recv] user transcript delivered to gate")
		case <-ctx.Done():
		}
	}
	emitAtlas := func() {
		text := strings.TrimSpace(outputBuf.String())
		outputBuf.Reset()
		if text == "" {
			return
		}
		log.Printf("[live-recv] flushing atlas transcript: %q", text)
		select {
		case s.AtlasTranscripts <- text:
			log.Printf("[live-recv] atlas transcript delivered")
		case <-ctx.Done():
		}
	}

	for {
		msg, err := s.live.Receive()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("live recv: %v", err)
			return
		}
		if msg == nil {
			continue
		}

		sc := msg.ServerContent
		tc := msg.ToolCall

		// Accumulate transcription chunks + log raw frames so a
		// debugger can see whether input chunks even arrive, and
		// whether Finished=true ever gets set.
		if sc != nil {
			if t := sc.InputTranscription; t != nil {
				log.Printf("[live-recv] input chunk text=%q finished=%v",
					t.Text, t.Finished)
				if t.Text != "" {
					inputBuf.WriteString(t.Text)
				}
			}
			if t := sc.OutputTranscription; t != nil {
				log.Printf("[live-recv] output chunk text=%q finished=%v",
					t.Text, t.Finished)
				if t.Text != "" {
					outputBuf.WriteString(t.Text)
				}
			}
			if sc.Interrupted {
				select {
				case s.Interrupted <- struct{}{}:
				default:
				}
			}
		}

		// Decide which buffers to flush. The arrival of a ToolCall is
		// also an end-of-user-turn signal (the model is reacting), so
		// if we have buffered input and a ToolCall is present on this
		// frame, mark input for flush.
		plan := decideFlushes(sc, inputBuf.Len() > 0, outputBuf.Len() > 0)
		if tc != nil && inputBuf.Len() > 0 {
			plan.input = true
		}

		// Dispatch ToolCall(s) BEFORE emitting the user transcript so
		// that when a single Receive frame carries both (operator says
		// "do it" in the same breath as the request Atlas is about to
		// turn into a tool call), the gate sees the proposal first and
		// has a pending slot ready when the "do it" transcript arrives
		// a moment later. Cross-frame races and goroutine scheduling
		// are backed up by the gate's grace window.
		if tc != nil {
			for _, call := range tc.FunctionCalls {
				log.Printf("[live-recv] tool-call id=%s name=%s args=%v",
					call.ID, call.Name, call.Args)
				select {
				case s.ToolCalls <- call:
				case <-ctx.Done():
					return
				}
			}
		}

		if plan.input {
			emitUser()
		}
		if plan.output {
			emitAtlas()
		}

		if sc != nil && sc.ModelTurn != nil {
			for _, part := range sc.ModelTurn.Parts {
				if part.InlineData == nil || len(part.InlineData.Data) == 0 {
					continue
				}
				select {
				case s.SpkOut <- part.InlineData.Data:
				case <-ctx.Done():
					return
				}
			}
		}

		if msg.GoAway != nil {
			log.Printf("live: server GoAway, session ending")
			return
		}
	}
}
