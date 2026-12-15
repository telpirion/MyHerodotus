package ai

import (
	"errors"
	"strings"
	"testing"

	"github.com/telpirion/MyHerodotus/generated"
	"google.golang.org/genai"
)

func TestParseModality(t *testing.T) {
	tests := []struct {
		raw      string
		hasTuned bool
		want     Modality
		wantErr  error
	}{
		{"Gemini", false, ModalityGemini, nil},
		{"gemini", false, ModalityGemini, nil},
		{"Embeddings-Assisted", false, ModalityEmbeddingsAssisted, nil},
		{"agent-assisted", false, ModalityAgentAssisted, nil},
		{"gemini-tuned", true, ModalityGeminiTuned, nil},
		{"gemini-tuned", false, "", ErrTunedUnavailable},
		{"gemma", false, "", ErrGemmaUnavailable},
		{"Gemma", true, "", ErrGemmaUnavailable},
		{"gemma-2", false, "", ErrGemmaUnavailable},
		{"unknown-model", false, "", ErrInvalidModel},
	}
	for _, tc := range tests {
		got, err := ParseModality(tc.raw, tc.hasTuned)
		if !errors.Is(err, tc.wantErr) || got != tc.want {
			t.Errorf("ParseModality(%q, %t) = (%q, %v), want (%q, %v)", tc.raw, tc.hasTuned, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestRenderRAGPrompt(t *testing.T) {
	tmpl, err := loadRAGTemplate("../../prompts")
	if err != nil {
		t.Fatalf("loadRAGTemplate: %v", err)
	}
	got, err := renderRAGPrompt(tmpl, "[Pausanias, 10.5.1]\nThe sanctuary of Apollo at Delphi.", "What is at Delphi?")
	if err != nil {
		t.Fatalf("renderRAGPrompt: %v", err)
	}
	if !strings.Contains(got, "sanctuary of Apollo") || !strings.Contains(got, "What is at Delphi?") {
		t.Errorf("RAG prompt missing passage or query:\n%s", got)
	}
}

func TestBuildHistoryContents(t *testing.T) {
	history := []*generated.ConversationBit{
		{UserQuery: "Hi", BotResponse: "Hello traveler!"},
		{UserQuery: "", BotResponse: "skipped"},
		{UserQuery: "Where next?", BotResponse: "Try Athens."},
	}
	contents := buildHistoryContents(history, "Tell me about the Acropolis.")
	if len(contents) != 5 {
		t.Fatalf("len(contents) = %d, want 5", len(contents))
	}
	if contents[0].Role != genai.RoleUser || contents[1].Role != genai.RoleModel || contents[4].Role != genai.RoleUser {
		t.Errorf("unexpected roles: %s, %s, %s", contents[0].Role, contents[1].Role, contents[4].Role)
	}
	if contents[4].Parts[0].Text != "Tell me about the Acropolis." {
		t.Errorf("unexpected final prompt: %q", contents[4].Parts[0].Text)
	}
}
