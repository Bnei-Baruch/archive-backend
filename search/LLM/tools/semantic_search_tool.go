package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lib/pq"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

const (
	semanticSearchToolName            = "semantic_search"
	semanticSearchDefaultSize         = 10
	semanticSearchMaxSize             = 20
	semanticSearchPassagesPerUnit     = 2 // fetched per unit; all are used for duplicate detection
	semanticSearchEvidencePassages    = 1 // passages per unit stored as lookup evidence
	semanticSearchModelPassages       = 1 // passages per unit in the model-facing output
	semanticSearchOverfetchFactor     = 2 // extra groups so that dropped duplicates can be replaced
	semanticSearchDuplicateShingle    = 3 // words per shingle for duplicate detection
	semanticSearchDuplicateMaxWords   = 200
	semanticSearchDuplicateThreshold  = 0.5 // shared shingles relative to the shorter passage
	semanticSearchMaxQueryRunes       = 1000
	semanticSearchMaxPassageRunes     = 700 // per passage in the model-facing output
	semanticSearchMaxEvidenceRunes    = 600 // per passage stored as lookup evidence (classifier input, display highlights)
	semanticSearchUnavailableGuidance = "Semantic search is temporarily unavailable. Continue with elasticsearch_search and the other tools; do not retry semantic_search in this run unless a different query is essential."
)

var (
	semanticSearchDatePattern        = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	semanticSearchContentTypePattern = regexp.MustCompile(`^[A-Z][A-Z_]*$`)
)

// SemanticSearchEmbedder turns texts into vectors with the model the index was built with.
type SemanticSearchEmbedder interface {
	Embed(ctx context.Context, inputs []string) ([][]float32, string, error)
}

// SemanticSearchVectorSearcher queries the vector store. Qdrant today; another store (e.g. a newer
// Elasticsearch) can implement it without changing the tool contract.
type SemanticSearchVectorSearcher interface {
	QueryGroups(ctx context.Context, collection string, q integration.VectorQuery) ([]integration.VectorGroup, error)
}

// semanticSearchUnitLoader re-checks access in MDB: the index may lag behind publish/unpublish/removal.
type semanticSearchUnitLoader interface {
	LoadPublicUnits(ctx context.Context, unitUIDs []string, language string) (map[string]semanticSearchUnit, error)
	LoadPublicFiles(ctx context.Context, fileUIDs []string) (map[string]bool, error)
	LoadBlogPosts(ctx context.Context, keys []archiveBlogPostKey) (map[archiveBlogPostKey]archiveBlogPostMeta, error)
	LoadTweets(ctx context.Context, twitterIDs []string) (map[string]archiveTweetMeta, error)
}

// Blog posts and tweets are indexed with the doc ids of vectorindex ("post:{blog_id}-{wp_id}", "tweet:{id}") as
// their unit_uid; the results carry Elasticsearch's ids and result types, as the candidate pool knows them.
const (
	semanticSearchPostPrefix  = "post:"
	semanticSearchTweetPrefix = "tweet:"
)

type semanticSearchUnit struct {
	UID              string
	ContentType      string
	Name             string
	FilmDate         string
	OriginalLanguage string
}

type SemanticSearchTool struct {
	embedder   SemanticSearchEmbedder
	searcher   SemanticSearchVectorSearcher
	units      semanticSearchUnitLoader
	collection string
}

func NewSemanticSearchTool(embedder SemanticSearchEmbedder, searcher SemanticSearchVectorSearcher, db *sql.DB, collection string) *SemanticSearchTool {
	return &SemanticSearchTool{
		embedder:   embedder,
		searcher:   searcher,
		units:      &sqlSemanticSearchUnitLoader{db: db},
		collection: collection,
	}
}

type semanticSearchToolArgs struct {
	Query         string   `json:"query"`
	Language      string   `json:"language,omitempty"`
	ContentTypes  []string `json:"content_types,omitempty"`
	CollectionUID string   `json:"collection_uid,omitempty"`
	StartDate     string   `json:"start_date,omitempty"`
	EndDate       string   `json:"end_date,omitempty"`
	Size          int      `json:"size,omitempty"`
}

type semanticSearchToolFilters struct {
	Language      string   `json:"language,omitempty"`
	ContentTypes  []string `json:"content_types,omitempty"`
	CollectionUID string   `json:"collection_uid,omitempty"`
	StartDate     string   `json:"start_date,omitempty"`
	EndDate       string   `json:"end_date,omitempty"`
}

