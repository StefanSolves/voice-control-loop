// Package gemini adapts the Gemini Live bidirectional audio API to the
// ports.ConversationProvider port, and provides Text, a GenerateContent
// text brain used as the composed provider's LLM stage. It is the only
// package in the module that imports google.golang.org/genai.
package gemini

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

	"voice-control-loop/internal/ports"
)

const (
	DefaultModel    = "gemini-3.8-live"
	DefaultVoice    = "Charon"
	DefaultLanguage = "en-US"
	inputAudioMIME  = "audio/pcm;rate=16000"
)

var _ ports.ConversationProvider = (*Provider)(nil)

// Options configures the Gemini Live session. Zero values use the
// package defaults, including the Gemini API backend.
type Options struct {
	Model    string
	Voice    string
	Language string
	Client   ClientOptions
}

// errNotConnected is returned by Send* when there is no Live session,
// e.g. after a best-effort Vertex connect failed.
var errNotConnected = errors.New("gemini live: no session")

// Provider is a native speech-to-speech brain: operator audio goes in,
// assistant audio, transcripts and tool calls come out of one Live
// session.
//
// The Live session is not goroutine-safe, so every write (audio, text,
// tool results) is serialised through sendMu.
type Provider struct {
	opts Options

	live   *genai.Session
	events chan ports.ConversationEvent
	audio  chan []byte

	sendMu sync.Mutex
}

// New returns an unconnected provider.
func New(opts Options) *Provider {
	if opts.Model == "" {
		opts.Model = DefaultModel
	}
	if opts.Voice == "" {
		opts.Voice = DefaultVoice
	}
	if opts.Language == "" {
		opts.Language = DefaultLanguage
	}
	return &Provider{
		opts:   opts,
		events: make(chan ports.ConversationEvent, 16),
		audio:  make(chan []byte, 32),
	}
}

func (p *Provider) Name() string { return "gemini" }

// Connect opens a Gemini Live session with audio response modality,
// input and output transcription enabled, and cfg's tools registered.
func (p *Provider) Connect(ctx context.Context, cfg ports.ConversationConfig) error {
	client, err := newClient(ctx, p.opts.Client)
	if err != nil {
		return err
	}

	liveCfg := &genai.LiveConnectConfig{
		ResponseModalities: []genai.Modality{genai.ModalityAudio},
		SpeechConfig: &genai.SpeechConfig{
			VoiceConfig: &genai.VoiceConfig{
				PrebuiltVoiceConfig: &genai.PrebuiltVoiceConfig{VoiceName: p.opts.Voice},
			},
			LanguageCode: p.opts.Language,
		},
		InputAudioTranscription:  &genai.AudioTranscriptionConfig{},
		OutputAudioTranscription: &genai.AudioTranscriptionConfig{},
	}
	if cfg.SystemInstruction != "" {
		liveCfg.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: cfg.SystemInstruction}},
		}
	}
	if decls := functionDeclarations(cfg.Tools); len(decls) > 0 {
		liveCfg.Tools = []*genai.Tool{{FunctionDeclarations: decls}}
	}

	live, err := client.Live.Connect(ctx, p.opts.Model, liveCfg)
	if err != nil {
		if p.opts.Client.Backend == BackendVertex {
			// Live on Vertex is best-effort: the model may not be
			// offered in this location. Keep the app (dashboard,
			// monitor) running with the conversation ended.
			log.Printf("[gemini] Live model %q unavailable on %s: %v", p.opts.Model, p.opts.Client, err)
			log.Printf("[gemini] Live on Vertex is best-effort. Use -provider=composed (text on Vertex), or try another -gcp-location. Continuing without a conversation.")
			close(p.events)
			close(p.audio)
			return nil
		}
		return fmt.Errorf("live connect: %w", err)
	}
	p.live = live
	go p.recvLoop(ctx)
	return nil
}

// Close shuts down the underlying Live session.
func (p *Provider) Close() error {
	if p.live == nil {
		return nil
	}
	return p.live.Close()
}

func (p *Provider) Events() <-chan ports.ConversationEvent { return p.events }
func (p *Provider) AudioOut() <-chan []byte                { return p.audio }

// SendAudio forwards one 16 kHz mono s16le PCM frame.
func (p *Provider) SendAudio(pcm []byte) error {
	if p.live == nil {
		return errNotConnected
	}
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	return p.live.SendRealtimeInput(genai.LiveRealtimeInput{
		Audio: &genai.Blob{Data: pcm, MIMEType: inputAudioMIME},
	})
}

// SendToolResult forwards a function response back to the model.
//
// Logs the full send round-trip at [live-send] level so we can tell
// whether the ack actually sent and whether sendMu lock-wait is the
// source of a stall when the pending-proposal path misbehaves.
func (p *Provider) SendToolResult(res ports.ToolResult) error {
	if p.live == nil {
		return errNotConnected
	}
	log.Printf("[live-send] tool-response id=%s name=%s result=%v (sending)", res.ID, res.Name, res.Result)
	t0 := time.Now()
	p.sendMu.Lock()
	tLocked := time.Now()
	err := p.live.SendToolResponse(genai.LiveToolResponseInput{
		FunctionResponses: []*genai.FunctionResponse{{
			ID:       res.ID,
			Name:     res.Name,
			Response: res.Result,
		}},
	})
	p.sendMu.Unlock()
	if err != nil {
		log.Printf("[live-send] tool-response id=%s name=%s FAILED after %s (lock-wait %s): %v",
			res.ID, res.Name, time.Since(t0), tLocked.Sub(t0), err)
		return err
	}
	log.Printf("[live-send] tool-response id=%s name=%s OK in %s (lock-wait %s)",
		res.ID, res.Name, time.Since(t0), tLocked.Sub(t0))
	return nil
}

