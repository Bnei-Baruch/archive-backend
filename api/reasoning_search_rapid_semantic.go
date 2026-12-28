package api

import (
	"context"
	"strings"

	log "github.com/Sirupsen/logrus"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// Inside one classifier label, rapid results are ordered by the embedding similarity of the query and the
// candidate (llm.CandidateSemanticText) when Runtime.RapidEmbedder is configured; see search/LLM/candidate_ranking.go.
var (
	rapidSemanticText = llm.CandidateSemanticText
	cosineSimilarity  = llm.CosineSimilarity
)

// scoreRapidClassificationsSemantically sets SemanticScore on the batch's classifications. It is best effort:
// on an embeddings error the batch keeps no scores and those results fall back to the backend tie-breakers.
func scoreRapidClassificationsSemantically(ctx context.Context, embedder llm.TextEmbedder, sessionID string, query string,
	batch []llm.ReasoningSearchResult, classifications []llm.ReasoningSearchRapidClassification) {
	if embedder == nil || len(classifications) == 0 || strings.TrimSpace(query) == "" {
		return
	}
	candidates := make(map[string]llm.ReasoningSearchResult, len(batch))
	for _, candidate := range batch {
		candidates[strings.TrimSpace(candidate.MDBUID)] = candidate
	}
	texts := []string{strings.TrimSpace(query)}
	indexes := []int{}
	for i, item := range classifications {
		candidate, ok := candidates[item.MDBUID]
		if !ok {
			continue
		}
		if text := rapidSemanticText(candidate); text != "" {
			texts = append(texts, text)
			indexes = append(indexes, i)
		}
	}
	if len(indexes) == 0 {
		return
	}
	vectors, _, err := embedder.Embed(ctx, texts)
	if err != nil || len(vectors) != len(texts) {
		if ctx.Err() == nil {
			log.Warnf("Rapid Reasoning Search semantic scores failed session=%s candidates=%d: %v", sessionID, len(indexes), err)
		}
		return
	}
	for j, i := range indexes {
		classifications[i].SemanticScore = cosineSimilarity(vectors[0], vectors[j+1])
		classifications[i].HasSemanticScore = true
	}
}