type semanticSearchToolPassage struct {
	Text           string   `json:"text"`
	Score          float64  `json:"score"`
	Language       string   `json:"language,omitempty"`
	ParagraphStart *int     `json:"paragraph_start,omitempty"`
	ParagraphEnd   *int     `json:"paragraph_end,omitempty"`
	StartSeconds   *float64 `json:"start_seconds,omitempty"`
	EndSeconds     *float64 `json:"end_seconds,omitempty"`
	ChapterType    string   `json:"chapter_type,omitempty"`
	Speaker        string   `json:"speaker,omitempty"`
	// Segment fields of lessons cut by meaning (archive-stt), for the public tool only.
	SegmentTitle    string   `json:"-"`
	Context         string   `json:"-"`
	AnnotationKinds []string `json:"-"`
	ReplayOf        []string `json:"-"`
}

type semanticSearchToolUnit struct {
	MDBUID           string                      `json:"mdb_uid"`
	ResultType       string                      `json:"result_type,omitempty"` // posts or tweets (Elasticsearch result types); empty: a content unit
	Title            string                      `json:"title"`
	ContentType      string                      `json:"content_type,omitempty"`
	Date             string                      `json:"date,omitempty"`
	OriginalLanguage string                      `json:"original_language,omitempty"`
	Score            float64                     `json:"score"`
	Passages         []semanticSearchToolPassage `json:"passages"`
	// For the public tool's links.
	BlogName        string `json:"-"`
	WPID            int64  `json:"-"`
	TwitterUsername string `json:"-"`
}

type semanticSearchToolResult struct {
	Query             string                    `json:"query"`
	Filters           semanticSearchToolFilters `json:"filters"`
	Size              int                       `json:"size"`
	Results           []semanticSearchToolUnit  `json:"results"`
	OmittedDuplicates int                       `json:"omitted_duplicates,omitempty"`
	Error             string                    `json:"error,omitempty"`
	RetrySuggested    bool                      `json:"retry_suggested,omitempty"`
	Guidance          string                    `json:"guidance,omitempty"`
}

func (t *SemanticSearchTool) Definition() llm.ReasoningToolDefinition {
	return llm.ReasoningToolDefinition{
		Name:        semanticSearchToolName,
		Description: "Search lesson transcripts, texts, blog posts and tweets by meaning (vector search over passages). Returns content units, blog posts and tweets with the matching passages.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query": map[string]interface{}{
					"type":        "string",
					"description": "Natural-language description of what to find, in any language.",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Optional: only passages in this language (e.g. he, ru, en). Omit to search across languages.",
				},
				"content_types": map[string]interface{}{
					"type":        "array",
					"description": "Optional content types to restrict to, e.g. LESSON_PART, SOURCE, VIDEO_PROGRAM_CHAPTER, ARTICLE, LIKUTIM, KITEI_MAKOR, BLOG_POST, R_TWEET. Omit to search all indexed types.",
					"items":       map[string]interface{}{"type": "string"},
				},
				"collection_uid": map[string]interface{}{
					"type":        "string",
					"description": "Optional collection id (from get_collections or search results).",
				},
				"start_date": map[string]interface{}{
					"type":        "string",
					"description": "Optional, yyyy-MM-dd, inclusive.",
				},
				"end_date": map[string]interface{}{
					"type":        "string",
					"description": "Optional, yyyy-MM-dd, inclusive.",
				},
				"size": map[string]interface{}{
					"type":        "integer",
					"description": fmt.Sprintf("Content units to return, default %d, maximum %d.", semanticSearchDefaultSize, semanticSearchMaxSize),
					"minimum":     1,
					"maximum":     semanticSearchMaxSize,
				},
			},
			"required":             []string{"query"},
			"additionalProperties": false,
		},
	}
}

