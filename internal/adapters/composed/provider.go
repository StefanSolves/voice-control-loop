// Package composed adapts a cheap, mostly-local STT + text LLM + TTS
// stack to the ports.ConversationProvider port. Speech-to-text and
// text-to-speech run locally (whisper.cpp, macOS say or Piper); only
// text tokens go to the LLM, which is far cheaper than a native audio
// session.
//
// The conversation is turn-based: push-to-talk delimits each operator
// utterance (BeginUtterance on open, EndUtterance on close). There is
// no barge-in; the brain speaks each reply in full.
package composed

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"voice-control-loop/internal/ports"
)

var _ ports.ConversationProvider = (*Provider)(nil)

// Defaults for Options fields left zero.
const (
	DefaultSettleDelay  = 150 * time.Millisecond
	DefaultMinUtterance = 300 * time.Millisecond
	DefaultToolTimeout  = 15 * time.Second
	// maxToolRounds bounds call -> result -> call chains in one turn.
	maxToolRounds = 5
	// maxUtterance caps buffered operator speech (16 kHz s16le).
	maxUtterance = 60 * time.Second
)

// Audio formats: the port's media plane is 16 kHz in, 24 kHz out, mono
// signed 16-bit little-endian.
const (
	InputSampleRate  = 16000
	OutputSampleRate = 24000
	bytesPerSample   = 2
	// outChunk is 40 ms of 24 kHz speech, the size AudioOut emits.
	outChunk = OutputSampleRate * bytesPerSample * 40 / 1000
)

// Transcriber is the speech-to-text stage. pcm is one complete
// utterance of 16 kHz mono s16le audio.
type Transcriber interface {
	Transcribe(ctx context.Context, pcm []byte) (string, error)
}

// LLM is the text brain. It keeps its own conversation history; each
// call returns the reply text (possibly empty) and any tool calls the
// model wants run before it continues.
type LLM interface {
	Open(ctx context.Context, cfg ports.ConversationConfig) error
	SendText(ctx context.Context, text string) (string, []ports.ToolCall, error)
	SendToolResults(ctx context.Context, results []ports.ToolResult) (string, []ports.ToolCall, error)
}

// Synthesizer is the text-to-speech stage. It returns 24 kHz mono
// s16le PCM.
type Synthesizer interface {
	Synthesize(ctx context.Context, text string) ([]byte, error)
}

// Checker is optionally implemented by a stage to report a missing
// dependency (binary, model file) at connect time. The error should say
// what to install.
type Checker interface {
	Check() error
}

// Options configures the composed provider. Any stage may be nil: the
// provider degrades instead of failing (no STT means only typed and
// injected turns work; no TTS means replies are transcript-only).
type Options struct {
	STT Transcriber
	LLM LLM
	TTS Synthesizer

	// SettleDelay is how long EndUtterance waits for mic frames still in
	// flight before transcribing. Zero means DefaultSettleDelay.
	SettleDelay time.Duration
	// MinUtterance drops shorter utterances as accidental PTT taps.
	// Zero means DefaultMinUtterance; negative disables.
	MinUtterance time.Duration
	// ToolTimeout bounds the wait for the core to answer a tool call.
	// Zero means DefaultToolTimeout.
	ToolTimeout time.Duration
}

// turn is one queued input: either operator speech awaiting STT, or a
// text turn (typed utterance, SYSTEM NOTE, heartbeat, narration).
type turn struct {
	pcm  []byte
	text string
}

// Provider runs every turn on one worker goroutine, so the LLM sees a
// single ordered history. All Send* methods only enqueue and never
// block, because the core calls them from its control loop.
type Provider struct {
	opts Options
	stt  Transcriber
	tts  Synthesizer

	events chan ports.ConversationEvent
	audio  chan []byte
	cancel context.CancelFunc

	mu        sync.Mutex
	utterance []byte
	turns     []turn
	results   []ports.ToolResult
	turnReady chan struct{}
	resReady  chan struct{}
}

// New returns an unconnected provider.
func New(opts Options) *Provider {
	if opts.SettleDelay == 0 {
		opts.SettleDelay = DefaultSettleDelay
	}
	if opts.MinUtterance == 0 {
		opts.MinUtterance = DefaultMinUtterance
	}
	if opts.ToolTimeout == 0 {
		opts.ToolTimeout = DefaultToolTimeout
	}
	return &Provider{
		opts:      opts,
		events:    make(chan ports.ConversationEvent, 16),
		audio:     make(chan []byte, 32),
		turnReady: make(chan struct{}, 1),
		resReady:  make(chan struct{}, 1),
	}
}

