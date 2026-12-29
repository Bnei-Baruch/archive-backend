package tools

import (
	"context"
	"database/sql"
	_ "embed" // for the instruction
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lib/pq"
	"golang.org/x/text/unicode/norm"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
	"github.com/Bnei-Baruch/archive-backend/utils"
)

const (
	archionSearchToolName      = "archion_search"
	archionSearchMaxSearches   = 4
	archionSearchPassages      = 20
	archionSearchMaxQuoteRunes = 600
	archionSearchMinQuoteWords = 4 // fewer common words in a row may be a coincidence

	// Version of archion_search_instruction.md. The service logs it to tell which instruction a query came from.
	archionSearchMethodVersion = "1.3.2-web.4"
)

// The instruction is written and tested by the Archion team against their query set. Take changes from them and
// update archionSearchMethodVersion together with the text.
//
//go:embed archion_search_instruction.md
var archionSearchInstruction string

// The index is older than MDB, so a record in it may have been closed or removed since. A passage is public when
// its record is, and when the record still has a public Word file in the language of the passage: other text files are
// drawings and the like. The text of a source belongs to the content unit with the UID of the source.
const archionPublicTextsQuery = `
SELECT cu.uid, f.language
FROM content_units cu
INNER JOIN files f ON f.content_unit_id = cu.id
WHERE cu.secure = 0
  AND cu.published IS TRUE
  AND f.secure = 0
  AND f.published IS TRUE
  AND f.removed_at IS NULL
  AND f.name LIKE '%.doc%'
  AND f.name NOT LIKE '%tzitutim.do%'
  AND f.name NOT LIKE '%quotation.do%'
  AND f.language IS NOT NULL
  AND cu.uid = ANY($1)
UNION
SELECT p.blog_id || '-' || p.wp_id, ''
FROM blog_posts p
INNER JOIN unnest($2::bigint[], $3::bigint[]) AS found(blog_id, wp_id) ON p.blog_id = found.blog_id AND p.wp_id = found.wp_id
WHERE p.filtered IS FALSE`

// archionText is a text of a record in one language. Language is empty for blog posts: a post has only one.
type archionText struct {
	mdbUID   string
	language string
}

type archionPublicTextsLoader func(ctx context.Context, passages []integration.ArchionPassage) (map[archionText]bool, error)

// ArchionSearchTool serves one question of one visitor. Unlike the app-scoped tools it has state: how many searches
// were made and which passages the model has seen.
type ArchionSearchTool struct {
	service     integration.ArchionService
	publicTexts archionPublicTextsLoader
	question    string // words of the visitor, see archionWords

	mu       sync.Mutex // calls from one model response run in parallel
	searches int
	running  int
	passages map[string][]integration.ArchionPassage // by mdb_uid
}

type archionSearchToolArgs struct {
	DenseQuery string   `json:"dense_query"`
	ExactTerms []string `json:"exact_terms"`
	Language   string   `json:"language"`
	ResultType string   `json:"result_type"`
	DateFrom   string   `json:"date_from"`
	DateTo     string   `json:"date_to"`
}

type archionSearchToolResult struct {
	Results []integration.ArchionPassage `json:"results"`
	Message string                       `json:"message,omitempty"`
}

func NewArchionSearchTool(service integration.ArchionService, db *sql.DB, question string) *ArchionSearchTool {
	return &ArchionSearchTool{
		service:     service,
		publicTexts: newArchionPublicTextsLoader(db),
		question:    archionWords(question),
		passages:    map[string][]integration.ArchionPassage{},
	}
}

func (t *ArchionSearchTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        archionSearchToolName,
		Description: "Find passages of the archive that are close in meaning to a text.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"dense_query": map[string]interface{}{
					"type":        "string",
					"description": "One to three sentences in living language, written in the language given in language.",
				},
				"exact_terms": map[string]interface{}{
					"type":        "array",
					"items":       map[string]interface{}{"type": "string"},
					"description": "One to three rare single words that the passage itself probably contains.",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"enum":        []string{"he", "ru", "en", "es", "de", "ua", "tr", "fr", "it", "pt", "bg", "cs", "ka", "lv", "pl", "lt"},
					"description": "Language of the passages to look for.",
				},
				"result_type": map[string]interface{}{
					"type":        "string",
					"enum":        []string{consts.ES_RESULT_TYPE_UNITS, consts.ES_RESULT_TYPE_SOURCES, consts.ES_RESULT_TYPE_BLOG_POSTS},
					"description": "Default is units.",
				},
				"date_from": map[string]interface{}{"type": "string", "description": "YYYY-MM-DD"},
				"date_to":   map[string]interface{}{"type": "string", "description": "YYYY-MM-DD"},
			},
			"required":             []string{"dense_query", "language"},
			"additionalProperties": false,
		},
	}
}