func (t *SemanticSearchTool) UsageExplanation() string {
	return fmt.Sprintf(`Tool: semantic_search
Vector (meaning-based) search over passages of lesson transcripts and other texts. It finds passages that express the
same idea in other words, including across languages (e.g. a Russian or English query finds Hebrew lessons).
When to use which search tool:
- semantic_search: the user describes an idea, question or situation in their own words ("how to deal with jealousy
  toward friends", "why does a descent come after an ascent"), paraphrases, or the wording in the archive is unknown.
- elasticsearch_search: exact quotes and phrases, names, titles, lesson numbers, dates, tags and other filters,
  and content that has no transcript text.
- For ambiguous queries call both in the same iteration; their results are merged by content unit.
Arguments: query (required); optional language (passage language; omit to search across languages), content_types,
collection_uid, start_date / end_date (yyyy-MM-dd), size (default %d, max %d).
What is indexed: passages of about 300 words (consecutive paragraphs) from the public text of content units:
- LESSON_PART transcripts (most of the index), lesson-like types (VIRTUAL_LESSON, WOMEN_LESSON, LECTURE, MEAL,
  FRIENDS_GATHERING, EVENT_PART, FULL_LESSON), VIDEO_PROGRAM_CHAPTER, CLIP;
- SOURCE (texts of Baal HaSulam, Rabash and others), ARTICLE, RESEARCH_MATERIAL;
- excerpt collections LIKUTIM, KITEI_MAKOR, KTAIM_NIVCHARIM: they quote the same source passages many times;
- Hebrew lessons without a transcript, from their recognized speech (cut by meaning);
- blog posts of Dr. Laitman (content type BLOG_POST; ru, en, es, he) and his tweets (R_TWEET; one short passage
  each). Their results have result_type "posts" or "tweets" and the same mdb_uid as in elasticsearch_search.
Every language version of a unit is indexed separately: mostly he, ru, en, then de, es, ua, fr, it, tr, pt.
Without language a query can return translations (including machine translations of old lessons) instead of
the original; pass language when the user's language or the lesson's original language matters.
Not indexed: songs, books, units without a text file (other than the Hebrew lessons above), and content
published after the last index build (the index can lag behind the archive by days or weeks).
Returned data: results[] — one entry per content unit, blog post or tweet, best first: mdb_uid, result_type (posts,
tweets; absent for content units), title, content_type, date, score
(cosine similarity, higher is closer; compare only within one call) and passages[] — the best matching text with its
paragraph range (and, for lessons with speaker markup, start/end seconds, chapter type and speaker). Units that
repeat a passage already shown (the same quote in several excerpt collections, or a re-broadcast of an older
lesson) are left out and counted in omitted_duplicates. The passage is an excerpt: the unit may say more.
An empty or weak result does not mean the archive has nothing — check with elasticsearch_search.`, semanticSearchDefaultSize, semanticSearchMaxSize)
}

func (t *SemanticSearchTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	args := semanticSearchToolArgs{}
	if len(arguments) > 0 {
		if err := json.Unmarshal(arguments, &args); err != nil {
			return "", llm.NewRecoverableToolError(semanticSearchToolName, fmt.Sprintf("arguments must be valid JSON: %v", err), `Call semantic_search with a JSON object, for example {"query":"how to overcome laziness in spiritual work","size":10}.`)
		}
	}
	result, err := t.run(ctx, args)
	if err != nil {
		return "", err
	}
	if result.Error != "" {
		result.Guidance = semanticSearchUnavailableGuidance
	} else {
		reportSemanticSearchResults(ctx, result.Query, result.Results)
	}
	return marshalToolResult(result)
}

