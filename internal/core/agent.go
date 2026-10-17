package core

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"voice-control-loop/internal/ports"
)

// Default timings. cmd overrides them from flags where it exposes one.
const (
	DefaultHeartbeatQuiet = 15 * time.Second
	DefaultWakeWindow     = 25 * time.Second
	DefaultGraceWindow    = 3 * time.Second
)

// Prompts are the text turns the core injects into the conversation.
// They are deployment-specific (they may name tools or describe the
// monitored system), so cmd supplies them; the zero value falls back
// to generic wording.
type Prompts struct {
	// Recovery builds the proactive narration injected when a source
	// reports recovery. anomaly is the message of the anomaly that
	// preceded it (empty if none was seen).
	Recovery func(anomaly, recovery string) string
	// Heartbeat is injected on each un-suppressed heartbeat tick.
	Heartbeat string
}

func (p Prompts) recovery(anomaly, recovery string) string {
	if p.Recovery != nil {
		return p.Recovery(anomaly, recovery)
	}
	what := recovery
	if anomaly != "" {
		what = anomaly + "; " + recovery
	}
	return "SYSTEM EVENT: " + what + ". Tell the operator plainly what happened. " +
		"Do NOT claim you fixed it."
}

func (p Prompts) heartbeat() string {
	if p.Heartbeat != "" {
		return p.Heartbeat
	}
	return "QUIET HEARTBEAT. Give the operator a brief status update."
}

// Config is everything the Agent is built from. Only Provider is
// required; every other port is optional.
type Config struct {
	Provider ports.ConversationProvider
	// Tools is the action registry. Nil means no tools.
	Tools *Registry
	// Sources feed health events in.
	Sources []ports.EventSource
	// Inputs feed operator audio, utterances and commands in.
	Inputs []ports.OperatorInput
	// Notifier receives every outbound notification. Nil discards.
	Notifier ports.Notifier
	// Audio plays the brain's speech. Nil discards it.
	Audio ports.AudioSink
	// Store is the authoritative status. Nil creates one at "healthy".
	// Pass one in when tools need to share it.
	Store *StatusStore

	SystemInstruction string
	Prompts           Prompts

	// HeartbeatEvery is the status-update cadence. Zero disables.
	HeartbeatEvery time.Duration
	// HeartbeatQuiet is how idle the conversation must be before a
	// heartbeat may fire. Zero means DefaultHeartbeatQuiet.
	HeartbeatQuiet time.Duration
	// WakeWindow is how long the conversation stays engaged after the
	// operator names the assistant. Zero means DefaultWakeWindow.
	WakeWindow time.Duration
	// GraceWindow lets a confirmation that lands just before its
	// proposal still count. Zero means DefaultGraceWindow; negative
	// disables.
	GraceWindow time.Duration
}

// Agent is the domain control loop. It owns the confirm gate, the
// read-only vs side-effecting tool policy, the status store, the wake
// window, the activity tracker and the heartbeat, and talks to the
// outside world only through ports.
//
// Control plane (tool calls, transcripts, health events, operator
// commands, heartbeat ticks) is serialised through one select loop, so
// the gate sees a single ordered stream. Media plane (operator audio
// in, assistant audio out) is forwarded on dedicated goroutines so a
// slow tool never stalls speech.
type Agent struct {
	cfg      Config
	provider ports.ConversationProvider
	notifier ports.Notifier
	store    *StatusStore
	tracker  *Tracker
	wake     *WakeWindow
	gate     *Gate

	commands    chan ports.OperatorCommand
	health      chan ports.HealthEvent
	lastAnomaly string
}

// New builds an Agent. It panics if cfg.Provider is nil.
func New(cfg Config) *Agent {
	if cfg.Provider == nil {
		panic("core: Config.Provider is required")
	}
	if cfg.Tools == nil {
		cfg.Tools = NewRegistry()
	}
	if cfg.Store == nil {
		cfg.Store = NewStatusStore(ports.HealthHealthy.String())
	}
	if cfg.HeartbeatQuiet == 0 {
		cfg.HeartbeatQuiet = DefaultHeartbeatQuiet
	}
	if cfg.WakeWindow == 0 {
		cfg.WakeWindow = DefaultWakeWindow
	}
	if cfg.GraceWindow == 0 {
		cfg.GraceWindow = DefaultGraceWindow
	}
	if cfg.GraceWindow < 0 {
		cfg.GraceWindow = 0
	}
	notifier := cfg.Notifier
	if notifier == nil {
		notifier = MultiNotifier(nil)
	}

	a := &Agent{
		cfg:      cfg,
		provider: cfg.Provider,
		notifier: notifier,
		store:    cfg.Store,
		tracker:  NewTracker(),
		wake:     NewWakeWindow(cfg.WakeWindow),
		commands: make(chan ports.OperatorCommand, 16),
		health:   make(chan ports.HealthEvent, 16),
	}
	a.gate = &Gate{
		Provider:    cfg.Provider,
		Tools:       cfg.Tools,
		OnEvent:     a.onGateEvent,
		OnUtterance: a.onUtterance,
		Wake:        a.wake,
		Activity:    a.tracker,
		GraceWindow: cfg.GraceWindow,
	}
	return a
}

