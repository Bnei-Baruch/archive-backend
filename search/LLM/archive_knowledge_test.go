package llm

import (
	"crypto/sha256"
	"fmt"
	"testing"
)

// The reasoning prompts must stay what they were before the shared pieces moved to archive_knowledge.go. When a
// prompt is changed on purpose, check it on the search gold set and update the hash.
func TestReasoningSearchPromptsUnchanged(t *testing.T) {
	for name, c := range map[string]struct {
		text string
		hash string
	}{
		"base":       {GeneralReasoningSearchBaseInstruction, "e7465cb4100c71c6075234f2d1093e43a80450d089b0fefb43381a322e8d5395"},
		"planning":   {ReasoningSearchPlanningInstructionMask, "94e85e9982a4c61148f7b482ce63b17dcc8c56fd73c724e96f6f9fb3ba0e650d"},
		"classifier": {ReasoningSearchRapidClassificationInstructionMask, "ef698f86772ff8a72e9434837bd495b179ff31529a5a7ffbb42226c759e39253"},
	} {
		if got := fmt.Sprintf("%x", sha256.Sum256([]byte(c.text))); got != c.hash {
			t.Errorf("%s prompt changed: sha256 %s", name, got)
		}
	}
}
