// Package portstest holds the single set of in-memory fakes for every
// port in package ports. Tests in any package import these instead of
// writing their own doubles, so each fake is defined exactly once.
//
// All fakes are safe for concurrent use: the core runs several
// goroutines and tests read recorded state from the test goroutine.
package portstest

import (
	"context"
	"sync"
	"time"

	"voice-control-loop/internal/ports"
)

// Compile-time proof that every fake satisfies its port.
var (
	_ ports.ConversationProvider = (*Provider)(nil)
	_ ports.Tool                 = (*Tool)(nil)
	_ ports.EventSource          = (*Source)(nil)
	_ ports.AnomalyTrigger       = (*Source)(nil)
	_ ports.OperatorInput        = (*Input)(nil)
	_ ports.Notifier             = (*Notifier)(nil)
	_ ports.AudioSink            = (*AudioSink)(nil)
	_ ports.PushToTalk           = (*PushToTalk)(nil)
)

// -----------------------------------------------------------------------------
// ConversationProvider
// -----------------------------------------------------------------------------

// Provider is a scripted brain. Tests push control-plane events and
// audio with Emit / EmitAudio and inspect what the core sent back.
type Provider struct {
	events chan ports.ConversationEvent
	audio  chan []byte

	mu          sync.Mutex
	connected   bool
	cfg         ports.ConversationConfig
	texts       []string
	toolResults []ports.ToolResult
	audioIn     [][]byte
	closed      bool
}

// NewProvider returns an unconnected fake provider.
func NewProvider() *Provider {
	return &Provider{
		events: make(chan ports.ConversationEvent, 32),
		audio:  make(chan []byte, 32),
	}
}

func (p *Provider) Name() string { return "fake" }

func (p *Provider) Connect(_ context.Context, cfg ports.ConversationConfig) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connected = true
	p.cfg = cfg
	return nil
}

func (p *Provider) SendAudio(pcm []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.audioIn = append(p.audioIn, pcm)
	return nil
}

func (p *Provider) SendText(text string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.texts = append(p.texts, text)
	return nil
}

func (p *Provider) SendToolResult(res ports.ToolResult) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.toolResults = append(p.toolResults, res)
	return nil
}

func (p *Provider) Events() <-chan ports.ConversationEvent { return p.events }
func (p *Provider) AudioOut() <-chan []byte                { return p.audio }

func (p *Provider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

// Emit pushes a control-plane event as if the brain produced it.
func (p *Provider) Emit(e ports.ConversationEvent) { p.events <- e }

// EmitToolCall is shorthand for Emit with EventToolCall.
func (p *Provider) EmitToolCall(id, name string, args map[string]any) {
	p.Emit(ports.ConversationEvent{Kind: ports.EventToolCall, Call: &ports.ToolCall{ID: id, Name: name, Args: args}})
}

// EmitUserTranscript is shorthand for Emit with EventUserTranscript.
func (p *Provider) EmitUserTranscript(text string) {
	p.Emit(ports.ConversationEvent{Kind: ports.EventUserTranscript, Text: text})
}

// EmitAudio pushes one chunk of assistant speech.
func (p *Provider) EmitAudio(pcm []byte) { p.audio <- pcm }

// Connected reports whether Connect ran, and with what config.
func (p *Provider) Connected() (bool, ports.ConversationConfig) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connected, p.cfg
}

// Texts returns a copy of every SendText payload, in order.
func (p *Provider) Texts() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.texts...)
}

// ToolResults returns a copy of every SendToolResult payload, in order.
func (p *Provider) ToolResults() []ports.ToolResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]ports.ToolResult(nil), p.toolResults...)
}

// AudioIn returns a copy of every SendAudio frame, in order.
func (p *Provider) AudioIn() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.audioIn...)
}

// Closed reports whether Close ran.
func (p *Provider) Closed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// -----------------------------------------------------------------------------
// Tool
// -----------------------------------------------------------------------------

// Tool is a configurable action executor that records its calls.
type Tool struct {
	ToolName     string
	NeedsConfirm bool
	// Err, if set, is returned from Run.
	Err error
	// Result, if set, is returned from Run; otherwise {status: ok}.
	Result map[string]any

	mu       sync.Mutex
	runs     int
	lastArgs map[string]any
}

func (t *Tool) Spec() ports.ToolSpec       { return ports.ToolSpec{Name: t.ToolName} }
func (t *Tool) RequiresConfirmation() bool { return t.NeedsConfirm }

func (t *Tool) Run(args map[string]any) (map[string]any, error) {
	t.mu.Lock()
	t.runs++
	t.lastArgs = args
	t.mu.Unlock()
	if t.Err != nil {
		return nil, t.Err
	}
	if t.Result != nil {
		return t.Result, nil
	}
	return map[string]any{"status": "ok"}, nil
}

