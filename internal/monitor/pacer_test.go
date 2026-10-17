package monitor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"voice-control-loop/internal/ports"
)

// The payloads in these tests are the real shapes emitted by the
// hls-orchestrator pacer. Sources:
//   - events route: web/src/app/api/pacer/events/route.ts
//     emits {type:"status", ...PacerStatus} and raw PacerEvent frames
//   - PacerEvent / PacerStatus types: web/src/lib/types.ts
//   - delayed / duplicated / failed emission sites and their detail
//     strings: web/src/lib/pacer.ts (lines 277, 294, 362-367, 371-377)

func TestClassifyFrame_TableDrivenAgainstPacerShapes(t *testing.T) {
	cases := []struct {
		name     string
		payload  string
		wantKind frameClassification
		wantMsg  string // substring that should appear in the message
	}{
		{
			name:     "delayed is anomaly",
			payload:  `{"type":"delayed","segmentIndex":5,"sequence":5,"timestamp":1728000000000,"detail":"delayed by 2 tick(s)"}`,
			wantKind: classAnomaly,
			wantMsg:  "delayed by 2 tick(s)",
		},
		{
			name:     "duplicated is anomaly",
			payload:  `{"type":"duplicated","segmentIndex":7,"sequence":7,"timestamp":1728000000001,"detail":"duplicate post"}`,
			wantKind: classAnomaly,
			wantMsg:  "duplicate post",
		},
		{
			name:     "failed (http) is anomaly",
			payload:  `{"type":"failed","segmentIndex":9,"sequence":9,"timestamp":1728000000002,"detail":"HTTP 503"}`,
			wantKind: classAnomaly,
			wantMsg:  "HTTP 503",
		},
		{
			name:     "failed (network) is anomaly",
			payload:  `{"type":"failed","segmentIndex":9,"sequence":9,"timestamp":1728000000003,"detail":"Network error"}`,
			wantKind: classAnomaly,
			wantMsg:  "Network error",
		},
		{
			name:     "received is normal flow",
			payload:  `{"type":"received","segmentIndex":5,"sequence":5,"timestamp":1728000000004}`,
			wantKind: classIgnore,
		},
		{
			name:     "produced is normal flow",
			payload:  `{"type":"produced","segmentIndex":5,"sequence":5,"timestamp":1728000000005}`,
			wantKind: classIgnore,
		},
		{
			name:     "posting is normal flow",
			payload:  `{"type":"posting","segmentIndex":5,"sequence":5,"timestamp":1728000000006}`,
			wantKind: classIgnore,
		},
		{
			name: "status snapshot is not an event",
			payload: `{"type":"status","state":"running","speed":1,"chaos":true,` +
				`"currentIndex":5,"totalSegments":20,"uploadId":"abc","streamId":"demo-123",` +
				`"segments":[],"segmentDuration":2}`,
			wantKind: classIgnore,
		},
		{
			name:     "malformed JSON ignored",
			payload:  `not json`,
			wantKind: classIgnore,
		},
		{
			name:     "empty object ignored",
			payload:  `{}`,
			wantKind: classIgnore,
		},
		{
			name:     "unknown type ignored",
			payload:  `{"type":"something-else","segmentIndex":1}`,
			wantKind: classIgnore,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotKind, gotMsg := classifyFrame(tc.payload)
			if gotKind != tc.wantKind {
				t.Fatalf("classification: want %v, got %v (msg=%q)", tc.wantKind, gotKind, gotMsg)
			}
			if tc.wantMsg != "" && !strings.Contains(gotMsg, tc.wantMsg) {
				t.Errorf("message: want to contain %q, got %q", tc.wantMsg, gotMsg)
			}
		})
	}
}

