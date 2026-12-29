package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	log "github.com/Sirupsen/logrus"
	"gopkg.in/gin-gonic/gin.v1"
	elastic "gopkg.in/olivere/elastic.v6"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/es"
	"github.com/Bnei-Baruch/archive-backend/integration"
	"github.com/Bnei-Baruch/archive-backend/search"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
	llmtools "github.com/Bnei-Baruch/archive-backend/search/LLM/tools"
	"github.com/Bnei-Baruch/archive-backend/utils"
)

const archionSearchProvider = "archion"

const archionSearchAnswerSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["results", "note"],
  "properties": {
    "results": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["mdb_uid", "quote", "reason"],
        "properties": {
          "mdb_uid": {"type": "string"},
          "quote": {"type": "string"},
          "reason": {"type": "string"}
        }
      }
    },
    "note": {"type": "string"}
  }
}`

// archionSearchAnswer is what the model returns, see archionSearchAnswerSchema.
type archionSearchAnswer struct {
	Results []struct {
		MDBUID string `json:"mdb_uid"`
		Quote  string `json:"quote"`
		Reason string `json:"reason"`
	} `json:"results"`
	Note string `json:"note"`

	debug *llm.ReasoningSearchDebugInfo
}

// SetReasoningDebugInfo is called by llm.Service when deb is on.
func (a *archionSearchAnswer) SetReasoningDebugInfo(debug *llm.ReasoningSearchDebugInfo) {
	a.debug = debug
}

// archionSearchResponse has the format of regular search, so that the client can show it the same way.
type archionSearchResponse struct {
	search.QueryResult
	Meta archionSearchMeta `json:"meta"`
}

type archionSearchMeta struct {
	TookMS  int64    `json:"took_ms"`
	Note    string   `json:"note,omitempty"`     // for the visitor, in the visitor's language
	CostUSD *float64 `json:"cost_usd,omitempty"` // only with deb=true
}

type archionSearchHitSource struct {
	MDBUID     string `json:"mdb_uid"`
	ResultType string `json:"result_type"`
	Title      string `json:"title,omitempty"` // the client loads titles of units and posts itself
	Reason     string `json:"reason"`          // why this passage, in the visitor's language
}

// ArchionSearchHandler serves GET /search?provider=archion. It searches Archion, a semantic index of the archive,
// instead of Elasticsearch: a model writes the queries, reads the passages and picks the quotes.
func ArchionSearchHandler(c *gin.Context) {
	started := time.Now()
	runtime, _ := c.MustGet("LLM_RUNTIME").(*llm.Runtime)
	if runtime == nil || runtime.Archion == nil || runtime.ArchionConfig == nil {
		abortSearch(c, http.StatusBadRequest, "unknown_provider", "search provider archion is not enabled")
		return
	}
	question, pageNo, pageSize, err := readArchionSearchRequest(c)
	var tooLong *reasoningSearchQueryTooLongError
	if errors.As(err, &tooLong) {
		abortReasoningSearchValidationError(c, err)
		return
	}
	if err != nil {
		abortSearch(c, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	language := c.Query("language")
	if pageNo > 1 {
		// The model picks a few best passages, and they are all on the first page.
		c.JSON(http.StatusOK, newArchionSearchResponse(language, nil, archionSearchMeta{TookMS: millisecondsSince(started)}))
		return
	}

	run := admitReasoningSearchRun(c, runtime, c.Request.Context())
	if run == nil {
		return
	}
	defer run.Finish()
	run.Commit()
	ctx, cancel := context.WithTimeout(run.Context, runtime.ArchionConfig.Timeout)
	defer cancel()

	db, _ := c.MustGet("MDB_DB").(*sql.DB)
	tool := llmtools.NewArchionSearchTool(runtime.Archion, db, question)
	answer, err := askArchionSearchModel(ctx, runtime, tool, question, language, c.Query("deb") == "true")
	if c.Request.Context().Err() != nil {
		NewHttpError(499, c.Request.Context().Err(), gin.ErrorTypePublic).Abort(c)
		return
	}
	if err != nil {
		log.Errorf("Archion search failed after %dms: %v", millisecondsSince(started), err)
		var refusal *integration.ArchionError
		if errors.As(err, &refusal) && refusal.StatusCode == http.StatusTooManyRequests {
			c.Header("Retry-After", refusal.RetryAfter)
			abortSearch(c, http.StatusTooManyRequests, "search_limit_reached", "too many searches, try again later")
			return
		}
		abortSearch(c, http.StatusInternalServerError, "search_failed", "search failed")
		return
	}

	hits, err := archionSearchHits(tool, answer)
	if err != nil {
		NewInternalError(err).Abort(c)
		return
	}
	hits = hits[:utils.Min(len(hits), pageSize)]
	meta := archionSearchMeta{TookMS: millisecondsSince(started), Note: answer.Note}
	if answer.debug != nil {
		meta.CostUSD = &answer.debug.EstimatedCostUSD
	}
	log.Infof("Archion search: %d results in %dms", len(hits), meta.TookMS)
	c.JSON(http.StatusOK, newArchionSearchResponse(language, hits, meta))
}

func askArchionSearchModel(ctx context.Context, runtime *llm.Runtime, tool *llmtools.ArchionSearchTool, question string, language string, deb bool) (*archionSearchAnswer, error) {
	config := runtime.ArchionConfig
	service := runtime.Services[config.Provider]
	if service == nil {
		return nil, fmt.Errorf("llm service %q is not initialized", config.Provider)
	}
	tools, err := llm.NewReasoningToolManager(tool)
	if err != nil {
		return nil, err
	}
	if !showsLanguage(question, language) {
		question += "\n\nSite language: " + reasoningSearchOutputLanguageName(language, question)
	}
	messages := []llm.LLMBotMessage{{Role: "system", Content: tool.UsageExplanation()}, {Role: "user", Content: question}}
	answer := &archionSearchAnswer{}
	_, err = service.GetReasoningStructuredOutputWithToolsForSession(ctx, nil, nil, archionSearchAnswerSchema, config.Model, &config.MaxTokens,
		messages, tools.ToolCalls(), tools.ToolHandlers(), nil, nil, nil, &config.Effort, deb, config.MaxIterations, answer)
	return answer, err
}

// showsLanguage tells if the model can see the visitor's language from the words. It can not when they are a number or a
// few words in Latin letters, such as a name or a term. The same goes for a few words in Cyrillic letters when the site
// is open in one of the languages that use them: "страх" is a word of three of them. The instruction explains the line
// that is added then. It must not be added to other questions: the model tends to take the language of the site for the
// language of the visitor.
func showsLanguage(question string, siteLanguage string) bool {
	words := strings.FieldsFunc(question, func(r rune) bool { return !unicode.IsLetter(r) })
	if len(words) > 3 {
		return true
	}
	script, _ := utils.MDB_TO_GO[siteLanguage].Script()
	return strings.IndexFunc(strings.Join(words, ""), func(r rune) bool {
		if unicode.Is(unicode.Cyrillic, r) {
			return script.String() != "Cyrl"
		}
		return !unicode.Is(unicode.Latin, r)
	}) >= 0
}

func archionSearchHits(tool *llmtools.ArchionSearchTool, answer *archionSearchAnswer) ([]*elastic.SearchHit, error) {
	hits := []*elastic.SearchHit{}
	shown := map[string]bool{}
	for i, result := range answer.Results {
		passage, quote, ok := tool.Quote(result.MDBUID, result.Quote)
		if !ok || shown[result.MDBUID] {
			continue // the model made the UID up or repeated it
		}
		shown[result.MDBUID] = true
		source := archionSearchHitSource{MDBUID: passage.MDBUID, ResultType: passage.ResultType, Reason: result.Reason}
		if passage.ResultType == consts.ES_RESULT_TYPE_SOURCES {
			title := passage.FullTitle
			if title == "" {
				title = passage.Title
			}
			source.Title = archionTitleEscaper.Replace(title)
		}
		sourceJSON, err := json.Marshal(source)
		if err != nil {
			return nil, err
		}
		score := float64(len(answer.Results) - i) // only the order matters
		hits = append(hits, &elastic.SearchHit{
			Score:     &score,
			Index:     es.IndexNameForServing("prod", consts.ES_RESULTS_INDEX, passage.Language),
			Type:      "result",
			Id:        passage.MDBUID,
			Highlight: elastic.SearchHitHighlight{"content": {archionQuoteEscaper.Replace(quote)}},
			Source:    (*json.RawMessage)(&sourceJSON),
		})
	}
	return hits, nil
}

// The client inserts highlights and titles as HTML. It also builds a link to the place in the text from the first and
// the last words of a highlight, and splits a title by " > ", so other characters must stay as they are.
var (
	archionQuoteEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	archionTitleEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;")
)

func newArchionSearchResponse(language string, hits []*elastic.SearchHit, meta archionSearchMeta) *archionSearchResponse {
	if hits == nil {
		hits = []*elastic.SearchHit{}
	}
	result := &elastic.SearchResult{TookInMillis: meta.TookMS, Hits: &elastic.SearchHits{TotalHits: int64(len(hits)), Hits: hits}}
	if len(hits) > 0 {
		result.Hits.MaxScore = hits[0].Score
	}
	return &archionSearchResponse{QueryResult: search.QueryResult{SearchResult: result, Language: language}, Meta: meta}
}

func readArchionSearchRequest(c *gin.Context) (question string, pageNo int, pageSize int, err error) {
	question = strings.TrimSpace(c.Query("q"))
	// Check a copy: this also rewrites the query for Elasticsearch, and the model needs the visitor's own words.
	if err = normalizeReasoningSearchRequest(&ReasoningSearchRequest{Query: question}); err != nil {
		return
	}
	if len(search.ParseQuery(question).Filters) > 0 {
		err = errors.New("search provider archion does not support filters")
		return
	}
	if pageNo, err = positiveQueryNumber(c, "page_no", 1); err != nil {
		return
	}
	pageSize, err = positiveQueryNumber(c, "page_size", consts.API_DEFAULT_PAGE_SIZE)
	return
}

func positiveQueryNumber(c *gin.Context, name string, byDefault int) (int, error) {
	value := c.Query(name)
	if value == "" {
		return byDefault, nil
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < 1 {
		return 0, errors.New(name + " expects a positive number")
	}
	return number, nil
}

func abortSearch(c *gin.Context, status int, code string, message string) {
	c.Abort()
	c.JSON(status, gin.H{"status": "error", "code": code, "error": message})
}

func millisecondsSince(started time.Time) int64 {
	return int64(time.Since(started) / time.Millisecond)
}
