package httpinput

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"voice-control-loop/internal/ports"
)

func post(t *testing.T, h http.Handler, contentType, body string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/operator/say", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestPlainTextBecomesUtterance(t *testing.T) {
	h := New()
	if code := post(t, h, "text/plain", "  Atlas, do it \n"); code != http.StatusNoContent {
		t.Fatalf("want 204, got %d", code)
	}
	cmd := <-h.Commands()
	if cmd.Kind != ports.CommandUtterance || cmd.Text != "Atlas, do it" || cmd.Source != "http" {
		t.Errorf("unexpected command: %+v", cmd)
	}
}

func TestJSONBodyBecomesUtterance(t *testing.T) {
	h := New()
	if code := post(t, h, "application/json; charset=utf-8", `{"text":"Atlas, status?"}`); code != http.StatusNoContent {
		t.Fatalf("want 204, got %d", code)
	}
	if cmd := <-h.Commands(); cmd.Text != "Atlas, status?" {
		t.Errorf("want JSON text, got %q", cmd.Text)
	}
}

func TestRejectsBadRequests(t *testing.T) {
	h := New()
	cases := []struct {
		name, method, contentType, body string
		want                            int
	}{
		{"GET", http.MethodGet, "", "", http.StatusMethodNotAllowed},
		{"empty", http.MethodPost, "text/plain", "   ", http.StatusBadRequest},
		{"bad JSON", http.MethodPost, "application/json", "{", http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/operator/say", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("want %d, got %d", tc.want, rec.Code)
			}
		})
	}
	select {
	case cmd := <-h.Commands():
		t.Errorf("rejected requests must not emit commands, got %+v", cmd)
	default:
	}
}

func TestFullQueueReturns503(t *testing.T) {
	h := New()
	for i := 0; i < cap(h.cmds); i++ {
		post(t, h, "text/plain", "x")
	}
	if code := post(t, h, "text/plain", "one too many"); code != http.StatusServiceUnavailable {
		t.Fatalf("want 503 when the core is not draining, got %d", code)
	}
}