func (p *Provider) Name() string { return "composed" }

// Connect checks each stage, opens the LLM session and starts the turn
// worker. Only a missing or failing LLM is fatal; missing STT / TTS
// binaries are logged with install hints and that stage is disabled.
func (p *Provider) Connect(ctx context.Context, cfg ports.ConversationConfig) error {
	if p.opts.LLM == nil {
		return errors.New("composed: no LLM stage configured")
	}
	p.stt = p.opts.STT
	if err := check("speech-to-text", p.stt); err != nil {
		p.stt = nil
	}
	p.tts = p.opts.TTS
	if err := check("text-to-speech", p.tts); err != nil {
		p.tts = nil
	}
	if err := p.opts.LLM.Open(ctx, cfg); err != nil {
		return fmt.Errorf("composed llm: %w", err)
	}
	ctx, p.cancel = context.WithCancel(ctx)
	go p.run(ctx)
	return nil
}

// check reports whether stage is usable, logging why not.
func check(label string, stage any) error {
	if stage == nil {
		log.Printf("[composed] %s disabled: no stage configured", label)
		return errors.New("not configured")
	}
	c, ok := stage.(Checker)
	if !ok {
		return nil
	}
	if err := c.Check(); err != nil {
		log.Printf("[composed] %s disabled: %v", label, err)
		return err
	}
	return nil
}

// Close stops the turn worker. Events and AudioOut close once it exits.
func (p *Provider) Close() error {
	if p.cancel != nil {
		p.cancel()
	}
	return nil
}

func (p *Provider) Events() <-chan ports.ConversationEvent { return p.events }
func (p *Provider) AudioOut() <-chan []byte                { return p.audio }

// SendAudio buffers one 16 kHz mono s16le frame of the current
// utterance. The core only forwards frames while push-to-talk is open.
func (p *Provider) SendAudio(pcm []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.utterance)+len(pcm) > pcmBytes(InputSampleRate, maxUtterance) {
		return nil
	}
	p.utterance = append(p.utterance, pcm...)
	return nil
}

// BeginUtterance discards any stale buffered speech. Call when
// push-to-talk opens.
func (p *Provider) BeginUtterance() {
	p.mu.Lock()
	p.utterance = nil
	p.mu.Unlock()
}

// EndUtterance queues the buffered speech for transcription after a
// short settle delay that lets in-flight mic frames land. Call when
// push-to-talk closes.
func (p *Provider) EndUtterance() {
	time.AfterFunc(p.opts.SettleDelay, func() {
		p.mu.Lock()
		pcm := p.utterance
		p.utterance = nil
		p.mu.Unlock()
		if p.opts.MinUtterance > 0 && len(pcm) < pcmBytes(InputSampleRate, p.opts.MinUtterance) {
			if len(pcm) > 0 {
				log.Printf("[composed] utterance too short (%s); ignored", pcmDuration(InputSampleRate, len(pcm)))
			}
			return
		}
		p.enqueue(turn{pcm: pcm})
	})
}

// SendText queues a text turn the brain should respond to.
func (p *Provider) SendText(text string) error {
	p.enqueue(turn{text: text})
	return nil
}

// SendToolResult hands the answer to a tool call back to the worker,
// which is waiting on it before continuing the LLM turn.
func (p *Provider) SendToolResult(res ports.ToolResult) error {
	p.mu.Lock()
	p.results = append(p.results, res)
	p.mu.Unlock()
	signal(p.resReady)
	return nil
}

func (p *Provider) enqueue(t turn) {
	p.mu.Lock()
	p.turns = append(p.turns, t)
	p.mu.Unlock()
	signal(p.turnReady)
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// nextTurn blocks until a turn is queued or ctx is done.
func (p *Provider) nextTurn(ctx context.Context) (turn, bool) {
	for {
		p.mu.Lock()
		if len(p.turns) > 0 {
			t := p.turns[0]
			p.turns = p.turns[1:]
			p.mu.Unlock()
			return t, true
		}
		p.mu.Unlock()
		select {
		case <-p.turnReady:
		case <-ctx.Done():
			return turn{}, false
		}
	}
}

func (p *Provider) run(ctx context.Context) {
	defer close(p.audio)
	defer close(p.events)
	for {
		t, ok := p.nextTurn(ctx)
		if !ok {
			return
		}
		text := t.text
		if t.pcm != nil {
			text = p.transcribe(ctx, t.pcm)
			if text == "" {
				continue
			}
			if !p.emit(ctx, ports.ConversationEvent{Kind: ports.EventUserTranscript, Text: text}) {
				return
			}
		}
		p.converse(ctx, text)
	}
}

// transcribe runs STT on one utterance. Returns "" when there is
// nothing usable to say.
func (p *Provider) transcribe(ctx context.Context, pcm []byte) string {
	if p.stt == nil {
		log.Printf("[composed] heard %s of speech but speech-to-text is disabled; see the startup log for what to install",
			pcmDuration(InputSampleRate, len(pcm)))
		return ""
	}
	t0 := time.Now()
	text, err := p.stt.Transcribe(ctx, pcm)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[composed] speech-to-text failed: %v", err)
		}
		return ""
	}
	text = strings.TrimSpace(text)
	log.Printf("[composed] stt %s of audio in %s: %q",
		pcmDuration(InputSampleRate, len(pcm)), time.Since(t0).Round(time.Millisecond), text)
	return text
}