// run embeds the query, queries the vector store, and keeps the public units in the searcher's order without
// repeated passages. A failing embedding service or vector store is a result with Error set (details are logged),
// not an error: callers add their own guidance.
func (t *SemanticSearchTool) run(ctx context.Context, args semanticSearchToolArgs) (semanticSearchToolResult, error) {
	if t.embedder == nil || t.searcher == nil || t.units == nil {
		return semanticSearchToolResult{}, fmt.Errorf("semantic_search: tool is not configured")
	}
	queryText := strings.TrimSpace(args.Query)
	if queryText == "" {
		return semanticSearchToolResult{}, llm.NewRecoverableToolError(semanticSearchToolName, "query is required", "Describe what to find in natural language in the query field.")
	}
	if utf8.RuneCountInString(queryText) > semanticSearchMaxQueryRunes {
		return semanticSearchToolResult{}, llm.NewRecoverableToolError(semanticSearchToolName, fmt.Sprintf("query is longer than %d characters", semanticSearchMaxQueryRunes), "Shorten the query to the essential idea.")
	}
	filters, err := normalizeSemanticSearchFilters(args)
	if err != nil {
		return semanticSearchToolResult{}, err
	}
	size := args.Size
	if size <= 0 {
		size = semanticSearchDefaultSize
	}
	if size > semanticSearchMaxSize {
		size = semanticSearchMaxSize
	}
	result := semanticSearchToolResult{Query: queryText, Filters: filters, Size: size, Results: []semanticSearchToolUnit{}}
	llm.LogIfDeb(ctx, "semantic_search: start query=%q filters=%+v size=%d", queryText, filters, size)

	started := time.Now()
	vectors, model, err := t.embedder.Embed(ctx, []string{queryText})
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err == nil && (len(vectors) != 1 || len(vectors[0]) == 0) {
		err = fmt.Errorf("expected one query vector, got %d", len(vectors))
	}
	if err != nil {
		return semanticSearchUnavailable(ctx, result, "embedding", err), nil
	}
	embedLatency := time.Since(started)
	llm.RecordStage(ctx, "semantic.embed", embedLatency)

	started = time.Now()
	groups, err := t.searcher.QueryGroups(ctx, t.collection, integration.VectorQuery{
		Vector: vectors[0],
		Filter: integration.VectorFilter{
			Language:      filters.Language,
			ContentTypes:  filters.ContentTypes,
			CollectionUID: filters.CollectionUID,
			DateFrom:      filters.StartDate,
			DateTo:        filters.EndDate,
		},
		GroupBy:   "unit_uid",
		Limit:     size * semanticSearchOverfetchFactor,
		GroupSize: semanticSearchPassagesPerUnit,
	})
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if err != nil {
		return semanticSearchUnavailable(ctx, result, "vector query", err), nil
	}
	queryLatency := time.Since(started)
	llm.RecordStage(ctx, "semantic.qdrant", queryLatency)

	started = time.Now()
	units, removed, err := t.loadAccessibleUnits(ctx, groups, normalizePostgreSQLToolLanguage(args.Language))
	llm.StageSince(ctx, "semantic.access_sql", started)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, fmt.Errorf("semantic_search: access check: %w", err)
	}
	units, duplicates := dropSemanticSearchDuplicates(units, size)
	result.Results = units
	result.OmittedDuplicates = duplicates
	llm.LogIfDeb(ctx, "semantic_search: completed model=%q groups=%d returned=%d removed_unavailable=%d omitted_duplicates=%d embed_ms=%d query_ms=%d",
		model, len(groups), len(units), removed, duplicates, embedLatency.Milliseconds(), queryLatency.Milliseconds())
	return result, nil
}

func semanticSearchUnavailable(ctx context.Context, result semanticSearchToolResult, stage string, err error) semanticSearchToolResult {
	// Upstream details go to logs only; the model gets a short, actionable message.
	log.Printf("semantic_search: %s failed: %v", stage, err)
	llm.LogIfDeb(ctx, "semantic_search: %s failed: %v", stage, err)
	result.Error = fmt.Sprintf("semantic search %s failed", stage)
	return result
}

func normalizeSemanticSearchFilters(args semanticSearchToolArgs) (semanticSearchToolFilters, error) {
	filters := semanticSearchToolFilters{}
	if language := strings.ToLower(strings.TrimSpace(args.Language)); language != "" {
		if _, ok := consts.SEARCH_LANG_ORDER[language]; !ok {
			return filters, llm.NewRecoverableToolError(semanticSearchToolName, fmt.Sprintf("unsupported language %q", args.Language), "Use a two-letter archive language code such as he, ru, en, es, or omit language to search across languages.")
		}
		filters.Language = language
	}
	seen := map[string]bool{}
	for _, raw := range args.ContentTypes {
		contentType := strings.ToUpper(strings.TrimSpace(raw))
		if contentType == "" || seen[contentType] {
			continue
		}
		if !semanticSearchContentTypePattern.MatchString(contentType) {
			return filters, llm.NewRecoverableToolError(semanticSearchToolName, fmt.Sprintf("invalid content type %q", raw), "Use content type names such as LESSON_PART, SOURCE, VIDEO_PROGRAM_CHAPTER, ARTICLE.")
		}
		seen[contentType] = true
		filters.ContentTypes = append(filters.ContentTypes, contentType)
	}
	filters.CollectionUID = strings.TrimSpace(args.CollectionUID)
	for _, date := range []struct {
		name  string
		value string
		dst   *string
	}{{"start_date", args.StartDate, &filters.StartDate}, {"end_date", args.EndDate, &filters.EndDate}} {
		value := strings.TrimSpace(date.value)
		if value == "" {
			continue
		}
		if _, err := time.Parse("2006-01-02", value); err != nil || !semanticSearchDatePattern.MatchString(value) {
			return filters, llm.NewRecoverableToolError(semanticSearchToolName, fmt.Sprintf("%s must be yyyy-MM-dd, got %q", date.name, date.value), "Use dates like 2020-01-31.")
		}
		*date.dst = value
	}
	if filters.StartDate != "" && filters.EndDate != "" && filters.StartDate > filters.EndDate {
		return filters, llm.NewRecoverableToolError(semanticSearchToolName, "start_date is after end_date", "Swap or fix the date range.")
	}
	return filters, nil
}

