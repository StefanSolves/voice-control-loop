package dashboard

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHubBroadcastsToAllSubscribers(t *testing.T) {
	h := NewHub()
	sub1, cancel1 := h.Subscribe()
	defer cancel1()
	sub2, cancel2 := h.Subscribe()
	defer cancel2()

	h.Publish(Event{Kind: "event", Message: "hello"})

	for i, ch := range []<-chan Event{sub1, sub2} {
		select {
		case ev := <-ch:
			if ev.Message != "hello" {
				t.Errorf("subscriber %d: want message=hello, got %q", i, ev.Message)
			}
			if ev.TS.IsZero() {
				t.Errorf("subscriber %d: timestamp was not stamped by Publish", i)
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatalf("subscriber %d did not receive event", i)
		}
	}
}

func TestHubCancelRemovesSubscriber(t *testing.T) {
	h := NewHub()
	_, cancel := h.Subscribe()
	if got := h.SubscriberCount(); got != 1 {
		t.Fatalf("after subscribe: want 1, got %d", got)
	}
	cancel()
	if got := h.SubscriberCount(); got != 0 {
		t.Fatalf("after cancel: want 0, got %d", got)
	}
	cancel() // idempotent
}

func TestHubDropsForSlowSubscriberWithoutBlocking(t *testing.T) {
	h := NewHub()
	_, cancel := h.Subscribe()
	defer cancel()

	done := make(chan struct{})
	go func() {
		for i := 0; i < 10000; i++ {
			h.Publish(Event{Kind: "event", Message: "spam"})
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publisher blocked on slow subscriber")
	}
}

type stubTrigger struct {
	count atomic.Int32
	last  atomic.Value // string
}

func (s *stubTrigger) TriggerAnomaly(ctx context.Context, message string) {
	s.count.Add(1)
	s.last.Store(message)
}

func TestHandleAnomalyRejectsGET(t *testing.T) {
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/anomaly")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /anomaly: want 405, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Allow"); got != http.MethodPost {
		t.Errorf("Allow header: want POST, got %q", got)
	}
}

func TestHandleAnomalyPostFiresTrigger(t *testing.T) {
	trig := &stubTrigger{}
	s := &Server{Hub: NewHub(), Trigger: trig}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/anomaly", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST /anomaly: want 204, got %d (%s)", resp.StatusCode, b)
	}
	if got := trig.count.Load(); got != 1 {
		t.Fatalf("trigger invocations: want 1, got %d", got)
	}
	if msg, _ := trig.last.Load().(string); !strings.Contains(msg, "dashboard") {
		t.Errorf("trigger message should mention dashboard, got %q", msg)
	}
}

func TestHandleAnomalyWithoutTriggerReturns503(t *testing.T) {
	s := &Server{Hub: NewHub()}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/anomaly", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d", resp.StatusCode)
	}
}

func TestHandleEventsStreamsAPublishedEvent(t *testing.T) {
	h := NewHub()
	s := &Server{Hub: h, Trigger: &stubTrigger{}}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type: want text/event-stream, got %q", ct)
	}

	// Give the handler time to subscribe before publishing.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if h.SubscriberCount() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.SubscriberCount() == 0 {
		t.Fatal("handler never subscribed to hub")
	}

	publishedAt := time.Now().UTC().Truncate(time.Millisecond)
	h.Publish(Event{Kind: "event", Source: "monitor", Message: "test-line", TS: publishedAt})

	reader := bufio.NewReader(resp.Body)
	var payload string
	readDone := make(chan struct{})
	var readErr error

	var mu sync.Mutex
	go func() {
		defer close(readDone)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				mu.Lock()
				readErr = err
				mu.Unlock()
				return
			}
			if strings.HasPrefix(line, "data: ") {
				mu.Lock()
				payload = strings.TrimSpace(strings.TrimPrefix(line, "data: "))
				mu.Unlock()
				return
			}
		}
	}()

	select {
	case <-readDone:
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for SSE data line")
	}

	mu.Lock()
	defer mu.Unlock()
	if readErr != nil {
		t.Fatalf("read error before payload: %v", readErr)
	}

	var got Event
	if err := json.Unmarshal([]byte(payload), &got); err != nil {
		t.Fatalf("payload is not valid JSON: %v (%q)", err, payload)
	}
	if got.Source != "monitor" || got.Message != "test-line" {
		t.Errorf("round-trip mismatch: %+v", got)
	}
}

func TestServesIndexHTML(t *testing.T) {
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: want 200, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "voice-control-loop") {
		t.Errorf("index body missing project name")
	}
	if !strings.Contains(string(body), "Break stream") {
		t.Errorf("index body missing Break stream button")
	}
}

