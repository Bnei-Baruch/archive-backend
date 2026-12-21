package llm

import (
	"math"
	"strings"
	"time"

	"github.com/Bnei-Baruch/archive-backend/consts"
)

// Ranking of search candidates without a model, shared by the rapid reasoning search (api/reasoning_search.go) and
// the public MCP server's gather tool.

// Inside one classifier label, rapid results are ordered by the embedding similarity of the query and the
// candidate (title + its first lookup-evidence passage, else its search highlights) when Runtime.RapidEmbedder
// is configured. On the search gold set (misc/search_gold) this raised nDCG@10 of the rapid ranking from 0.74
// (type/date/language tie-breakers) to 0.81: the classifier puts many direct answers into `relevant` together
// with partial ones, and the tie-breakers do not know which is which.
const RapidSemanticTextMaxRunes = 800

// RapidSemanticText is the text of a candidate compared with the query: title + its first lookup-evidence passage,
// else its search highlights.
func RapidSemanticText(candidate ReasoningSearchResult) string {
	body := ""
	for _, evidence := range candidate.LookupEvidence {
		if text := strings.TrimSpace(evidence.Content); text != "" {
			body = text
			break
		}
	}
	if body == "" {
		body = strings.Join(GetReasoningSearchHighlightSnippetTexts(candidate.Highlights), " … ")
	}
	text := strings.TrimSpace(strings.TrimSpace(candidate.Title) + "\n" + strings.TrimSpace(body))
	if runes := []rune(text); len(runes) > RapidSemanticTextMaxRunes {
		text = string(runes[:RapidSemanticTextMaxRunes])
	}
	return text
}

// RapidResultSortScore is the backend tie-breaker of a candidate, higher first.
func RapidResultSortScore(result ReasoningSearchResult, uiLanguage string) int {
	score := 0

	// These are only tie-breakers inside the same classifier relevance bucket.
	// We slightly prefer user-friendly video chapters, clips, likutim, recent
	// material, results backed by AI lookup evidence, native-language content,
	// Baal HaSulam articles, and "Connecting to Source" chapters. "The World"
	// chapters are de-prioritized outside Spanish UI because that collection is
	// usually Spanish-oriented.
	switch result.ContentType {
	case consts.CT_VIDEO_PROGRAM_CHAPTER:
		score += 4
	case consts.CT_LIKUTIM:
		score += 2
	case consts.CT_CLIP:
		score += 4
	}
	if len(result.LookupEvidence) > 0 {
		score += 2
	}
	if result.BaalSulamArticle {
		score += 2
	}
	if result.ConnectingSource {
		score += 2
	}
	score += RapidResultDateBoost(result.Date)

	uiLanguage = strings.ToLower(strings.TrimSpace(uiLanguage))
	if uiLanguage != "" && strings.EqualFold(strings.TrimSpace(result.OriginalLanguage), uiLanguage) {
		score += 3
	}
	if uiLanguage != "" && uiLanguage != consts.LANG_SPANISH && result.CollectionUID == consts.PROGRAM_COLLECTION_EL_MUNDO {
		score -= 3
	}

	return score
}

// RapidResultDateBoost prefers recent material.
func RapidResultDateBoost(value string) int {
	date, err := time.Parse("2006-01-02", strings.TrimSpace(value))
	if err != nil {
		return 0
	}
	age := time.Now().Year() - date.Year()
	if age < 0 {
		age = 0
	}
	switch {
	case age <= 3:
		return 3
	case age <= 8:
		return 2
	case age <= 15:
		return 1
	default:
		return 0
	}
}

// CosineSimilarity of two vectors; 0 when they cannot be compared.
func CosineSimilarity(a []float32, b []float32) float64 {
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
