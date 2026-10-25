package gemini

import (
	"context"
	"fmt"

	"google.golang.org/genai"
)

// newClient is the single place a genai client is created. Both the
// Live provider and the Text brain go through it.
//
// The SDK picks the API version per backend (v1beta for the Gemini
// API), and reads GEMINI_API_KEY (or GOOGLE_API_KEY) from the
// environment.
func newClient(ctx context.Context) (*genai.Client, error) {
	client, err := genai.NewClient(ctx, &genai.ClientConfig{Backend: genai.BackendGeminiAPI})
	if err != nil {
		return nil, fmt.Errorf("genai client: %w", err)
	}
	return client, nil
}