// converse runs one LLM turn: send the text, then keep answering tool
// calls until the model replies without any.
func (p *Provider) converse(ctx context.Context, text string) {
	reply, calls, err := p.opts.LLM.SendText(ctx, text)
	for round := 0; ; round++ {
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("[composed] llm: %v", err)
			}
			return
		}
		ids := make([]string, 0, len(calls))
		for i := range calls {
			call := calls[i]
			if call.ID == "" {
				call.ID = fmt.Sprintf("call-%d-%d", time.Now().UnixNano(), i)
			}
			ids = append(ids, call.ID)
			log.Printf("[composed] tool-call id=%s name=%s args=%v", call.ID, call.Name, call.Args)
			if !p.emit(ctx, ports.ConversationEvent{Kind: ports.EventToolCall, Call: &call}) {
				return
			}
		}
		if !p.speak(ctx, reply) {
			return
		}
		if len(calls) == 0 {
			return
		}
		if round+1 >= maxToolRounds {
			log.Printf("[composed] llm still calling tools after %d rounds; ending turn", maxToolRounds)
			return
		}
		results, ok := p.awaitResults(ctx, ids)
		if !ok {
			return
		}
		reply, calls, err = p.opts.LLM.SendToolResults(ctx, results)
	}
}

// awaitResults waits for the core to answer every call in ids, in that
// order. Results for unknown ids (late answers to an abandoned turn)
// are dropped.
func (p *Provider) awaitResults(ctx context.Context, ids []string) ([]ports.ToolResult, bool) {
	got := make(map[string]ports.ToolResult, len(ids))
	timeout := time.NewTimer(p.opts.ToolTimeout)
	defer timeout.Stop()
	for {
		p.mu.Lock()
		for _, r := range p.results {
			got[r.ID] = r
		}
		p.results = nil
		p.mu.Unlock()

		out := make([]ports.ToolResult, 0, len(ids))
		for _, id := range ids {
			r, ok := got[id]
			if !ok {
				break
			}
			out = append(out, r)
		}
		if len(out) == len(ids) {
			return out, true
		}

		select {
		case <-p.resReady:
		case <-timeout.C:
			log.Printf("[composed] no tool result after %s; ending turn", p.opts.ToolTimeout)
			return nil, false
		case <-ctx.Done():
			return nil, false
		}
	}
}

// speak publishes the reply transcript and plays it. Returns false only
// when ctx is done.
func (p *Provider) speak(ctx context.Context, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" {
		return true
	}
	if !p.emit(ctx, ports.ConversationEvent{Kind: ports.EventAssistantTranscript, Text: text}) {
		return false
	}
	if p.tts == nil {
		return true
	}
	pcm, err := p.tts.Synthesize(ctx, text)
	if err != nil {
		if ctx.Err() == nil {
			log.Printf("[composed] text-to-speech failed: %v", err)
		}
		return ctx.Err() == nil
	}
	for len(pcm) > 0 {
		n := min(outChunk, len(pcm))
		select {
		case p.audio <- pcm[:n]:
		case <-ctx.Done():
			return false
		}
		pcm = pcm[n:]
	}
	return true
}

func (p *Provider) emit(ctx context.Context, ev ports.ConversationEvent) bool {
	select {
	case p.events <- ev:
		return true
	case <-ctx.Done():
		return false
	}
}

// pcmBytes is the size of d of mono s16le audio at rate.
func pcmBytes(rate int, d time.Duration) int {
	return int(int64(rate) * int64(d) / int64(time.Second) * bytesPerSample)
}

// pcmDuration is the length of n bytes of mono s16le audio at rate.
func pcmDuration(rate, n int) time.Duration {
	return (time.Duration(n/bytesPerSample) * time.Second / time.Duration(rate)).Round(10 * time.Millisecond)
}
