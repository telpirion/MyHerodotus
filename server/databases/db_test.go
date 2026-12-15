package databases

import (
	"strings"
	"testing"
)

func TestIsSafeDocID(t *testing.T) {
	valid := []string{"abc123", "herodotus-0001", "pausanias_42"}
	for _, id := range valid {
		if !IsSafeDocID(id) {
			t.Errorf("expected %q to be valid", id)
		}
	}
	invalid := []string{"", ".", "..", "a/b", `a\b`, "a\x00b", "__reserved__", strings.Repeat("x", 129)}
	for _, id := range invalid {
		if IsSafeDocID(id) {
			t.Errorf("expected %q to be invalid", id)
		}
	}
}

func TestFormatPassagesForPrompt(t *testing.T) {
	if got := FormatPassagesForPrompt(nil); got != "" {
		t.Fatalf("expected empty string, got %q", got)
	}
	out := FormatPassagesForPrompt([]RetrievedPassage{
		{Source: "Pausanias", Work: "Description of Greece", Citation: "Book 1 (Attica), 1.1", Content: "Sunium stands out."},
		{Source: "Herodotus", Work: "The Histories", Citation: "Book I (Clio), passage 1", Content: "These are the researches."},
	})
	for _, want := range []string{
		"[Pausanias, Description of Greece, Book 1 (Attica), 1.1]",
		"Sunium stands out.",
		"---",
		"[Herodotus, The Histories, Book I (Clio), passage 1]",
		"These are the researches.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
