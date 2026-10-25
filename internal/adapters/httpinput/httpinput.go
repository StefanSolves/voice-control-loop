// Package httpinput is an OperatorInput driven over HTTP: an operator
// (or a script, a Stream Deck button, a chat bot) POSTs what they want
// to say and it enters the core exactly like a spoken utterance, going
// through the same name + affirmative confirm gate.
//
//	curl -X POST localhost:8081/operator/say -d 'Atlas, do it'
//	curl -X POST localhost:8081/operator/say -H 'Content-Type: application/json' -d '{"text":"Atlas, status?"}'
package httpinput

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"voice-control-loop/internal/ports"
)

// maxBody caps a request; an utterance is a sentence, not a document.
const maxBody = 4 << 10

var (
	_ ports.OperatorInput = (*Handler)(nil)
	_ http.Handler        = (*Handler)(nil)
)

// Handler accepts POSTed utterances. Mount it on any mux.
type Handler struct {
	cmds chan ports.OperatorCommand
}

// New returns a Handler with a small command buffer.
func New() *Handler {
	return &Handler{cmds: make(chan ports.OperatorCommand, 8)}
}

func (h *Handler) Name() string                            { return "http" }
func (h *Handler) Commands() <-chan ports.OperatorCommand { return h.cmds }

// ServeHTTP accepts text/plain (the body is the utterance) or JSON
// ({"text": "..."}). Responds 204 on accept, 400 on an empty utterance,
// 503 if the core is not keeping up.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
		return
	}

	text := string(body)
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "application/json" {
		var req struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		text = req.Text
	}
	text = strings.TrimSpace(text)
	if text == "" {
		http.Error(w, "empty utterance", http.StatusBadRequest)
		return
	}

	select {
	case h.cmds <- ports.OperatorCommand{Kind: ports.CommandUtterance, Text: text, Source: "http"}:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "busy; try again", http.StatusServiceUnavailable)
	}
}