func TestConsumeParsesSSEFramesAndSkipsComments(t *testing.T) {
	body := strings.NewReader(
		"data: {\"type\":\"delayed\",\"segmentIndex\":1,\"sequence\":1,\"timestamp\":1,\"detail\":\"delayed by 2 tick(s)\"}\n" +
			"\n" +
			": heartbeat\n" +
			"\n" +
			"data: {\"type\":\"received\",\"segmentIndex\":1,\"sequence\":1,\"timestamp\":2}\n" +
			"\n" +
			"data: {\"type\":\"duplicated\",\"segmentIndex\":2,\"sequence\":2,\"timestamp\":3,\"detail\":\"duplicate post\"}\n" +
			"\n")

	pm := NewPacer("", 2*time.Second)
	if err := pm.consume(context.Background(), body); err != nil {
		t.Fatalf("consume: %v", err)
	}

	// Expect one Anomaly (first delayed collapses the two anomalies into
	// a single degraded transition until the quiet timer fires).
	select {
	case e := <-pm.events:
		if e.Kind != ports.HealthAnomaly {
			t.Fatalf("first event: want anomaly, got %s", e.Kind)
		}
		if !strings.Contains(e.Message, "delayed") {
			t.Errorf("message: want contain delayed, got %q", e.Message)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected an anomaly event")
	}

	// No further anomaly events while still Degraded; quiet timer has
	// not fired yet (2s window, we're not sleeping).
	select {
	case e := <-pm.events:
		t.Fatalf("unexpected additional event while still degraded: %+v", e)
	case <-time.After(30 * time.Millisecond):
	}

	if got := pm.State(); got != ports.HealthDegraded {
		t.Errorf("state after consume: want degraded, got %s", got)
	}
}

func TestHandleAnomalyEmitsSelfHealAfterQuietWindow(t *testing.T) {
	pm := NewPacer("", 60*time.Millisecond)

	pm.handleAnomaly("test-anomaly")

	select {
	case e := <-pm.events:
		if e.Kind != ports.HealthAnomaly {
			t.Fatalf("first event: want anomaly, got %s", e.Kind)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected an anomaly")
	}
	if pm.State() != ports.HealthDegraded {
		t.Fatalf("state after anomaly: want degraded, got %s", pm.State())
	}

	select {
	case e := <-pm.events:
		if e.Kind != ports.HealthRecovered {
			t.Fatalf("second event: want self-heal, got %s", e.Kind)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected a self-heal after quiet window")
	}
	if pm.State() != ports.HealthSelfHealed {
		t.Fatalf("state after quiet window: want self-healed, got %s", pm.State())
	}
}

func TestHandleAnomalyBurstCollapsesToSingleTransition(t *testing.T) {
	pm := NewPacer("", 50*time.Millisecond)

	// Three anomalies back-to-back. We expect ONE anomaly event (first
	// transition) and ONE self-heal after the quiet window.
	pm.handleAnomaly("first")
	pm.handleAnomaly("second")
	pm.handleAnomaly("third")

	count := 0
	deadline := time.After(300 * time.Millisecond)
	var sawAnomaly, sawSelfHeal bool
loop:
	for {
		select {
		case e := <-pm.events:
			count++
			switch e.Kind {
			case ports.HealthAnomaly:
				sawAnomaly = true
			case ports.HealthRecovered:
				sawSelfHeal = true
			}
			if sawAnomaly && sawSelfHeal {
				break loop
			}
		case <-deadline:
			break loop
		}
	}
	if !sawAnomaly || !sawSelfHeal {
		t.Fatalf("want one anomaly + one self-heal; sawAnomaly=%v sawSelfHeal=%v count=%d",
			sawAnomaly, sawSelfHeal, count)
	}
	if count != 2 {
		t.Errorf("want exactly 2 events (1 anomaly, 1 self-heal), got %d", count)
	}
}

func TestNewAnomalyAfterSelfHealEntersDegradedAgain(t *testing.T) {
	pm := NewPacer("", 40*time.Millisecond)

	pm.handleAnomaly("first")
	drain(t, pm.events, ports.HealthAnomaly)
	drain(t, pm.events, ports.HealthRecovered)

	pm.handleAnomaly("second-cycle")
	drain(t, pm.events, ports.HealthAnomaly)
	if pm.State() != ports.HealthDegraded {
		t.Fatalf("after second anomaly: want degraded, got %s", pm.State())
	}
	drain(t, pm.events, ports.HealthRecovered)
	if pm.State() != ports.HealthSelfHealed {
		t.Fatalf("after second quiet window: want self-healed, got %s", pm.State())
	}
}

func TestTriggerAnomalyIsSyntheticAnomaly(t *testing.T) {
	pm := NewPacer("", 60*time.Millisecond)
	pm.TriggerAnomaly(context.Background(), "")

	select {
	case e := <-pm.events:
		if e.Kind != ports.HealthAnomaly {
			t.Fatalf("want anomaly, got %s", e.Kind)
		}
		if !strings.Contains(e.Message, "manual") {
			t.Errorf("expected a demo-only hint in message, got %q", e.Message)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("TriggerAnomaly did not emit")
	}
}

func TestRunEndToEndViaFakeSSE(t *testing.T) {
	// Simulate the pacer's SSE route: send a status frame, then an
	// anomaly, then wait for the quiet window to pass.
	var opened sync.WaitGroup
	opened.Add(1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pacer/events" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("flusher unavailable")
			return
		}
		opened.Done()

		writeFrame := func(payload string) {
			fmt.Fprintf(w, "data: %s\n\n", payload)
			flusher.Flush()
		}

		// 1. Status frame first (just like the real route).
		writeFrame(`{"type":"status","state":"running","speed":1,"chaos":true,"currentIndex":0,"totalSegments":10,"uploadId":"u","streamId":"s","segments":[],"segmentDuration":2}`)
		// 2. Delayed event (health anomaly).
		writeFrame(`{"type":"delayed","segmentIndex":3,"sequence":3,"timestamp":1,"detail":"delayed by 1 tick(s)"}`)
		// 3. Hold the connection open for the quiet window to elapse.
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()

	pm := NewPacer(srv.URL, 60*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	go pm.Run(ctx)

	opened.Wait()

	var sawAnomaly, sawSelfHeal bool
	for !sawAnomaly || !sawSelfHeal {
		select {
		case e := <-pm.events:
			switch e.Kind {
			case ports.HealthAnomaly:
				sawAnomaly = true
				if !strings.Contains(e.Message, "delayed") {
					t.Errorf("anomaly msg: want contain delayed, got %q", e.Message)
				}
			case ports.HealthRecovered:
				sawSelfHeal = true
			}
		case <-ctx.Done():
			t.Fatalf("timeout waiting for events; sawAnomaly=%v sawSelfHeal=%v", sawAnomaly, sawSelfHeal)
		}
	}
}

func drain(t *testing.T, ch chan ports.HealthEvent, want ports.HealthKind) ports.HealthEvent {
	t.Helper()
	select {
	case e := <-ch:
		if e.Kind != want {
			t.Fatalf("drain: want kind %s, got %s (%+v)", want, e.Kind, e)
		}
		return e
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("drain: timed out waiting for %s", want)
		return ports.HealthEvent{}
	}
}
