package api

import (
	"context"
	"errors"
	"testing"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

type stubTextEmbedder struct {
	vectors map[string][]float32
	err     error
	inputs  []string
}

func (s *stubTextEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, string, error) {
	s.inputs = append(s.inputs, inputs...)
	if s.err != nil {
		return nil, "", s.err
	}
	out := make([][]float32, len(inputs))
	for i, input := range inputs {
		out[i] = s.vectors[input]
	}
	return out, "stub", nil
}

func TestRapidSemanticTextPrefersEvidenceOverHighlights(t *testing.T) {
	candidate := llm.ReasoningSearchResult{
		Title:          "Title",
		Highlights:     []llm.ReasoningSearchHighlight{{Field: "content", Text: "highlight"}},
		LookupEvidence: []llm.ReasoningSearchResultEvidence{{Content: " "}, {Content: "passage"}},
	}
	if got := rapidSemanticText(candidate); got != "Title\npassage" {
		t.Fatalf("expected title + first non-empty evidence, got %q", got)
	}
	candidate.LookupEvidence = nil
	if got := rapidSemanticText(candidate); got != "Title\nhighlight" {
		t.Fatalf("expected title + highlights without evidence, got %q", got)
	}
}

func TestScoreRapidClassificationsSemantically(t *testing.T) {
	batch := []llm.ReasoningSearchResult{
		{MDBUID: "near", Title: "near"},
		{MDBUID: "far", Title: "far"},
	}
	embedder := &stubTextEmbedder{vectors: map[string][]float32{
		"query": {1, 0},
		"near":  {0.9, 0.1},
		"far":   {0.1, 0.9},
	}}
	classifications := []llm.ReasoningSearchRapidClassification{
		{MDBUID: "far", Relevance: "relevant"},
		{MDBUID: "near", Relevance: "relevant"},
		{MDBUID: "unknown", Relevance: "relevant"},
	}
	scoreRapidClassificationsSemantically(context.Background(), embedder, "s", "query", batch, classifications)
	if !classifications[0].HasSemanticScore || !classifications[1].HasSemanticScore || classifications[2].HasSemanticScore {
		t.Fatalf("expected scores for the two batch candidates only, got %#v", classifications)
	}
	if classifications[1].SemanticScore <= classifications[0].SemanticScore {
		t.Fatalf("expected near > far, got %#v", classifications)
	}
	if len(embedder.inputs) != 3 || embedder.inputs[0] != "query" {
		t.Fatalf("expected one call with the query first, got %#v", embedder.inputs)
	}

	failing := &stubTextEmbedder{err: errors.New("down")}
	classifications = []llm.ReasoningSearchRapidClassification{{MDBUID: "near", Relevance: "relevant"}}
	scoreRapidClassificationsSemantically(context.Background(), failing, "s", "query", batch, classifications)
	if classifications[0].HasSemanticScore {
		t.Fatalf("expected no score after an embeddings error, got %#v", classifications)
	}

	scoreRapidClassificationsSemantically(context.Background(), nil, "s", "query", batch, classifications)
	if classifications[0].HasSemanticScore {
		t.Fatalf("expected no score without an embedder")
	}
}

func TestSortRapidVisibleResultsUsesSemanticScoreInsideLabel(t *testing.T) {
	classifications := map[string]llm.ReasoningSearchRapidClassification{
		"clip":     {MDBUID: "clip", Relevance: "relevant", SemanticScore: 0.40, HasSemanticScore: true},
		"lesson":   {MDBUID: "lesson", Relevance: "relevant", SemanticScore: 0.70, HasSemanticScore: true},
		"unscored": {MDBUID: "unscored", Relevance: "relevant"},
		"top":      {MDBUID: "top", Relevance: "highly_relevant", SemanticScore: 0.10, HasSemanticScore: true},
	}
	results := []llm.ReasoningSearchResult{
		{MDBUID: "unscored", ContentType: "CLIP"},
		{MDBUID: "clip", ContentType: "CLIP"},
		{MDBUID: "lesson", ContentType: "LESSON_PART"},
		{MDBUID: "top", ContentType: "LESSON_PART"},
	}
	sortRapidVisibleResults(results, classifications, "")
	got := []string{}
	for _, r := range results {
		got = append(got, r.MDBUID)
	}
	want := []string{"top", "lesson", "clip", "unscored"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("expected %v, got %v", want, got)
		}
	}
}
