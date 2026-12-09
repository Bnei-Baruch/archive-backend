package api

import (
	"testing"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

func TestRapidClassificationSkippedCandidates(t *testing.T) {
	batch := []llm.ReasoningSearchResult{{MDBUID: "a"}, {MDBUID: " b "}, {MDBUID: "c"}, {MDBUID: ""}}
	returned := []llm.ReasoningSearchRapidClassification{
		{MDBUID: "a", Relevance: "relevant"},
		{MDBUID: "b", Relevance: "Not_Relevant"},
		{MDBUID: "c", Relevance: "unknown"},
		{MDBUID: "x", Relevance: "relevant"},
	}
	skipped := rapidClassificationSkippedCandidates(batch, returned)
	if len(skipped) != 1 || skipped[0].MDBUID != "c" {
		t.Fatalf("unexpected skipped candidates: %#v", skipped)
	}
}