// Store returns the authoritative status store.
func (a *Agent) Store() *StatusStore { return a.store }

// Run connects the provider and blocks until ctx is done. It returns
// an error only if the provider fails to connect.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.provider.Connect(ctx, ports.ConversationConfig{
		SystemInstruction: a.cfg.SystemInstruction,
		Tools:             a.cfg.Tools.Specs(),
	}); err != nil {
		return fmt.Errorf("connect %s: %w", a.provider.Name(), err)
	}
	defer func() {
		if err := a.provider.Close(); err != nil {
			log.Printf("[core] close %s: %v", a.provider.Name(), err)
		}
	}()

	unsubscribe := a.store.Subscribe(a.onStatus)
	defer unsubscribe()

	for _, src := range a.cfg.Sources {
		go func(src ports.EventSource) {
			if err := src.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("[core] source %s exited: %v", src.Name(), err)
			}
		}(src)
		go forward(ctx, src.Events(), a.health)
	}
	for _, in := range a.cfg.Inputs {
		go a.pumpInput(ctx, in)
	}
	go a.pumpAudioOut(ctx)

	// Initial status so observers show "healthy" immediately. Routing
	// it through the store keeps the publish path uniform.
	a.store.Set(a.store.Get().State, "initial", "steady")
	a.logNote("system", ports.LevelInfo, "voice-control-loop ready")

	var heartbeat <-chan time.Time
	if a.cfg.HeartbeatEvery > 0 {
		t := time.NewTicker(a.cfg.HeartbeatEvery)
		defer t.Stop()
		heartbeat = t.C
	}

	events := a.provider.Events()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-events:
			if !ok {
				log.Printf("[core] %s conversation ended", a.provider.Name())
				a.logNote("system", ports.LevelWarn, a.provider.Name()+" conversation ended")
				events = nil
				continue
			}
			a.handleConversationEvent(ev)
		case e := <-a.health:
			a.handleHealth(e)
		case cmd := <-a.commands:
			a.handleCommand(ctx, cmd)
		case <-heartbeat:
			a.heartbeatTick()
		}
	}
}

// forward copies a channel into the merged control-plane channel.
func forward[T any](ctx context.Context, in <-chan T, out chan<- T) {
	for {
		select {
		case <-ctx.Done():
			return
		case v, ok := <-in:
			if !ok {
				return
			}
			select {
			case out <- v:
			case <-ctx.Done():
				return
			}
		}
	}
}

// pumpInput forwards an operator input. Audio goes straight to the
// provider (media plane); everything else joins the control loop.
func (a *Agent) pumpInput(ctx context.Context, in ports.OperatorInput) {
	cmds := in.Commands()
	audioErrs := 0
	for {
		select {
		case <-ctx.Done():
			return
		case cmd, ok := <-cmds:
			if !ok {
				return
			}
			if cmd.Kind == ports.CommandAudio {
				if err := a.provider.SendAudio(cmd.Audio); err != nil {
					// Log the first failure and then every 500th so a
					// dead session doesn't print 50 lines a second.
					if audioErrs%500 == 0 {
						log.Printf("[core] send audio (%s): %v", in.Name(), err)
					}
					audioErrs++
				} else {
					audioErrs = 0
				}
				continue
			}
			if cmd.Source == "" {
				cmd.Source = in.Name()
			}
			select {
			case a.commands <- cmd:
			case <-ctx.Done():
				return
			}
		}
	}
}

// pumpAudioOut forwards the brain's speech to the audio sink.
func (a *Agent) pumpAudioOut(ctx context.Context) {
	out := a.provider.AudioOut()
	for {
		select {
		case <-ctx.Done():
			return
		case pcm, ok := <-out:
			if !ok {
				return
			}
			if a.cfg.Audio == nil {
				continue
			}
			if err := a.cfg.Audio.PlayAudio(pcm); err != nil {
				log.Printf("[core] play audio: %v", err)
			}
		}
	}
}