// loadAccessibleUnits keeps only units (and the files their passages came from) that are public and published
// right now, and blog posts and tweets the site still shows, and builds the model-facing results in the searcher's
// order.
func (t *SemanticSearchTool) loadAccessibleUnits(ctx context.Context, groups []integration.VectorGroup, language string) ([]semanticSearchToolUnit, int, error) {
	unitUIDs, fileUIDs, tweetIDs := []string{}, []string{}, []string{}
	postKeys := []archiveBlogPostKey{}
	seenUIDs, seenFiles := map[string]bool{}, map[string]bool{}
	for _, group := range groups {
		for _, hit := range group.Hits {
			uid := payloadString(hit.Payload, "unit_uid")
			post, tweet := strings.HasPrefix(uid, semanticSearchPostPrefix), strings.HasPrefix(uid, semanticSearchTweetPrefix)
			if file := payloadString(hit.Payload, "file_uid"); file != "" && !post && !tweet && !seenFiles[file] {
				seenFiles[file] = true
				fileUIDs = append(fileUIDs, file)
			}
			if uid == "" || seenUIDs[uid] {
				continue
			}
			seenUIDs[uid] = true
			switch {
			case post:
				if key, ok := parseArchiveBlogPostID(strings.TrimPrefix(uid, semanticSearchPostPrefix)); ok {
					postKeys = append(postKeys, key)
				}
			case tweet:
				tweetIDs = append(tweetIDs, strings.TrimPrefix(uid, semanticSearchTweetPrefix))
			default:
				unitUIDs = append(unitUIDs, uid)
			}
		}
	}
	units, files := map[string]semanticSearchUnit{}, map[string]bool{}
	posts, tweets := map[archiveBlogPostKey]archiveBlogPostMeta{}, map[string]archiveTweetMeta{}
	var err error
	if len(unitUIDs) > 0 {
		if units, err = t.units.LoadPublicUnits(ctx, unitUIDs, language); err != nil {
			return nil, 0, err
		}
	}
	if len(fileUIDs) > 0 {
		if files, err = t.units.LoadPublicFiles(ctx, fileUIDs); err != nil {
			return nil, 0, err
		}
	}
	if len(postKeys) > 0 {
		if posts, err = t.units.LoadBlogPosts(ctx, postKeys); err != nil {
			return nil, 0, err
		}
	}
	if len(tweetIDs) > 0 {
		if tweets, err = t.units.LoadTweets(ctx, tweetIDs); err != nil {
			return nil, 0, err
		}
	}

	results := []semanticSearchToolUnit{}
	removed := 0
	for _, group := range groups {
		var out *semanticSearchToolUnit
		for _, hit := range group.Hits {
			head, ok := semanticSearchResultHead(payloadString(hit.Payload, "unit_uid"), units, posts, tweets)
			if !ok {
				continue
			}
			// A passage from a file that is no longer public must not be shown even if the unit is.
			if head.ResultType == "" {
				if fileUID := payloadString(hit.Payload, "file_uid"); fileUID != "" && !files[fileUID] {
					continue
				}
			}
			text := strings.TrimSpace(payloadString(hit.Payload, "text"))
			if text == "" {
				continue
			}
			if out == nil {
				head.Score = hit.Score
				out = &head
			}
			out.Passages = append(out.Passages, semanticSearchToolPassage{
				Text:            text,
				Score:           hit.Score,
				Language:        payloadString(hit.Payload, "language"),
				ParagraphStart:  payloadInt(hit.Payload, "p_start"),
				ParagraphEnd:    payloadInt(hit.Payload, "p_end"),
				StartSeconds:    payloadFloat(hit.Payload, "start"),
				EndSeconds:      payloadFloat(hit.Payload, "end"),
				ChapterType:     payloadString(hit.Payload, "chapter_type"),
				Speaker:         payloadString(hit.Payload, "speaker"),
				SegmentTitle:    payloadString(hit.Payload, "segment_title"),
				Context:         payloadString(hit.Payload, "context"),
				AnnotationKinds: payloadStrings(hit.Payload, "annotation_kinds"),
				ReplayOf:        payloadStrings(hit.Payload, "replay_of"),
			})
		}
		if out == nil {
			removed++
			continue
		}
		results = append(results, *out)
	}
	return results, removed, nil
}