// UsageExplanation is the whole system message: the tool is used alone, not next to the other archive tools.
func (t *ArchionSearchTool) UsageExplanation() string {
	return strings.Replace(archionSearchInstruction, "{{DATE}}", time.Now().Format("2006-01-02"), 1)
}

func (t *ArchionSearchTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	args := archionSearchToolArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archionSearchToolName, fmt.Sprintf("arguments must be valid JSON: %v", err), "Call archion_search with a JSON object that matches its schema.")
	}
	if strings.TrimSpace(args.DenseQuery) == "" {
		return "", llm.NewRecoverableToolError(archionSearchToolName, "dense_query is empty", "Write dense_query and search again.")
	}
	if !t.startSearch() {
		return marshalArchionSearchResult(nil, "No searches left. Answer with the passages you already have.")
	}

	found, err := t.service.Search(ctx, integration.ArchionSearchRequest{
		DenseQuery:    args.DenseQuery,
		ExactTerms:    t.allowedTerms(args.ExactTerms),
		Language:      args.Language,
		ResultType:    args.ResultType,
		DateFrom:      args.DateFrom,
		DateTo:        args.DateTo,
		Limit:         archionSearchPassages,
		MethodVersion: archionSearchMethodVersion,
	})
	if err == nil {
		found, err = t.publicPassages(ctx, found)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.running--
	if err != nil {
		return t.searchFailed(ctx, err)
	}
	for _, passage := range found {
		t.passages[passage.MDBUID] = append(t.passages[passage.MDBUID], passage)
	}
	return marshalArchionSearchResult(found, "")
}

func (t *ArchionSearchTool) startSearch() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.searches >= archionSearchMaxSearches {
		return false
	}
	t.searches++
	t.running++
	return true
}

// searchFailed is called with mu locked. After an outage the run goes on when there is something to answer with, or when
// another search may still find it. When the limit of the key is reached, the run always stops: the next searches would be
// refused too, and the visitor has to know when to come back.
func (t *ArchionSearchTool) searchFailed(ctx context.Context, err error) (string, error) {
	var failure *integration.ArchionError
	if errors.As(err, &failure) {
		switch failure.StatusCode {
		case http.StatusBadRequest:
			t.searches-- // nothing was searched
			return "", llm.NewRecoverableToolError(archionSearchToolName, failure.Message, "Correct the arguments and search again.")
		case http.StatusTooManyRequests:
			return "", err
		}
	}
	if ctx.Err() != nil || len(t.passages) == 0 && t.running == 0 {
		return "", err
	}
	log.Printf("archion_search failed, the model continues with what it has found: %v", err)
	return marshalArchionSearchResult(nil, "The search is not available now. Answer with the passages you already have.")
}

// allowedTerms drops phrases that the visitor did not write. A passage with the phrase jumps to the top whatever it
// is about, so one invented phrase replaces the whole search. The instruction forbids them, but models still add them.
func (t *ArchionSearchTool) allowedTerms(terms []string) []string {
	allowed := []string{}
	for _, term := range terms {
		if len(strings.Fields(term)) == 1 || strings.Contains(" "+t.question+" ", " "+archionWords(term)+" ") {
			allowed = append(allowed, term)
		}
	}
	return allowed
}

func (t *ArchionSearchTool) publicPassages(ctx context.Context, found []integration.ArchionPassage) ([]integration.ArchionPassage, error) {
	if len(found) == 0 {
		return nil, nil
	}
	texts, err := t.publicTexts(ctx, found)
	if err != nil {
		return nil, fmt.Errorf("archion_search: failed to check access: %w", err)
	}
	public := []integration.ArchionPassage{}
	for _, passage := range found {
		text := archionText{mdbUID: passage.MDBUID, language: passage.Language}
		if passage.ResultType == consts.ES_RESULT_TYPE_BLOG_POSTS {
			text.language = ""
		}
		if texts[text] {
			public = append(public, passage)
		}
	}
	return public, nil
}

