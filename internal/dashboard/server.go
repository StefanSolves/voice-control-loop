package dashboard

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"
)

//go:embed static
var staticFS embed.FS

// AnomalyTrigger is the subset of monitor.Monitor the dashboard needs
// to drive from its "Break stream" button. Defined here so the
// dashboard package has no monitor dependency.
type AnomalyTrigger interface {
	TriggerAnomaly(ctx context.Context, message string)
}

// MicController is the subset of mic.Gate the dashboard needs to drive
// from the Hold-to-talk button. Defined here so the dashboard package
// has no mic dependency.
type MicController interface {
	Open()
	Close()
}

// Server wires the HTTP routes. Hub and Trigger are required; Addr
// defaults to :8081 if empty. StreamDir is optional: when set, the
// server mounts /stream/ serving HLS files from that directory with
// correct MIME types. Mic is optional: when set, /mic/open and
// /mic/close are mounted for the Hold-to-talk button.
type Server struct {
	Hub       *Hub
	Trigger   AnomalyTrigger
	Mic       MicController
	Addr      string
	StreamDir string
	// PTTEnabled reports to /config whether push-to-talk is required.
	// When false, the browser hides the Hold-to-talk button.
	PTTEnabled bool
}

// Routes returns the fully configured http.Handler. Kept separate from
// Start so tests can mount it with httptest.NewServer.
func (s *Server) Routes() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(fmt.Sprintf("dashboard: embed sub(static): %v", err))
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/events", s.handleEvents)
	mux.HandleFunc("/anomaly", s.handleAnomaly)
	mux.HandleFunc("/config", s.handleConfig)
	mux.HandleFunc("/mic/open", s.handleMicOpen)
	mux.HandleFunc("/mic/close", s.handleMicClose)
	if s.StreamDir != "" {
		mux.Handle("/stream/", s.hlsHandler())
	}
	return mux
}

// Start blocks serving HTTP until ctx is cancelled, then shuts the
// server down with a short grace period.
func (s *Server) Start(ctx context.Context) error {
	addr := s.Addr
	if addr == "" {
		addr = ":8081"
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	sub, cancel := s.Hub.Subscribe()
	defer cancel()

	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev, ok := <-sub:
			if !ok {
				return
			}
			data, err := json.Marshal(ev)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	cfg := map[string]any{
		"ingest":       s.StreamDir != "",
		"manifest_url": "",
		"ptt":          s.PTTEnabled,
	}
	if s.StreamDir != "" {
		cfg["manifest_url"] = "/stream/index.m3u8"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_ = json.NewEncoder(w).Encode(cfg)
}

func (s *Server) handleMicOpen(w http.ResponseWriter, r *http.Request)  { s.micAction(w, r, true) }
func (s *Server) handleMicClose(w http.ResponseWriter, r *http.Request) { s.micAction(w, r, false) }

func (s *Server) micAction(w http.ResponseWriter, r *http.Request, open bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Mic == nil {
		http.Error(w, "mic controller unavailable", http.StatusServiceUnavailable)
		return
	}
	if open {
		s.Mic.Open()
	} else {
		s.Mic.Close()
	}
	w.WriteHeader(http.StatusNoContent)
}

// hlsHandler serves files from StreamDir at /stream/. Content-Type is
// forced for .m3u8 and .ts so browsers and hls.js treat them as HLS,
// regardless of what the system mime table says.
func (s *Server) hlsHandler() http.Handler {
	fileServer := http.FileServer(http.Dir(s.StreamDir))
	stripped := http.StripPrefix("/stream/", fileServer)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, ".m3u8"):
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		case strings.HasSuffix(path, ".ts"):
			w.Header().Set("Content-Type", "video/mp2t")
			w.Header().Set("Cache-Control", "public, max-age=3600, immutable")
		case strings.HasSuffix(path, ".m4s") || strings.HasSuffix(path, ".mp4"):
			w.Header().Set("Content-Type", "video/iso.segment")
			w.Header().Set("Cache-Control", "public, max-age=3600, immutable")
		}
		stripped.ServeHTTP(w, r)
	})
}

func (s *Server) handleAnomaly(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Trigger == nil {
		http.Error(w, "trigger unavailable", http.StatusServiceUnavailable)
		return
	}
	s.Trigger.TriggerAnomaly(r.Context(), "stream segments arrived out of order (via dashboard)")
	w.WriteHeader(http.StatusNoContent)
}