// semanticSearchResultHead is a result's identity and metadata from MDB; false when it is not public any more.
func semanticSearchResultHead(uid string, units map[string]semanticSearchUnit, posts map[archiveBlogPostKey]archiveBlogPostMeta, tweets map[string]archiveTweetMeta) (semanticSearchToolUnit, bool) {
	switch {
	case strings.HasPrefix(uid, semanticSearchPostPrefix):
		id := strings.TrimPrefix(uid, semanticSearchPostPrefix)
		key, ok := parseArchiveBlogPostID(id)
		post, found := posts[key]
		if !ok || !found {
			return semanticSearchToolUnit{}, false
		}
		return semanticSearchToolUnit{MDBUID: id, ResultType: consts.ES_RESULT_TYPE_BLOG_POSTS, Title: html.UnescapeString(post.Title),
			ContentType: consts.CT_BLOG_POST, Date: post.PostedAt, BlogName: post.BlogName, WPID: post.WPID}, true
	case strings.HasPrefix(uid, semanticSearchTweetPrefix):
		id := strings.TrimPrefix(uid, semanticSearchTweetPrefix)
		tweet, found := tweets[id]
		if !found {
			return semanticSearchToolUnit{}, false
		}
		return semanticSearchToolUnit{MDBUID: id, ResultType: consts.ES_RESULT_TYPE_TWEETS, ContentType: consts.SCT_TWEET,
			Date: tweet.TweetAt, TwitterUsername: tweet.Username}, true
	default:
		unit, ok := units[uid]
		if !ok {
			return semanticSearchToolUnit{}, false
		}
		return semanticSearchToolUnit{MDBUID: unit.UID, Title: unit.Name, ContentType: unit.ContentType,
			Date: normalizeSemanticSearchDate(unit.FilmDate), OriginalLanguage: unit.OriginalLanguage}, true
	}
}

// dropSemanticSearchDuplicates keeps at most size units, skipping units whose best passage repeats a passage of a
// unit already kept (the same quote appears in many excerpt collections and repeated preparation lessons).
func dropSemanticSearchDuplicates(units []semanticSearchToolUnit, size int) ([]semanticSearchToolUnit, int) {
	kept := make([]semanticSearchToolUnit, 0, size)
	keptShingles := []map[string]struct{}{}
	duplicates := 0
	for _, unit := range units {
		if len(kept) >= size {
			break
		}
		shingles := semanticSearchShingles(unit.Passages[0].Text)
		duplicate := false
		for _, other := range keptShingles {
			if semanticSearchOverlap(shingles, other) >= semanticSearchDuplicateThreshold {
				duplicate = true
				break
			}
		}
		if duplicate {
			duplicates++
			continue
		}
		kept = append(kept, unit)
		for _, passage := range unit.Passages {
			keptShingles = append(keptShingles, semanticSearchShingles(passage.Text))
		}
	}
	return kept, duplicates
}

// semanticSearchShingles returns word n-grams of the normalized text. Numbering and punctuation are dropped, so
// "3. Rabash..." and "8. Rabash..." with the same body match.
func semanticSearchShingles(text string) map[string]struct{} {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r)
	})
	if len(words) > semanticSearchDuplicateMaxWords {
		words = words[:semanticSearchDuplicateMaxWords]
	}
	shingles := map[string]struct{}{}
	if len(words) < semanticSearchDuplicateShingle {
		if len(words) > 0 {
			shingles[strings.Join(words, " ")] = struct{}{}
		}
		return shingles
	}
	for i := 0; i+semanticSearchDuplicateShingle <= len(words); i++ {
		shingles[strings.Join(words[i:i+semanticSearchDuplicateShingle], " ")] = struct{}{}
	}
	return shingles
}

// semanticSearchOverlap is the share of the smaller shingle set found in the other one, so a chunk that is cut at a
// different offset from the same text still counts as a repeat.
func semanticSearchOverlap(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	shared := 0
	for shingle := range a {
		if _, ok := b[shingle]; ok {
			shared++
		}
	}
	return float64(shared) / float64(len(a))
}

