package gemini

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/genai"

	"voice-control-loop/internal/ports"
)

// fakeEnv is the single stand-in for os.Getenv in these tests.
func fakeEnv(vars map[string]string) func(string) string {
	return func(key string) string { return vars[key] }
}

func TestClientConfigPerBackend(t *testing.T) {
	cases := []struct {
		name string
		opts ClientOptions
		want genai.ClientConfig
	}{
		{"zero value is the Gemini API", ClientOptions{}, genai.ClientConfig{Backend: genai.BackendGeminiAPI}},
		{"gemini ignores GCP fields", ClientOptions{Backend: BackendGemini, Project: "p", Location: "l"},
			genai.ClientConfig{Backend: genai.BackendGeminiAPI}},
		{"vertex defaults to global", ClientOptions{Backend: BackendVertex, Project: "atlas-ai-agent-512712"},
			genai.ClientConfig{Backend: genai.BackendVertexAI, Project: "atlas-ai-agent-512712", Location: "global"}},
		{"vertex explicit location", ClientOptions{Backend: BackendVertex, Project: "p", Location: "europe-west2"},
			genai.ClientConfig{Backend: genai.BackendVertexAI, Project: "p", Location: "europe-west2"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.opts.ClientConfig()
			if err != nil {
				t.Fatal(err)
			}
			if got.Backend != tc.want.Backend || got.Project != tc.want.Project || got.Location != tc.want.Location {
				t.Errorf("ClientConfig() = {%v %q %q}, want {%v %q %q}",
					got.Backend, got.Project, got.Location, tc.want.Backend, tc.want.Project, tc.want.Location)
			}
			if got.APIKey != "" || got.Credentials != nil {
				t.Error("config must not carry credentials: the SDK resolves the API key or ADC itself")
			}
		})
	}
}

func TestClientConfigRejectsBadOptions(t *testing.T) {
	if _, err := (ClientOptions{Backend: BackendVertex}).ClientConfig(); err == nil {
		t.Error("vertex without a project must fail")
	}
	if _, err := (ClientOptions{Backend: "bedrock"}).ClientConfig(); err == nil {
		t.Error("an unknown backend must fail")
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		name    string
		opts    ClientOptions
		env     map[string]string
		wantErr string
	}{
		{"gemini with GEMINI_API_KEY", ClientOptions{Backend: BackendGemini}, map[string]string{"GEMINI_API_KEY": "k"}, ""},
		{"gemini with GOOGLE_API_KEY", ClientOptions{}, map[string]string{"GOOGLE_API_KEY": "k"}, ""},
		{"gemini without a key", ClientOptions{Backend: BackendGemini}, nil, "GEMINI_API_KEY is not set"},
		{"vertex needs no API key", ClientOptions{Backend: BackendVertex, Project: "p"}, nil, ""},
		{"vertex without a project", ClientOptions{Backend: BackendVertex}, map[string]string{"GEMINI_API_KEY": "k"}, "-gcp-project"},
		{"unknown backend", ClientOptions{Backend: "bedrock"}, nil, "unknown backend"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.opts.Validate(fakeEnv(tc.env))
			if tc.wantErr == "" {
				if err != nil {
					t.Errorf("Validate() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("Validate() = %v, want mention of %q", err, tc.wantErr)
			}
		})
	}
}

func TestBackendFromEnv(t *testing.T) {
	for val, want := range map[string]Backend{
		"": BackendGemini, "true": BackendVertex, "TRUE": BackendVertex, "1": BackendVertex,
		"false": BackendGemini, "0": BackendGemini,
	} {
		if got := BackendFromEnv(fakeEnv(map[string]string{"GOOGLE_GENAI_USE_VERTEXAI": val})); got != want {
			t.Errorf("GOOGLE_GENAI_USE_VERTEXAI=%q: got %q, want %q", val, got, want)
		}
	}
}

func TestClientOptionsString(t *testing.T) {
	got := ClientOptions{Backend: BackendVertex, Project: "atlas-ai-agent-512712"}.String()
	for _, want := range []string{"vertex", "atlas-ai-agent-512712", "global", "ADC"} {
		if !strings.Contains(got, want) {
			t.Errorf("String() = %q, want it to mention %q", got, want)
		}
	}
}

func TestUnconnectedLiveProviderRejectsSends(t *testing.T) {
	// After a best-effort Vertex connect failure there is no session;
	// sends must fail cleanly rather than panic.
	p := New(Options{})
	for name, err := range map[string]error{
		"SendAudio":      p.SendAudio([]byte{0}),
		"SendText":       p.SendText("hi"),
		"SendToolResult": p.SendToolResult(ports.ToolResult{ID: "c1"}),
	} {
		if !errors.Is(err, errNotConnected) {
			t.Errorf("%s = %v, want errNotConnected", name, err)
		}
	}
}
