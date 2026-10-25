package gemini

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/genai"

	"voice-control-loop/internal/ports"
)

// DefaultTextModel is the text model used by the composed provider.
const DefaultTextModel = "gemini-3.8-flash"

// Text is a turn-based text brain over GenerateContent (not Live): it
// bills text tokens only. It keeps the conversation history in a genai
// chat and satisfies the composed provider's LLM stage.
//
// Not safe for concurrent use; the composed provider's turn worker is
// its only caller.
type Text struct {
	model string
	chat  *genai.Chat

	// synthetic records tool-call IDs minted here because the model
	// left them empty. They are stripped again on the way back so the
	// API only ever sees IDs it issued.
	synthetic map[string]bool
	nextID    int
}

// NewText returns an unopened text brain. An empty model means
// DefaultTextModel. The SDK reads GEMINI_API_KEY (or GOOGLE_API_KEY)
// from the environment.
func NewText(model string) *Text {
	if model == "" {
		model = DefaultTextModel
	}
	return &Text{model: model, synthetic: make(map[string]bool)}
}

// Open creates the chat with cfg's system instruction and tools.
func (t *Text) Open(ctx context.Context, cfg ports.ConversationConfig) error {
	client, err := genai.NewClient(ctx, &genai.ClientConfig{Backend: genai.BackendGeminiAPI})
	if err != nil {
		return fmt.Errorf("genai client: %w", err)
	}
	gcfg := &genai.GenerateContentConfig{}
	if cfg.SystemInstruction != "" {
		gcfg.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{{Text: cfg.SystemInstruction}},
		}
	}
	if decls := functionDeclarations(cfg.Tools); len(decls) > 0 {
		gcfg.Tools = []*genai.Tool{{FunctionDeclarations: decls}}
	}
	chat, err := client.Chats.Create(ctx, t.model, gcfg, nil)
	if err != nil {
		return fmt.Errorf("chat %s: %w", t.model, err)
	}
	t.chat = chat
	return nil
}

// SendText sends one user text turn.
func (t *Text) SendText(ctx context.Context, text string) (string, []ports.ToolCall, error) {
	return t.send(ctx, genai.NewPartFromText(text))
}

// SendToolResults answers the tool calls of the previous reply.
func (t *Text) SendToolResults(ctx context.Context, results []ports.ToolResult) (string, []ports.ToolCall, error) {
	parts := make([]*genai.Part, 0, len(results))
	for _, r := range results {
		id := r.ID
		if t.synthetic[id] {
			delete(t.synthetic, id)
			id = ""
		}
		parts = append(parts, &genai.Part{FunctionResponse: &genai.FunctionResponse{
			ID:       id,
			Name:     r.Name,
			Response: r.Result,
		}})
	}
	return t.send(ctx, parts...)
}

func (t *Text) send(ctx context.Context, parts ...*genai.Part) (string, []ports.ToolCall, error) {
	if t.chat == nil {
		return "", nil, errors.New("gemini text: not opened")
	}
	resp, err := t.chat.Send(ctx, parts...)
	if err != nil {
		return "", nil, err
	}
	text, calls, err := parseReply(resp)
	if err != nil {
		return "", nil, err
	}
	for i := range calls {
		if calls[i].ID == "" {
			t.nextID++
			calls[i].ID = fmt.Sprintf("text-call-%d", t.nextID)
			t.synthetic[calls[i].ID] = true
		}
	}
	return text, calls, nil
}

// parseReply splits the first candidate into spoken text and tool
// calls. Thought parts are never spoken.
func parseReply(resp *genai.GenerateContentResponse) (string, []ports.ToolCall, error) {
	if resp == nil || len(resp.Candidates) == 0 {
		if resp != nil && resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
			return "", nil, fmt.Errorf("prompt blocked: %s", resp.PromptFeedback.BlockReason)
		}
		return "", nil, errors.New("no candidates in response")
	}
	content := resp.Candidates[0].Content
	if content == nil {
		return "", nil, nil
	}
	var text strings.Builder
	var calls []ports.ToolCall
	for _, part := range content.Parts {
		if part == nil {
			continue
		}
		if part.Text != "" && !part.Thought {
			text.WriteString(part.Text)
		}
		if fc := part.FunctionCall; fc != nil {
			calls = append(calls, ports.ToolCall{ID: fc.ID, Name: fc.Name, Args: fc.Args})
		}
	}
	return strings.TrimSpace(text.String()), calls, nil
}