// SendText injects a text turn into the live session so the model
// responds unprompted. Used by proactive callers (health narration,
// heartbeat, gate SYSTEM NOTEs).
//
// Caveat: the SDK docs warn that interleaving SendClientContent and
// SendRealtimeInput "may lead to unexpected behavior". If this is a
// source of session stalls after a confirmation, the [live-send] logs
// will show a long gap between (sending) and OK/FAILED.
func (p *Provider) SendText(text string) error {
	if p.live == nil {
		return errNotConnected
	}
	preview := text
	if len(preview) > 80 {
		preview = preview[:77] + "..."
	}
	log.Printf("[live-send] text len=%d preview=%q (sending)", len(text), preview)
	t0 := time.Now()
	p.sendMu.Lock()
	tLocked := time.Now()
	err := p.live.SendClientContent(genai.LiveClientContentInput{
		Turns: []*genai.Content{genai.NewContentFromText(text, genai.RoleUser)},
	})
	p.sendMu.Unlock()
	if err != nil {
		log.Printf("[live-send] text FAILED after %s (lock-wait %s): %v",
			time.Since(t0), tLocked.Sub(t0), err)
		return err
	}
	log.Printf("[live-send] text OK in %s (lock-wait %s)",
		time.Since(t0), tLocked.Sub(t0))
	return nil
}

// functionDeclarations translates provider-neutral tool specs into
// Gemini function declarations.
func functionDeclarations(specs []ports.ToolSpec) []*genai.FunctionDeclaration {
	decls := make([]*genai.FunctionDeclaration, 0, len(specs))
	for _, s := range specs {
		params := s.Parameters
		if params == nil {
			params = &ports.Schema{Type: ports.TypeObject}
		}
		decls = append(decls, &genai.FunctionDeclaration{
			Name:        s.Name,
			Description: s.Description,
			Parameters:  toSchema(params),
		})
	}
	return decls
}

func toSchema(s *ports.Schema) *genai.Schema {
	if s == nil {
		return nil
	}
	out := &genai.Schema{
		Type:        toType(s.Type),
		Description: s.Description,
		Required:    s.Required,
		Items:       toSchema(s.Items),
	}
	if s.Type == ports.TypeObject {
		out.Properties = make(map[string]*genai.Schema, len(s.Properties))
		for name, prop := range s.Properties {
			out.Properties[name] = toSchema(prop)
		}
	}
	return out
}

func toType(t ports.SchemaType) genai.Type {
	switch t {
	case ports.TypeObject:
		return genai.TypeObject
	case ports.TypeString:
		return genai.TypeString
	case ports.TypeNumber:
		return genai.TypeNumber
	case ports.TypeInteger:
		return genai.TypeInteger
	case ports.TypeBoolean:
		return genai.TypeBoolean
	case ports.TypeArray:
		return genai.TypeArray
	}
	return genai.TypeUnspecified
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

func (p *Provider) recvLoop(ctx context.Context) {
	defer close(p.audio)
	defer close(p.events)

	var inputBuf strings.Builder
	var outputBuf strings.Builder

	send := func(ev ports.ConversationEvent) bool {
		select {
		case p.events <- ev:
			return true
		case <-ctx.Done():
			return false
		}
	}
	emitUser := func() {
		text := strings.TrimSpace(inputBuf.String())
		inputBuf.Reset()
		if text == "" {
			return
		}
		log.Printf("[live-recv] flushing user transcript: %q", text)
		if send(ports.ConversationEvent{Kind: ports.EventUserTranscript, Text: text}) {
			log.Printf("[live-recv] user transcript delivered to core")
		}
	}
	emitAtlas := func() {
		text := strings.TrimSpace(outputBuf.String())
		outputBuf.Reset()
		if text == "" {
			return
		}
		log.Printf("[live-recv] flushing atlas transcript: %q", text)
		if send(ports.ConversationEvent{Kind: ports.EventAssistantTranscript, Text: text}) {
			log.Printf("[live-recv] atlas transcript delivered")
		}
	}

	for {
		msg, err := p.live.Receive()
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
			if sc.Interrupted && !send(ports.ConversationEvent{Kind: ports.EventInterrupted}) {
				return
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
		// has a pending slot ready when the "do it" transcript arrives.
		// Events share one ordered channel, so this order is what the
		// core sees; cross-frame lag is covered by the gate's grace
		// window.
		if tc != nil {
			for _, call := range tc.FunctionCalls {
				log.Printf("[live-recv] tool-call id=%s name=%s args=%v",
					call.ID, call.Name, call.Args)
				if !send(ports.ConversationEvent{
					Kind: ports.EventToolCall,
					Call: &ports.ToolCall{ID: call.ID, Name: call.Name, Args: call.Args},
				}) {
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
				case p.audio <- part.InlineData.Data:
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
