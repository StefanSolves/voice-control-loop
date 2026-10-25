package gemini

import (
	"context"
	"testing"

	"google.golang.org/genai"
)

func TestParseReplySplitsTextAndToolCalls(t *testing.T) {
	resp := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{
		Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
			{Text: "planning a status check", Thought: true},
			{Text: "Let me check. "},
			{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "getStreamStats", Args: map[string]any{}}},
			{Text: "One moment."},
		}},
	}}}
	text, calls, err := parseReply(resp)
	if err != nil {
		t.Fatal(err)
	}
	if text != "Let me check. One moment." {
		t.Errorf("text = %q; thought parts must never be spoken", text)
	}
	if len(calls) != 1 || calls[0].ID != "c1" || calls[0].Name != "getStreamStats" {
		t.Errorf("calls = %+v", calls)
	}
}

func TestParseReplyErrors(t *testing.T) {
	if _, _, err := parseReply(&genai.GenerateContentResponse{}); err == nil {
		t.Error("no candidates must be an error")
	}
	blocked := &genai.GenerateContentResponse{PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonSafety}}
	if _, _, err := parseReply(blocked); err == nil {
		t.Error("a blocked prompt must be an error")
	}
	empty := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{}}}
	if text, calls, err := parseReply(empty); err != nil || text != "" || calls != nil {
		t.Errorf("a candidate with no content is an empty reply, got %q %v %v", text, calls, err)
	}
}

func TestTextSendBeforeOpenFails(t *testing.T) {
	if _, _, err := NewText(TextOptions{}).SendText(context.Background(), "hi"); err == nil {
		t.Error("SendText before Open must fail")
	}
}

func TestNewTextDefaultsModel(t *testing.T) {
	if got := NewText(TextOptions{}).model; got != DefaultTextModel {
		t.Errorf("model = %q, want %q", got, DefaultTextModel)
	}
}
