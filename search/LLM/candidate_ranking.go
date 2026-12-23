package llm

import (
	"math"
	"strings"
	"time"

	"github.com/Bnei-Baruch/archive-backend/consts"
)

// Ordering of search candidates without a model: the text of a candidate for embedding similarity with the query,
// backend tie-breakers (content type, date, language, Baal HaSulam articles) and cosine similarity. Pure functions
// with no state; used by the public MCP server's gather tool (search/LLM/tools/archive_gather_tool.go) and, inside
// one classifier label, by the site's rapid reasoning search (api/reasoning_search.go).

// On the search gold set (misc/search_gold) ordering by the embedding similarity of the query and this text raised
// nDCG@10 from 0.74 (tie-breakers alone) to 0.81.
const CandidateSemanticTextMaxRunes = 800

// CandidateSemanticText is the text of a candidate compared with the query: title + its first lookup-evidence passage,
// else its search highlights.
func CandidateSemanticText(candidate ReasoningSearchResult) string {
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
	if runes := []rune(text); len(runes) > CandidateSemanticTextMaxRunes {
		text = string(runes[:CandidateSemanticTextMaxRunes])
	}
	return text
}

// CandidateSortScore is the backend tie-breaker of a candidate, higher first. It only orders candidates of equal
// relevance or similarity.
func CandidateSortScore(result ReasoningSearchResult, uiLanguage string) int {
	score := 0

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
	score += CandidateDateBoost(result.Date)

	uiLanguage = strings.ToLower(strings.TrimSpace(uiLanguage))
	if uiLanguage != "" && strings.EqualFold(strings.TrimSpace(result.OriginalLanguage), uiLanguage) {
		score += 3
	}
	if uiLanguage != "" && uiLanguage != consts.LANG_SPANISH && result.CollectionUID == consts.PROGRAM_COLLECTION_EL_MUNDO {
		score -= 3
	}

	return score
}

// CandidateDateBoost prefers recent material.
func CandidateDateBoost(value string) int {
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
