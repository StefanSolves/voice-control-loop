// Package pacer is the real stream-health EventSource: it subscribes to
// the hls-orchestrator pacer SSE feed.
package pacer

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"voice-control-loop/internal/ports"
)

// Source is a real stream-health monitor that subscribes to the
// hls-orchestrator pacer SSE feed (GET {streamURL}/api/pacer/events)
// and emits the same ports.HealthEvent shape (anomaly / recovered) that
// the simulated source emits. Downstream code (stats, gate, dashboard)
// does not know which source is attached.
//
// Health classification:
//   - PacerEvent.type in {delayed, duplicated, failed} -> anomaly
//   - All other event types + status frames + heartbeat comments -> ignored
//
// Self-heal is a quiet-timer heuristic: after an anomaly, if no new
// anomaly arrives for QuietDuration, the monitor transitions to
// SelfHealed. This mirrors the simulated monitor's auto-recovery
// semantics so downstream behaviour is identical.
type Source struct {
	events chan ports.HealthEvent

	streamURL     string
	quietDuration time.Duration
	retryBackoff  time.Duration
	httpClient    *http.Client

	now func() time.Time

	mu         sync.Mutex
	state      ports.HealthState
	quietTimer *time.Timer
	quietGen   int
}

// NewPacer constructs a monitor pointed at streamURL (e.g.
// "http://localhost:3000"). quietDuration is how long the monitor
// waits with no new anomaly before declaring the pipeline self-healed.
// Zero or negative values default to 2 seconds, matching the simulator.
func New(streamURL string, quietDuration time.Duration) *Source {
	if quietDuration <= 0 {
		quietDuration = 2 * time.Second
	}
	return &Source{
		events:        make(chan ports.HealthEvent, 16),
		streamURL:     strings.TrimRight(streamURL, "/"),
		quietDuration: quietDuration,
		retryBackoff:  2 * time.Second,
		// Timeout zero: SSE is a long-lived stream; the context handles
		// cancellation.
		httpClient: &http.Client{},
		now:        time.Now,
		state:      ports.HealthHealthy,
	}
}

// State returns the current state atomically. Matches the simulated
// Monitor's method so stats and other callers can treat sources
// interchangeably.
func (p *Source) State() ports.HealthState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

// TriggerAnomaly injects a synthetic anomaly through the same state
// machine path a real pacer event would take. In real-source mode the
// "Break stream" button and 'b' key still work as demo conveniences,
// documented in the README. For a real deployment, toggle chaos in the
// hls-orchestrator UI instead.
func (p *Source) TriggerAnomaly(_ context.Context, message string) {
	if message == "" {
		message = "manual anomaly (demo-only trigger in real-source mode)"
	}
	p.handleAnomaly(message)
}

var (
	_ ports.EventSource    = (*Source)(nil)
	_ ports.AnomalyTrigger = (*Source)(nil)
)

func (p *Source) Name() string { return "pacer" }

// Events is the stream of health transitions.
func (p *Source) Events() <-chan ports.HealthEvent { return p.events }

// Run blocks until ctx is cancelled, consuming the pacer SSE feed and
// retrying on connection drops. It always returns nil.
func (p *Source) Run(ctx context.Context) error {
	for {
		if err := p.streamOnce(ctx); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("[pacer-monitor] stream dropped: %v; retrying in %s", err, p.retryBackoff)
		} else if ctx.Err() != nil {
			return nil
		} else {
			log.Printf("[pacer-monitor] stream closed by server; retrying in %s", p.retryBackoff)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(p.retryBackoff):
		}
	}
}

func (p *Source) streamOnce(ctx context.Context) error {
	url := p.streamURL + "/api/pacer/events"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("http %d", resp.StatusCode)
	}
	log.Printf("[pacer-monitor] connected to %s", url)

	return p.consume(ctx, resp.Body)
}

// consume reads SSE frames from body, assembles data lines into
// JSON payloads, and dispatches each payload. Comment lines (:...) and
// non-data lines are ignored.
func (p *Source) consume(ctx context.Context, body io.Reader) error {
	scanner := bufio.NewScanner(body)
	// Status frames can carry a large segments array; raise the token limit.
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)

	var buf strings.Builder
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := scanner.Text()
		if line == "" {
			if buf.Len() > 0 {
				p.handleFrame(buf.String())
				buf.Reset()
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			// SSE comment (e.g. heartbeat); ignore.
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimPrefix(line, "data:")
			data = strings.TrimPrefix(data, " ")
			if buf.Len() > 0 {
				buf.WriteByte('\n')
			}
			buf.WriteString(data)
		}
	}
	// Flush any trailing frame without the terminating blank line.
	if buf.Len() > 0 {
		p.handleFrame(buf.String())
	}
	return scanner.Err()
}

// frameClassification is the result of inspecting a decoded frame.
// Internal to this file; exposed only to tests in the same package.
type frameClassification int

const (
	classIgnore frameClassification = iota
	classAnomaly
)

type pacerFrame struct {
	Type         string `json:"type"`
	SegmentIndex int    `json:"segmentIndex,omitempty"`
	Sequence     int    `json:"sequence,omitempty"`
	Timestamp    int64  `json:"timestamp,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

// classifyFrame inspects a raw SSE data payload and returns whether it
// is a health anomaly, along with a human-readable detail string
// suitable for the Event.Message field. Non-JSON payloads, status
// frames, and healthy-flow events are classified as ignore.
func classifyFrame(payload string) (frameClassification, string) {
	var f pacerFrame
	if err := json.Unmarshal([]byte(payload), &f); err != nil {
		return classIgnore, ""
	}
	switch f.Type {
	case "delayed", "duplicated", "failed":
		msg := f.Type
		if f.Detail != "" {
			msg = f.Type + ": " + f.Detail
		}
		if f.SegmentIndex != 0 || f.Sequence != 0 {
			msg = fmt.Sprintf("%s (segment %d)", msg, f.SegmentIndex)
		}
		return classAnomaly, msg
	default:
		// produced, posting, received, status, unknown -> no transition.
		return classIgnore, ""
	}
}

func (p *Source) handleFrame(payload string) {
	kind, msg := classifyFrame(payload)
	if kind == classAnomaly {
		p.handleAnomaly(msg)
	}
}

func (p *Source) handleAnomaly(message string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != ports.HealthDegraded {
		p.state = ports.HealthDegraded
		p.emit(ports.HealthEvent{Kind: ports.HealthAnomaly, Message: message, When: p.now()})
	}

	p.quietGen++
	gen := p.quietGen
	if p.quietTimer != nil {
		p.quietTimer.Stop()
	}
	p.quietTimer = time.AfterFunc(p.quietDuration, func() { p.quietTimerFired(gen) })
}

func (p *Source) quietTimerFired(gen int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A newer anomaly may have advanced the generation while this
	// timer was waiting on the mutex; if so, this firing is stale.
	if gen != p.quietGen {
		return
	}
	if p.state != ports.HealthDegraded {
		return
	}
	p.state = ports.HealthSelfHealed
	p.emit(ports.HealthEvent{
		Kind:    ports.HealthRecovered,
		Message: "pipeline stable; no new anomalies within quiet window",
		When:    p.now(),
	})
}

func (p *Source) emit(e ports.HealthEvent) {
	select {
	case p.events <- e:
	default:
		log.Printf("[pacer-monitor] events channel full, dropping %s", e.Kind)
	}
}