func (a *Agent) handleConversationEvent(ev ports.ConversationEvent) {
	switch ev.Kind {
	case ports.EventToolCall:
		if ev.Call != nil {
			a.gate.handleProposal(ev.Call)
		}
	case ports.EventUserTranscript:
		a.gate.handleUtterance(ev.Text)
	case ports.EventAssistantTranscript:
		a.notify(ports.Notification{Kind: ports.NoteAssistantSaid, Text: ev.Text})
		a.tracker.Touch()
		// Atlas speaking counts as an exchange, but only keeps an
		// already-open window open; it never opens one by itself.
		if a.wake.Active() {
			a.wake.Refresh()
		}
	case ports.EventInterrupted:
		if a.cfg.Audio != nil {
			a.cfg.Audio.FlushAudio()
		}
	}
}

func (a *Agent) handleHealth(e ports.HealthEvent) {
	a.notify(ports.Notification{Kind: ports.NoteHealth, Health: &e})
	// Health events count as activity so the heartbeat defers if the
	// assistant is about to narrate the recovery.
	a.tracker.Touch()

	switch e.Kind {
	case ports.HealthAnomaly:
		a.lastAnomaly = e.Message
		a.logNote("monitor", ports.LevelWarn, "anomaly: "+e.Message)
		a.store.Set(ports.HealthDegraded.String(), "monitor", e.Message)
	case ports.HealthRecovered:
		a.logNote("monitor", ports.LevelOK, "self-heal: "+e.Message)
		a.store.Set(ports.HealthSelfHealed.String(), "monitor", e.Message)
		prompt := a.cfg.Prompts.recovery(a.lastAnomaly, e.Message)
		a.lastAnomaly = ""
		if err := a.provider.SendText(prompt); err != nil {
			log.Printf("[watcher] send text: %v", err)
			a.logNote("system", ports.LevelError, "send text: "+err.Error())
		} else {
			a.logNote("system", ports.LevelInfo, "injected self-heal narration prompt")
		}
	}
}

func (a *Agent) handleCommand(ctx context.Context, cmd ports.OperatorCommand) {
	switch cmd.Kind {
	case ports.CommandUtterance:
		// Typed utterances are not heard by the brain, so tell it what
		// the operator said before the gate acts on it. Spoken ones
		// arrive as EventUserTranscript and skip this.
		if err := a.provider.SendText(cmd.Text); err != nil {
			log.Printf("[core] forward typed utterance: %v", err)
		}
		a.gate.handleUtterance(cmd.Text)
	case ports.CommandInjectAnomaly:
		injected := false
		for _, src := range a.cfg.Sources {
			if trig, ok := src.(ports.AnomalyTrigger); ok {
				trig.TriggerAnomaly(ctx, cmd.Text)
				injected = true
			}
		}
		if !injected {
			a.logNote("system", ports.LevelWarn, "no event source accepts injected anomalies")
		}
	}
}

func (a *Agent) heartbeatTick() {
	if a.tracker.ShouldSuppressHeartbeat(a.cfg.HeartbeatQuiet) {
		reason := fmt.Sprintf("idle=%s", a.tracker.IdleFor().Round(time.Second))
		if a.tracker.ProposalPending() {
			reason = "proposal pending"
		}
		log.Printf("[heartbeat] deferred (%s)", reason)
		a.logNote("system", ports.LevelInfo, "heartbeat deferred: "+reason)
		return
	}
	if err := a.provider.SendText(a.cfg.Prompts.heartbeat()); err != nil {
		log.Printf("[heartbeat] send text: %v", err)
		a.logNote("system", ports.LevelError, "heartbeat send failed: "+err.Error())
		return
	}
	a.tracker.Touch()
	log.Printf("[heartbeat] injected status-update prompt")
	a.logNote("system", ports.LevelInfo, "heartbeat: requested status update")
}

// onStatus mirrors every store change to observers.
func (a *Agent) onStatus(snap StatusSnapshot) {
	a.notify(ports.Notification{Kind: ports.NoteStatus, State: snap.State, Message: statusDetail(snap)})
	if snap.Source == "operator" {
		a.logNote("state", ports.LevelInfo, fmt.Sprintf("operator override: state=%q", snap.State))
	}
}

func (a *Agent) onUtterance(text string) {
	a.logNote("user", ports.LevelInfo, "you said: "+text)
}

func (a *Agent) onGateEvent(e GateEvent) {
	for _, n := range gateNotifications(e) {
		a.notify(n)
	}
}

func (a *Agent) logNote(source, level, message string) {
	a.notify(ports.Notification{Kind: ports.NoteLog, Source: source, Level: level, Message: message})
}

func (a *Agent) notify(n ports.Notification) {
	if n.When.IsZero() {
		n.When = time.Now()
	}
	a.notifier.Notify(n)
}

// statusDetail picks the subtitle text for a status notification based
// on the snapshot's source.
func statusDetail(snap StatusSnapshot) string {
	switch snap.Source {
	case "operator":
		return "set by operator"
	case "initial":
		if snap.Detail != "" {
			return snap.Detail
		}
		return "steady"
	}
	return snap.Detail
}