func TestConfigEndpointReflectsIngestFlag(t *testing.T) {
	cases := []struct {
		name       string
		streamDir  string
		wantIngest bool
	}{
		{"ingest off", "", false},
		{"ingest on", t.TempDir(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, StreamDir: tc.streamDir}
			srv := httptest.NewServer(s.Routes())
			defer srv.Close()

			resp, err := http.Get(srv.URL + "/config")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Errorf("Content-Type: want json, got %q", ct)
			}
			var cfg struct {
				Ingest      bool   `json:"ingest"`
				ManifestURL string `json:"manifest_url"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if cfg.Ingest != tc.wantIngest {
				t.Errorf("ingest: want %v, got %v", tc.wantIngest, cfg.Ingest)
			}
			if tc.wantIngest && cfg.ManifestURL != "/stream/index.m3u8" {
				t.Errorf("manifest_url when ingest on: want /stream/index.m3u8, got %q", cfg.ManifestURL)
			}
			if !tc.wantIngest && cfg.ManifestURL != "" {
				t.Errorf("manifest_url when ingest off: want empty, got %q", cfg.ManifestURL)
			}
		})
	}
}

func TestStreamRouteAbsentWhenIngestDisabled(t *testing.T) {
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}} // no StreamDir
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/stream/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Without the route mounted, the static file server handles /stream/
	// and returns 404 since no such embedded file exists.
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("want 404 for /stream/* when ingest disabled, got %d", resp.StatusCode)
	}
}

func TestHLSHandlerServesManifestWithCorrectMIME(t *testing.T) {
	dir := t.TempDir()
	manifestBody := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"
	if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(manifestBody), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, StreamDir: dir}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/stream/index.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Errorf("Content-Type: want application/vnd.apple.mpegurl, got %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Errorf("Cache-Control for manifest should contain no-cache, got %q", cc)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.HasPrefix(string(body), "#EXTM3U") {
		t.Errorf("manifest body not served; got %q", body)
	}
}

func TestHLSHandlerServesSegmentWithCorrectMIME(t *testing.T) {
	dir := t.TempDir()
	segBody := []byte{0x47, 0x40, 0x00, 0x10} // TS sync byte + header-ish
	if err := os.WriteFile(filepath.Join(dir, "seg_00001.ts"), segBody, 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, StreamDir: dir}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/stream/seg_00001.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "video/mp2t" {
		t.Errorf("Content-Type: want video/mp2t, got %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "max-age") {
		t.Errorf("Cache-Control for segment should carry a max-age, got %q", cc)
	}
}

func TestHLSHandlerRejectsDirectoryTraversal(t *testing.T) {
	dir := t.TempDir()
	// A file one level above the stream dir that MUST NOT be reachable.
	outside := filepath.Join(filepath.Dir(dir), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(outside)

	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, StreamDir: dir}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	// Attempt an escape via %2e%2e (go's http client doesn't normalise raw path).
	resp, err := http.Get(srv.URL + "/stream/..%2fsecret.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(body), "secret") {
		t.Fatalf("escape succeeded; got body %q", body)
	}
}

// ----------------------------------------------------------------------------
// Mic control endpoints
// ----------------------------------------------------------------------------

type stubMic struct {
	opens  atomic.Int32
	closes atomic.Int32
}

func (m *stubMic) Open()  { m.opens.Add(1) }
func (m *stubMic) Close() { m.closes.Add(1) }

func TestMicOpenHandlerFiresGate(t *testing.T) {
	mic := &stubMic{}
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, Mic: mic}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/mic/open", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("want 204, got %d", resp.StatusCode)
	}
	if got := mic.opens.Load(); got != 1 {
		t.Errorf("Mic.Open: want 1 call, got %d", got)
	}
	if got := mic.closes.Load(); got != 0 {
		t.Errorf("Mic.Close must not fire from /mic/open; got %d", got)
	}
}

func TestMicCloseHandlerFiresGate(t *testing.T) {
	mic := &stubMic{}
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, Mic: mic}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/mic/close", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("want 204, got %d", resp.StatusCode)
	}
	if got := mic.closes.Load(); got != 1 {
		t.Errorf("Mic.Close: want 1 call, got %d", got)
	}
}

func TestMicEndpointsRejectGET(t *testing.T) {
	mic := &stubMic{}
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, Mic: mic}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	for _, path := range []string{"/mic/open", "/mic/close"} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: want 405, got %d", path, resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); got != http.MethodPost {
			t.Errorf("GET %s: Allow header should be POST, got %q", path, got)
		}
	}
	if mic.opens.Load() != 0 || mic.closes.Load() != 0 {
		t.Error("GET requests must not drive the mic controller")
	}
}

func TestMicEndpointsWithoutControllerReturn503(t *testing.T) {
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}} // no Mic
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	for _, path := range []string{"/mic/open", "/mic/close"} {
		resp, err := http.Post(srv.URL+path, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("POST %s without controller: want 503, got %d", path, resp.StatusCode)
		}
	}
}

func TestConfigEndpointIncludesPTTFlag(t *testing.T) {
	for _, ptt := range []bool{true, false} {
		s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}, PTTEnabled: ptt}
		srv := httptest.NewServer(s.Routes())
		resp, err := http.Get(srv.URL + "/config")
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		var cfg struct {
			PTT bool `json:"ptt"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&cfg); err != nil {
			resp.Body.Close()
			srv.Close()
			t.Fatal(err)
		}
		resp.Body.Close()
		srv.Close()
		if cfg.PTT != ptt {
			t.Errorf("config.ptt: want %v, got %v", ptt, cfg.PTT)
		}
	}
}

func TestServesStaticAssets(t *testing.T) {
	s := &Server{Hub: NewHub(), Trigger: &stubTrigger{}}
	srv := httptest.NewServer(s.Routes())
	defer srv.Close()

	cases := []struct {
		path     string
		contains string
	}{
		{"/styles.css", "--paper:"},
		{"/app.js", "EventSource"},
	}
	for _, c := range cases {
		resp, err := http.Get(srv.URL + c.path)
		if err != nil {
			t.Fatalf("GET %s: %v", c.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: want 200, got %d", c.path, resp.StatusCode)
			continue
		}
		if !strings.Contains(string(body), c.contains) {
			t.Errorf("GET %s: body missing %q", c.path, c.contains)
		}
	}
}