// Quote returns the words of the archive for a quote chosen by the model, and the passage they are from. Models
// change punctuation, and sometimes lose a sentence or correct a word. So the quote is looked for by its words. When
// it is not there as a whole, the result is the passage itself, from the place where the quote starts, or from its
// beginning. It returns false when the model never saw a passage of this record.
func (t *ArchionSearchTool) Quote(mdbUID string, quote string) (integration.ArchionPassage, string, bool) {
	t.mu.Lock()
	passages := t.passages[mdbUID]
	t.mu.Unlock()
	if len(passages) == 0 {
		return integration.ArchionPassage{}, "", false
	}
	words := make([][]archionTextWord, len(passages))
	for i, passage := range passages {
		words[i] = archionTextWords(archionPlainText(passage.Text))
	}
	quoted := archionTextWords(archionPlainText(quote))
	for skipped := range quoted { // the first words are skipped when the model has changed them
		best, start, length := 0, 0, 0
		for i := range passages {
			if at, common := longestMatch(words[i], quoted[skipped:]); common > length {
				best, start, length = i, at, common
			}
		}
		text := archionPlainText(passages[best].Text)
		if length == len(quoted) {
			return passages[best], text[words[best][start].start:words[best][start+length-1].end], true
		}
		if length >= archionSearchMinQuoteWords {
			start = utils.MaxInt(start-skipped, 0)
			return passages[best], cutAtSentenceEnd(text[words[best][start].start:], archionSearchMaxQuoteRunes), true
		}
	}
	return passages[0], cutAtSentenceEnd(archionPlainText(passages[0].Text), archionSearchMaxQuoteRunes), true
}

func newArchionPublicTextsLoader(db *sql.DB) archionPublicTextsLoader {
	return func(ctx context.Context, passages []integration.ArchionPassage) (map[archionText]bool, error) {
		uids, blogIDs, wpIDs := []string{}, []int64{}, []int64{}
		for _, passage := range passages {
			if passage.ResultType != consts.ES_RESULT_TYPE_BLOG_POSTS {
				uids = append(uids, passage.MDBUID)
				continue
			}
			var blogID, wpID int64
			if _, err := fmt.Sscanf(passage.MDBUID, "%d-%d", &blogID, &wpID); err == nil {
				blogIDs, wpIDs = append(blogIDs, blogID), append(wpIDs, wpID)
			}
		}
		rows, err := db.QueryContext(ctx, archionPublicTextsQuery, pq.Array(uids), pq.Array(blogIDs), pq.Array(wpIDs))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		texts := map[archionText]bool{}
		for rows.Next() {
			text := archionText{}
			if err := rows.Scan(&text.mdbUID, &text.language); err != nil {
				return nil, err
			}
			texts[text] = true
		}
		return texts, rows.Err()
	}
}

func marshalArchionSearchResult(passages []integration.ArchionPassage, message string) (string, error) {
	if passages == nil {
		passages = []integration.ArchionPassage{}
	}
	return marshalToolResult(archionSearchToolResult{Results: passages, Message: message})
}

// archionPlainText makes texts comparable: Hebrew vowel marks may come in another order, spaces in another number.
func archionPlainText(text string) string {
	return strings.Join(strings.Fields(norm.NFC.String(text)), " ")
}

// archionWords leaves only words, to compare them regardless of case, punctuation and vowel marks.
func archionWords(text string) string {
	words := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			return unicode.ToLower(r)
		case unicode.Is(unicode.Mn, r):
			return -1
		}
		return ' '
	}, norm.NFKD.String(text))
	return strings.Join(strings.Fields(words), " ")
}

// archionTextWord is a word as archionWords gives it, and its place in the text together with the punctuation around it.
type archionTextWord struct {
	word       string
	start, end int
}

func archionTextWords(text string) []archionTextWord {
	words := []archionTextWord{}
	start := 0
	for _, token := range strings.SplitAfter(text, " ") {
		end := start + len(strings.TrimSuffix(token, " "))
		// One token can have several words, such as "so,that".
		for _, word := range strings.Fields(archionWords(token)) {
			words = append(words, archionTextWord{word: word, start: start, end: end})
		}
		start += len(token)
	}
	return words
}

// longestMatch finds where in words the most of the first words of quoted stand in a row, and how many of them.
func longestMatch(words []archionTextWord, quoted []archionTextWord) (start int, length int) {
	for i := range words {
		common := 0
		for common < len(quoted) && i+common < len(words) && words[i+common].word == quoted[common].word {
			common++
		}
		if common > length {
			start, length = i, common
		}
	}
	return start, length
}

func cutAtSentenceEnd(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	cut := string(runes[:maxRunes])
	if end := strings.LastIndexAny(cut, ".!?"); end > len(cut)/2 { // not after "1." or "i. e."
		return cut[:end+1]
	}
	if end := strings.LastIndex(cut, " "); end > 0 {
		return cut[:end]
	}
	return cut
}