// reportSemanticSearchResults adds units to the session candidate pool and stores the best passage as lookup
// evidence. Evidence is attached even when Elasticsearch reported the same unit earlier (the pool keeps the first
// entry per uid), so the passage still reaches drafts, rapid reclassification and final highlights.
// The passage text goes only into evidence, not into pool highlights: the rapid classifier reads both, and display
// highlights are built from evidence anyway, so a copy in highlights would only double the classifier input.
func reportSemanticSearchResults(ctx context.Context, query string, units []semanticSearchToolUnit) {
	if len(units) == 0 {
		return
	}
	partial := make([]llm.ReasoningSearchResult, 0, len(units))
	signals := []llm.ReasoningProgressResultSignal{}
	for _, unit := range units {
		resultType := unit.ResultType
		if resultType == "" {
			resultType = consts.ES_RESULT_TYPE_UNITS
		}
		partial = append(partial, llm.ReasoningSearchResult{
			MDBUID:           unit.MDBUID,
			Origin:           llm.ReasoningSearchResultOriginOriginal,
			ResultType:       resultType,
			Title:            unit.Title,
			ContentType:      unit.ContentType,
			Date:             unit.Date,
			OriginalLanguage: unit.OriginalLanguage,
			Highlights:       []llm.ReasoningSearchHighlight{},
		})
		if category := semanticSearchResultCategory(unit.ContentType); category != "" {
			signals = append(signals, llm.ReasoningProgressResultSignal{Key: unit.MDBUID, Category: category})
		}
	}
	llm.ReportReasoningProgressSearchResults(ctx, signals)
	llm.ReportReasoningPartialResults(ctx, partial)
	for _, unit := range units {
		passages := unit.Passages
		if len(passages) > semanticSearchEvidencePassages {
			passages = passages[:semanticSearchEvidencePassages]
		}
		documentType := "content_unit"
		switch unit.ResultType {
		case consts.ES_RESULT_TYPE_BLOG_POSTS:
			documentType = "blog_post"
		case consts.ES_RESULT_TYPE_TWEETS:
			documentType = "tweet"
		}
		evidence := make([]llm.ReasoningSearchResultEvidence, 0, len(passages))
		for _, passage := range passages {
			evidence = append(evidence, llm.ReasoningSearchResultEvidence{
				ToolName:     semanticSearchToolName,
				DocumentType: documentType,
				DocumentID:   unit.MDBUID,
				Query:        query,
				Content:      truncateRunes(passage.Text, semanticSearchMaxEvidenceRunes),
			})
		}
		llm.ReportReasoningResultEvidence(ctx, unit.MDBUID, evidence)
	}
}

func semanticSearchResultCategory(contentType string) string {
	switch {
	case contentType == consts.CT_SOURCE:
		return "source"
	case contentType == consts.CT_BLOG_POST:
		return "text"
	case elasticsearchSearchIsLessonContentType(contentType):
		return "lesson"
	case elasticsearchSearchIsProgramContentType(contentType):
		return "program"
	case elasticsearchSearchIsTextContentType(contentType):
		return "text"
	default:
		return ""
	}
}

// MarshalJSON shows the model only the best passages of a unit; the pool and evidence keep all fetched passages.
func (u semanticSearchToolUnit) MarshalJSON() ([]byte, error) {
	type unit semanticSearchToolUnit
	short := unit(u)
	if len(short.Passages) > semanticSearchModelPassages {
		short.Passages = short.Passages[:semanticSearchModelPassages]
	}
	return llm.MarshalModelJSON(short)
}

// MarshalJSON keeps model-facing passages short; the pool and evidence get the longer text.
func (p semanticSearchToolPassage) MarshalJSON() ([]byte, error) {
	type passage semanticSearchToolPassage
	short := passage(p)
	short.Text = truncateRunes(p.Text, semanticSearchMaxPassageRunes)
	return llm.MarshalModelJSON(short)
}

func normalizeSemanticSearchDate(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 10 && semanticSearchDatePattern.MatchString(value[:10]) {
		return value[:10]
	}
	return value
}

func truncateRunes(value string, max int) string {
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return strings.TrimSpace(string(runes[:max])) + "…"
}