// RunCount reports how many times Run was called.
func (t *Tool) RunCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.runs
}

// LastArgs returns the args of the most recent Run.
func (t *Tool) LastArgs() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lastArgs
}

// -----------------------------------------------------------------------------
// EventSource (+ AnomalyTrigger)
// -----------------------------------------------------------------------------

// Source is an EventSource whose events are pushed by the test. It also
// accepts injected anomalies, recording the message and emitting a
// matching anomaly event.
type Source struct {
	events chan ports.HealthEvent

	mu       sync.Mutex
	triggers []string
}

// NewSource returns an empty fake source.
func NewSource() *Source {
	return &Source{events: make(chan ports.HealthEvent, 16)}
}

func (s *Source) Name() string { return "fake-source" }

func (s *Source) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

func (s *Source) Events() <-chan ports.HealthEvent { return s.events }

// Emit pushes a health event.
func (s *Source) Emit(kind ports.HealthKind, message string) {
	s.events <- ports.HealthEvent{Kind: kind, Message: message, When: time.Now()}
}

func (s *Source) TriggerAnomaly(_ context.Context, message string) {
	s.mu.Lock()
	s.triggers = append(s.triggers, message)
	s.mu.Unlock()
	s.Emit(ports.HealthAnomaly, message)
}

// Triggers returns every injected anomaly message, in order.
func (s *Source) Triggers() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.triggers...)
}

// -----------------------------------------------------------------------------
// OperatorInput
// -----------------------------------------------------------------------------

// Input is an OperatorInput whose commands are pushed by the test.
type Input struct {
	ch chan ports.OperatorCommand
}

// NewInput returns an empty fake operator input.
func NewInput() *Input {
	return &Input{ch: make(chan ports.OperatorCommand, 16)}
}

func (i *Input) Name() string                           { return "fake-input" }
func (i *Input) Commands() <-chan ports.OperatorCommand { return i.ch }

// Send pushes a command.
func (i *Input) Send(cmd ports.OperatorCommand) { i.ch <- cmd }

// Say is shorthand for a typed operator utterance.
func (i *Input) Say(text string) {
	i.Send(ports.OperatorCommand{Kind: ports.CommandUtterance, Text: text, Source: "fake"})
}

// -----------------------------------------------------------------------------
// Notifier
// -----------------------------------------------------------------------------

// Notifier records every notification.
type Notifier struct {
	mu    sync.Mutex
	notes []ports.Notification
}

func (n *Notifier) Notify(note ports.Notification) {
	n.mu.Lock()
	n.notes = append(n.notes, note)
	n.mu.Unlock()
}

// All returns a copy of every notification, in order.
func (n *Notifier) All() []ports.Notification {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]ports.Notification(nil), n.notes...)
}

// OfKind returns the notifications of one kind, in order.
func (n *Notifier) OfKind(kind ports.NotificationKind) []ports.Notification {
	var out []ports.Notification
	for _, note := range n.All() {
		if note.Kind == kind {
			out = append(out, note)
		}
	}
	return out
}

// -----------------------------------------------------------------------------
// AudioSink
// -----------------------------------------------------------------------------

// AudioSink records played chunks and flushes.
type AudioSink struct {
	mu      sync.Mutex
	played  [][]byte
	flushes int
}

func (a *AudioSink) PlayAudio(pcm []byte) error {
	a.mu.Lock()
	a.played = append(a.played, pcm)
	a.mu.Unlock()
	return nil
}

func (a *AudioSink) FlushAudio() {
	a.mu.Lock()
	a.flushes++
	a.mu.Unlock()
}

// Played returns a copy of every played chunk.
func (a *AudioSink) Played() [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([][]byte(nil), a.played...)
}

// Flushes reports how many times FlushAudio ran.
func (a *AudioSink) Flushes() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.flushes
}

// -----------------------------------------------------------------------------
// PushToTalk
// -----------------------------------------------------------------------------

// PushToTalk records open / close / toggle calls.
type PushToTalk struct {
	mu                    sync.Mutex
	open                  bool
	opens, closes, toggle int
}

func (p *PushToTalk) Open() {
	p.mu.Lock()
	p.open, p.opens = true, p.opens+1
	p.mu.Unlock()
}

func (p *PushToTalk) Close() {
	p.mu.Lock()
	p.open, p.closes = false, p.closes+1
	p.mu.Unlock()
}

func (p *PushToTalk) Toggle() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.open, p.toggle = !p.open, p.toggle+1
	return p.open
}

// Counts returns how many times Open, Close and Toggle ran.
func (p *PushToTalk) Counts() (opens, closes, toggles int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opens, p.closes, p.toggle
}

// Eventually polls cond every few milliseconds until it is true or the
// timeout elapses, and reports whether it became true. Shared helper
// for tests that wait on the core's goroutines.
func Eventually(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}
