package api

import (
	"context"
	"math"
	"strings"

	log "github.com/Sirupsen/logrus"

	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// Inside one classifier label, rapid results are ordered by the embedding similarity of the query and the
// candidate (title + its first lookup-evidence passage, else its search highlights) when Runtime.RapidEmbedder
// is configured. On the search gold set (misc/search_gold) this raised nDCG@10 of the rapid ranking from 0.74
// (type/date/language tie-breakers) to 0.81: the classifier puts many direct answers into `relevant` together
// with partial ones, and the tie-breakers do not know which is which.
const rapidSemanticTextMaxRunes = 800

func rapidSemanticText(candidate llm.ReasoningSearchResult) string {
	body := ""
	for _, evidence := range candidate.LookupEvidence {
		if text := strings.TrimSpace(evidence.Content); text != "" {
			body = text
			break
		}
	}
	if body == "" {
		body = strings.Join(llm.GetReasoningSearchHighlightSnippetTexts(candidate.Highlights), " … ")
	}
	text := strings.TrimSpace(strings.TrimSpace(candidate.Title) + "\n" + strings.TrimSpace(body))
	if runes := []rune(text); len(runes) > rapidSemanticTextMaxRunes {
		text = string(runes[:rapidSemanticTextMaxRunes])
	}
	return text
}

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

func cosineSimilarity(a []float32, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