func payloadString(payload map[string]interface{}, key string) string {
	if value, ok := payload[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func payloadStrings(payload map[string]interface{}, key string) []string {
	values, _ := payload[key].([]interface{})
	var ret []string
	for _, value := range values {
		if s, ok := value.(string); ok && strings.TrimSpace(s) != "" {
			ret = append(ret, strings.TrimSpace(s))
		}
	}
	return ret
}

func payloadFloat(payload map[string]interface{}, key string) *float64 {
	if value, ok := payload[key].(float64); ok {
		return &value
	}
	return nil
}

func payloadInt(payload map[string]interface{}, key string) *int {
	if value, ok := payload[key].(float64); ok {
		n := int(value)
		return &n
	}
	return nil
}

const semanticSearchPublicUnitsQuery = `
SELECT
	cu.uid,
	COALESCE(ct.name, '') AS content_type,
	COALESCE(
		NULLIF(COALESCE(
			(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = $1),
			(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'en'),
			(SELECT name FROM content_unit_i18n WHERE content_unit_id = cu.id AND language = 'he')
		), ''),
		-- SOURCE units have no names of their own: they share the uid of a source, so build
		-- "Author > ... > Source" from the source tree, like the Elasticsearch titles.
		(WITH RECURSIVE path AS (
			SELECT s.id, s.parent_id, 0 AS depth FROM sources s WHERE s.uid = cu.uid
			UNION ALL
			SELECT p.id, p.parent_id, path.depth + 1 FROM sources p JOIN path ON p.id = path.parent_id
		)
		SELECT string_agg(part, ' > ' ORDER BY ord DESC) FROM (
			SELECT path.depth AS ord, COALESCE(
				(SELECT name FROM source_i18n WHERE source_id = path.id AND language = $1),
				(SELECT name FROM source_i18n WHERE source_id = path.id AND language = 'en'),
				(SELECT name FROM source_i18n WHERE source_id = path.id AND language = 'he')
			) AS part
			FROM path
			UNION ALL
			SELECT 1000, COALESCE(
				(SELECT name FROM author_i18n WHERE author_id = aus.author_id AND language = $1),
				(SELECT name FROM author_i18n WHERE author_id = aus.author_id AND language = 'en'),
				(SELECT name FROM author_i18n WHERE author_id = aus.author_id AND language = 'he')
			)
			FROM path JOIN authors_sources aus ON aus.source_id = path.id
			WHERE path.parent_id IS NULL
		) parts WHERE part IS NOT NULL AND part <> ''),
		''
	) AS name,
	COALESCE(cu.properties->>'film_date', '') AS film_date,
	COALESCE(cu.properties->>'original_language', '') AS original_language
FROM content_units cu
LEFT JOIN content_types ct ON ct.id = cu.type_id
WHERE cu.secure = 0
  AND cu.published IS TRUE
  AND cu.uid = ANY($2)`

const semanticSearchPublicFilesQuery = `
SELECT f.uid
FROM files f
INNER JOIN content_units cu ON cu.id = f.content_unit_id
WHERE f.secure = 0
  AND f.published IS TRUE
  AND f.removed_at IS NULL
  AND cu.secure = 0
  AND cu.published IS TRUE
  AND f.uid = ANY($1)`

type sqlSemanticSearchUnitLoader struct {
	db *sql.DB
}

func (l *sqlSemanticSearchUnitLoader) LoadPublicUnits(ctx context.Context, unitUIDs []string, language string) (map[string]semanticSearchUnit, error) {
	if l.db == nil {
		return nil, fmt.Errorf("db is nil")
	}
	rows, err := l.db.QueryContext(ctx, semanticSearchPublicUnitsQuery, language, pq.Array(unitUIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	units := map[string]semanticSearchUnit{}
	for rows.Next() {
		unit := semanticSearchUnit{}
		if err := rows.Scan(&unit.UID, &unit.ContentType, &unit.Name, &unit.FilmDate, &unit.OriginalLanguage); err != nil {
			return nil, err
		}
		units[unit.UID] = unit
	}
	return units, rows.Err()
}

func (l *sqlSemanticSearchUnitLoader) LoadBlogPosts(ctx context.Context, keys []archiveBlogPostKey) (map[archiveBlogPostKey]archiveBlogPostMeta, error) {
	if l.db == nil {
		return nil, fmt.Errorf("db is nil")
	}
	return loadArchiveBlogPosts(ctx, l.db, keys, false)
}

func (l *sqlSemanticSearchUnitLoader) LoadTweets(ctx context.Context, twitterIDs []string) (map[string]archiveTweetMeta, error) {
	if l.db == nil {
		return nil, fmt.Errorf("db is nil")
	}
	return loadArchiveTweets(ctx, l.db, twitterIDs)
}

func (l *sqlSemanticSearchUnitLoader) LoadPublicFiles(ctx context.Context, fileUIDs []string) (map[string]bool, error) {
	if l.db == nil {
		return nil, fmt.Errorf("db is nil")
	}
	rows, err := l.db.QueryContext(ctx, semanticSearchPublicFilesQuery, pq.Array(fileUIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	files := map[string]bool{}
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		files[uid] = true
	}
	return files, rows.Err()
}
