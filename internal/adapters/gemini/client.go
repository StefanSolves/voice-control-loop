package gemini

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/genai"
)

// Backend selects which Google endpoint and auth the genai client uses.
type Backend string

const (
	// BackendGemini is the Gemini Developer API, authenticated with
	// GEMINI_API_KEY (or GOOGLE_API_KEY).
	BackendGemini Backend = "gemini"
	// BackendVertex is Vertex AI, authenticated with Application
	// Default Credentials and billed to Project.
	BackendVertex Backend = "vertex"
)

// DefaultVertexLocation is used when no location is configured.
const DefaultVertexLocation = "global"

// ClientOptions configures the genai client shared by the Live
// provider and the Text brain. The zero value is the Gemini API.
type ClientOptions struct {
	Backend Backend
	// Project is the GCP project id (vertex only, required).
	Project string
	// Location is the Vertex region. Empty means DefaultVertexLocation.
	Location string
}

// BackendFromEnv honours the SDK's GOOGLE_GENAI_USE_VERTEXAI switch:
// "1" or "true" selects Vertex, anything else the Gemini API.
func BackendFromEnv(getenv func(string) string) Backend {
	switch strings.ToLower(getenv("GOOGLE_GENAI_USE_VERTEXAI")) {
	case "1", "true":
		return BackendVertex
	}
	return BackendGemini
}

// Validate checks that the credentials the backend needs are present,
// so startup can fail with a clear message instead of on first use.
// getenv is os.Getenv outside tests.
func (o ClientOptions) Validate(getenv func(string) string) error {
	switch o.Backend {
	case "", BackendGemini:
		if getenv("GEMINI_API_KEY") == "" && getenv("GOOGLE_API_KEY") == "" {
			return errors.New("GEMINI_API_KEY is not set. Copy .env.example to .env and fill it in, or export it in your shell. " +
				"(Org projects that block API keys: use -backend=vertex with Application Default Credentials.)")
		}
		return nil
	case BackendVertex:
		if o.Project == "" {
			return errors.New("-backend=vertex needs a GCP project id: pass -gcp-project or set GOOGLE_CLOUD_PROJECT")
		}
		return nil
	}
	return fmt.Errorf("unknown backend %q; want 'gemini' or 'vertex'", o.Backend)
}

// ClientConfig builds the genai client config for the backend. It is
// pure (no network, no credential lookup) so it can be tested.
//
// Vertex sets Project and Location explicitly and no API key; the SDK
// then ignores any API key in the environment and authenticates with
// Application Default Credentials. The SDK picks the API version per
// backend (v1beta for the Gemini API, v1beta1 for Vertex).
func (o ClientOptions) ClientConfig() (*genai.ClientConfig, error) {
	switch o.Backend {
	case "", BackendGemini:
		return &genai.ClientConfig{Backend: genai.BackendGeminiAPI}, nil
	case BackendVertex:
		if o.Project == "" {
			return nil, errors.New("vertex backend: project id is required")
		}
		return &genai.ClientConfig{
			Backend:  genai.BackendVertexAI,
			Project:  o.Project,
			Location: o.location(),
		}, nil
	}
	return nil, fmt.Errorf("unknown backend %q; want 'gemini' or 'vertex'", o.Backend)
}

// String describes the active backend for startup logs.
func (o ClientOptions) String() string {
	if o.Backend == BackendVertex {
		return fmt.Sprintf("vertex (project=%s, location=%s, auth=ADC)", o.Project, o.location())
	}
	return "gemini (Gemini API, auth=API key)"
}

func (o ClientOptions) location() string {
	if o.Location == "" {
		return DefaultVertexLocation
	}
	return o.Location
}

// newClient is the single place a genai client is created. Both the
// Live provider and the Text brain go through it.
func newClient(ctx context.Context, opts ClientOptions) (*genai.Client, error) {
	cfg, err := opts.ClientConfig()
	if err != nil {
		return nil, err
	}
	client, err := genai.NewClient(ctx, cfg)
	if err != nil {
		if opts.Backend == BackendVertex {
			return nil, fmt.Errorf("genai client (%s): %w. Run `gcloud auth application-default login` "+
				"and `gcloud auth application-default set-quota-project %s`", opts, err, opts.Project)
		}
		return nil, fmt.Errorf("genai client: %w", err)
	}
	return client, nil
}
