package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/Bnei-Baruch/archive-backend/consts"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

// gather runs the regular search (the site's Elasticsearch engine) for the query and its alternative wordings, and
// semantic_search, merges the results by uid, and orders them by the embedding similarity of the query and each
// candidate, then by the backend tie-breakers (search/LLM/candidate_ranking.go). No model runs here.
// The model of the client judges the candidates. Access checks and links are those of search and semantic_search,
// whose outputs gather merges.

const (
	archiveGatherToolName        = "gather"
	archiveGatherMaxAlternatives = 6
	archiveGatherDefaultSize     = 20
	archiveGatherMaxSize         = 30
	archiveGatherPerQuery        = 15
	archiveGatherEmbedPool       = 60
	archiveGatherParallel        = 4
	archiveGatherHighlights      = 2
	archiveGatherHighlightRunes  = 300
	archiveGatherTextRunes       = 500
	archiveGatherSemanticFoundBy = "semantic"
)

type ArchiveGatherTool struct {
	search   llm.ReasoningTool // ArchiveSearchTool
	semantic llm.ReasoningTool // ArchiveSemanticSearchTool, nil without [vector]
	embedder llm.TextEmbedder  // nil: ordered without embeddings
	features func(ctx context.Context, unitUIDs, sourceUIDs []string) (archiveGatherFeatures, error)
}

func NewArchiveGatherTool(db *sql.DB, search, semantic llm.ReasoningTool, embedder llm.TextEmbedder) *ArchiveGatherTool {
	t := &ArchiveGatherTool{search: search, semantic: semantic, embedder: embedder}
	t.features = func(ctx context.Context, unitUIDs, sourceUIDs []string) (archiveGatherFeatures, error) {
		return loadArchiveGatherFeatures(ctx, db, unitUIDs, sourceUIDs)
	}
	return t
}

type archiveGatherArgs struct {
	Query              string   `json:"query"`
	AlternativeQueries []string `json:"alternative_queries"`
	Semantic           *bool    `json:"semantic"`
	ResultTypes        []string `json:"result_types"`
	ContentTypes       []string `json:"content_types"`
	Sources            []string `json:"sources"`
	Persons            []string `json:"persons"`
	Tags               []string `json:"tags"`
	Collections        []string `json:"collections"`
	StartDate          string   `json:"start_date"`
	EndDate            string   `json:"end_date"`
	Language           string   `json:"language"`
	Size               int      `json:"size"`
}

type archiveGatherItem struct {
	Type        string                        `json:"type"`
	UID         string                        `json:"uid"`
	Title       string                        `json:"title,omitempty"`
	ContentType string                        `json:"content_type,omitempty"`
	Date        string                        `json:"date,omitempty"`
	URL         string                        `json:"url,omitempty"`
	Similarity  *float64                      `json:"similarity,omitempty"`
	FoundBy     []string                      `json:"found_by"`
	Collections []archiveRef                  `json:"collections,omitempty"`
	Lecturers   []llm.ReasoningSearchLecturer `json:"lecturers,omitempty"`
	Text        string                        `json:"text,omitempty"`
	Highlights  []string                      `json:"highlights,omitempty"`
	Passage     *archiveSemanticPassage       `json:"passage,omitempty"`
}

type archiveGatherOutput struct {
	Queries         []string            `json:"queries"`
	Ranking         string              `json:"ranking"`
	TotalCandidates int                 `json:"total_candidates"`
	Results         []archiveGatherItem `json:"results"`
	Notes           []string            `json:"notes,omitempty"`
}

func (t *ArchiveGatherTool) Definition() llm.ReasoningToolDefinition {
	search := t.search.Definition().Parameters.(map[string]interface{})["properties"].(map[string]interface{})
	properties := map[string]interface{}{
		"query": map[string]interface{}{"type": "string", "description": "The user's request in its own words; results are ranked by their closeness to it."},
		"alternative_queries": map[string]interface{}{
			"type": "array", "maxItems": archiveGatherMaxAlternatives, "items": map[string]interface{}{"type": "string"},
			"description": "Optional other wordings searched as well. Use them only for what the query cannot find: the Hebrew term of a translated concept, an exact title, another reading of an ambiguous idiom. Single-word synonyms bring keyword matches off the topic.",
		},
		"semantic": map[string]interface{}{"type": "boolean", "description": "Also search by meaning (default true when available; skipped with sources, persons, tags or several collections)."},
		"size": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": archiveGatherMaxSize,
			"description": fmt.Sprintf("Results to return, default %d.", archiveGatherDefaultSize)},
	}
	for _, name := range []string{"result_types", "content_types", "sources", "persons", "tags", "collections", "start_date", "end_date", "language"} {
		if property, ok := search[name]; ok {
			properties[name] = property
		}
	}
	return llm.ReasoningToolDefinition{
		Name:  archiveGatherToolName,
		Title: "Gather and rank candidates",
		Description: "Search the archive lexically and by meaning at once, and get one merged list without duplicates, " +
			"ordered by closeness to the query. Use it to start research on a question or topic, with the user's request " +
			"as query, instead of many separate searches; then judge the candidates and read the best ones. found_by " +
			"tells which wordings (index in queries) or semantic found each result. Filters are those of search.",
		Parameters: map[string]interface{}{
			"type":                 "object",
			"properties":           properties,
			"required":             []string{"query"},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveGatherTool) UsageExplanation() string { return t.Definition().Description }

// archiveGatherCandidate is one result of the pool with where it was found.
type archiveGatherCandidate struct {
	item     archiveGatherItem
	rank     int // best position in any result list
	hits     int // result lists that hold it
	score    int // backend tie-breaker (llm.CandidateSortScore)
	semantic float64
	scored   bool
	evidence string // semantic passage text
}

func (t *ArchiveGatherTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	var args archiveGatherArgs
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archiveGatherToolName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call gather with {"query":"...","alternative_queries":["..."]}.`)
	}
	queries := archiveGatherQueries(args.Query, args.AlternativeQueries)
	if len(queries) == 0 {
		return "", llm.NewRecoverableToolError(archiveGatherToolName, "query is required", "Give the user's request as query.")
	}
	if len(args.AlternativeQueries) > archiveGatherMaxAlternatives {
		return "", llm.NewRecoverableToolError(archiveGatherToolName, fmt.Sprintf("at most %d alternative_queries", archiveGatherMaxAlternatives), "Keep the most distinct wordings.")
	}
	size := args.Size
	if size <= 0 {
		size = archiveGatherDefaultSize
	}
	if size > archiveGatherMaxSize {
		size = archiveGatherMaxSize
	}
	out := archiveGatherOutput{Queries: queries, Results: []archiveGatherItem{}}

	semanticArgs, semanticNote := t.semanticArgs(args)
	if semanticNote != "" {
		out.Notes = append(out.Notes, semanticNote)
	}

	// Run every search, at most archiveGatherParallel at once; results keep their query order.
	searchOutputs := make([]*archiveSearchOutput, len(queries))
	var semanticOutput *archiveSemanticOutput
	errs := make([]error, len(queries)+1)
	slots := make(chan struct{}, archiveGatherParallel)
	var wg sync.WaitGroup
	searchesStarted := time.Now()
	for i, query := range queries {
		wg.Add(1)
		go func(i int, query string) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			defer recoverArchiveGather(&errs[i])
			searchOutputs[i], errs[i] = t.runSearch(ctx, args, query)
		}(i, query)
	}
	if semanticArgs != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			defer recoverArchiveGather(&errs[len(queries)])
			semanticOutput, errs[len(queries)] = t.runSemantic(ctx, semanticArgs)
		}()
	}
	wg.Wait()
	llm.StageSince(ctx, "gather.searches_wall", searchesStarted)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	// Argument mistakes are the same in every call: return the first. A failed search leaves a note while another
	// call found something; gather fails only when every call failed.
	failed := 0
	var firstFailure error
	for i, err := range errs {
		var recoverable *llm.RecoverableToolError
		if errors.As(err, &recoverable) {
			return "", err
		}
		if err == nil {
			continue
		}
		failed++
		if firstFailure == nil {
			firstFailure = err
		}
		log.Printf("gather: call %d failed: %v", i, err)
		if i < len(queries) {
			out.Notes = append(out.Notes, fmt.Sprintf("search failed for queries[%d]", i))
		} else {
			out.Notes = append(out.Notes, "semantic search failed; results are lexical only")
		}
	}
	calls := len(queries)
	if semanticArgs != nil {
		calls++
	}
	if failed == calls {
		return "", firstFailure
	}

	pool := map[string]*archiveGatherCandidate{}
	var order []string
	add := func(key string, item archiveGatherItem, foundBy string, rank int) *archiveGatherCandidate {
		candidate, ok := pool[key]
		if !ok {
			candidate = &archiveGatherCandidate{item: item, rank: rank}
			candidate.item.FoundBy = nil
			pool[key] = candidate
			order = append(order, key)
		}
		if !containsString(candidate.item.FoundBy, foundBy) {
			candidate.item.FoundBy = append(candidate.item.FoundBy, foundBy)
			candidate.hits++
		}
		if rank < candidate.rank {
			candidate.rank = rank
		}
		return candidate
	}
	for i, found := range searchOutputs {
		if found == nil {
			continue
		}
		if found.Error != "" {
			out.Notes = append(out.Notes, fmt.Sprintf("search failed for queries[%d]", i))
			continue
		}
		for rank, r := range found.Results {
			candidate := add(r.Type+":"+r.UID, archiveGatherItem{
				Type: r.Type, UID: r.UID, Title: r.Title, ContentType: r.ContentType, Date: r.Date, URL: r.URL,
				Collections: r.Collections, Lecturers: r.Lecturers, Text: truncateRunes(r.Text, archiveGatherTextRunes),
			}, strconv.Itoa(i), rank)
			for _, h := range r.Highlights {
				if len(candidate.item.Highlights) >= archiveGatherHighlights {
					break
				}
				if h = truncateRunes(h, archiveGatherHighlightRunes); !containsString(candidate.item.Highlights, h) {
					candidate.item.Highlights = append(candidate.item.Highlights, h)
				}
			}
		}
	}
	if semanticOutput != nil {
		if semanticOutput.Error != "" {
			out.Notes = append(out.Notes, "semantic search is unavailable now; results are lexical only")
		}
		for rank, r := range semanticOutput.Results {
			candidate := add(r.Type+":"+r.UID, archiveGatherItem{
				Type: r.Type, UID: r.UID, Title: r.Title, ContentType: r.ContentType, Date: r.Date, URL: r.URL,
				Collections: r.Collections, Lecturers: r.Lecturers,
			}, archiveGatherSemanticFoundBy, rank)
			passage := r.Passage
			candidate.item.Passage = &passage
			candidate.evidence = passage.Text
		}
	}
	out.TotalCandidates = len(order)
	candidates := make([]*archiveGatherCandidate, 0, len(order))
	for _, key := range order {
		candidates = append(candidates, pool[key])
	}

	tieBreakersStarted := time.Now()
	err := t.scoreTieBreakers(ctx, candidates, args.Language)
	llm.StageSince(ctx, "gather.tiebreakers_sql", tieBreakersStarted)
	if err != nil {
		return "", err
	}
	// Lexical order: found by more wordings, higher in a list, then the tie-breakers.
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.hits != b.hits {
			return a.hits > b.hits
		}
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		return a.score > b.score
	})
	out.Ranking = "lexical"
	if t.embedSimilarity(ctx, args.Query, candidates) {
		out.Ranking = "similarity"
		sort.SliceStable(candidates, func(i, j int) bool {
			a, b := candidates[i], candidates[j]
			if a.scored != b.scored {
				return a.scored
			}
			if a.scored && a.semantic != b.semantic {
				return a.semantic > b.semantic
			}
			return a.score > b.score
		})
	} else if t.embedder != nil && len(candidates) > 0 {
		out.Notes = append(out.Notes, "similarity ranking is unavailable now; ordered by the lexical matches")
	}
	for i, candidate := range candidates {
		if i == size {
			break
		}
		if candidate.scored {
			similarity := roundScore(candidate.semantic)
			candidate.item.Similarity = &similarity
		}
		out.Results = append(out.Results, candidate.item)
	}
	return marshalToolResult(out)
}

func recoverArchiveGather(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("gather: panic: %v", r)
	}
}

// archiveGatherQueries are the query and its distinct alternatives, the query first.
func archiveGatherQueries(query string, alternatives []string) []string {
	var queries []string
	seen := map[string]bool{}
	for _, q := range append([]string{query}, alternatives...) {
		q = strings.Join(strings.Fields(q), " ")
		key := strings.ToLower(q)
		if q == "" || seen[key] {
			continue
		}
		seen[key] = true
		queries = append(queries, q)
	}
	if strings.TrimSpace(query) == "" {
		return nil
	}
	return queries
}

func (t *ArchiveGatherTool) runSearch(ctx context.Context, args archiveGatherArgs, query string) (*archiveSearchOutput, error) {
	raw, err := json.Marshal(archiveSearchArgs{
		Query: query, ResultTypes: args.ResultTypes, ContentTypes: args.ContentTypes, Sources: args.Sources,
		Persons: args.Persons, Tags: args.Tags, Collections: args.Collections, StartDate: args.StartDate,
		EndDate: args.EndDate, Language: args.Language, Size: archiveGatherPerQuery,
	})
	if err != nil {
		return nil, err
	}
	text, err := t.search.Execute(ctx, raw)
	if err != nil {
		return nil, reattributeArchiveGatherError(err)
	}
	var out archiveSearchOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, fmt.Errorf("gather: search output: %w", err)
	}
	return &out, nil
}

// semanticArgs builds the semantic_search call, or nil with a note when it cannot honor the filters.
func (t *ArchiveGatherTool) semanticArgs(args archiveGatherArgs) (*archiveSemanticSearchArgs, string) {
	if t.semantic == nil || (args.Semantic != nil && !*args.Semantic) {
		return nil, ""
	}
	skipped := "semantic search skipped: it cannot filter by sources, persons, tags, several collections or these result types"
	if len(args.Sources) > 0 || len(args.Persons) > 0 || len(args.Tags) > 0 || len(args.Collections) > 1 {
		return nil, skipped
	}
	semantic := &archiveSemanticSearchArgs{Query: args.Query, Language: args.Language, StartDate: args.StartDate, EndDate: args.EndDate, Size: semanticSearchMaxSize}
	if len(args.Collections) == 1 {
		semantic.Collection = args.Collections[0]
	}
	contentTypes := args.ContentTypes
	if len(args.ResultTypes) > 0 {
		allowed := archiveSemanticTypesFor(args.ResultTypes)
		if len(allowed) == 0 {
			return nil, skipped
		}
		if len(contentTypes) == 0 {
			contentTypes = allowed
		} else {
			kept := []string{}
			for _, ct := range contentTypes {
				if containsString(allowed, ct) {
					kept = append(kept, ct)
				}
			}
			contentTypes = kept
			if len(kept) == 0 {
				return nil, skipped
			}
		}
	}
	for _, ct := range contentTypes {
		if containsString(archiveSemanticContentTypes, ct) {
			semantic.ContentTypes = append(semantic.ContentTypes, ct)
		}
	}
	if len(contentTypes) > 0 && len(semantic.ContentTypes) == 0 {
		return nil, "semantic search skipped: these content types are not in the semantic index"
	}
	return semantic, ""
}

// archiveSemanticTypesFor is the semantic index's content types of these search result types: content units are
// everything but sources, blog posts and tweets (each its own result type); collections and tags are not indexed.
func archiveSemanticTypesFor(resultTypes []string) []string {
	ret := []string{}
	for _, ct := range archiveSemanticContentTypes {
		rt := archiveResultTypeContentUnit
		switch ct {
		case consts.CT_SOURCE:
			rt = archiveResultTypeSource
		case consts.CT_BLOG_POST:
			rt = archiveResultTypeBlogPost
		case consts.SCT_TWEET:
			rt = archiveResultTypeTweet
		}
		if containsString(resultTypes, rt) {
			ret = append(ret, ct)
		}
	}
	return ret
}

func (t *ArchiveGatherTool) runSemantic(ctx context.Context, args *archiveSemanticSearchArgs) (*archiveSemanticOutput, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	text, err := t.semantic.Execute(ctx, raw)
	if err != nil {
		return nil, reattributeArchiveGatherError(err)
	}
	var out archiveSemanticOutput
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, fmt.Errorf("gather: semantic_search output: %w", err)
	}
	return &out, nil
}

// reattributeArchiveGatherError names gather in an argument mistake found by search or semantic_search.
func reattributeArchiveGatherError(err error) error {
	var recoverable *llm.RecoverableToolError
	if errors.As(err, &recoverable) {
		return llm.NewRecoverableToolError(archiveGatherToolName, recoverable.Message, recoverable.Guidance)
	}
	return err
}

// archiveGatherFeatures are what the tie-breakers need beyond the search outputs.
type archiveGatherFeatures struct {
	OriginalLanguage map[string]string // unit uid → language
	BaalSulamArticle map[string]bool   // source uid
	ConnectingSource map[string]bool   // source uid
}

func (t *ArchiveGatherTool) scoreTieBreakers(ctx context.Context, candidates []*archiveGatherCandidate, language string) error {
	var units, sources []string
	for _, c := range candidates {
		switch c.item.Type {
		case archiveResultTypeContentUnit:
			units = append(units, c.item.UID)
		case archiveResultTypeSource:
			sources = append(sources, c.item.UID)
		}
	}
	features := archiveGatherFeatures{}
	if t.features != nil && (len(units) > 0 || len(sources) > 0) {
		var err error
		if features, err = t.features(ctx, units, sources); err != nil {
			return err
		}
	}
	for _, c := range candidates {
		result := llm.ReasoningSearchResult{
			MDBUID: c.item.UID, Title: c.item.Title, ContentType: c.item.ContentType, Date: c.item.Date,
			OriginalLanguage: features.OriginalLanguage[c.item.UID],
			BaalSulamArticle: c.item.Type == archiveResultTypeSource && features.BaalSulamArticle[c.item.UID],
			ConnectingSource: c.item.Type == archiveResultTypeSource && features.ConnectingSource[c.item.UID],
		}
		for _, collection := range c.item.Collections {
			if collection.UID == consts.PROGRAM_COLLECTION_EL_MUNDO {
				result.CollectionUID = collection.UID
			}
		}
		if c.evidence != "" {
			result.LookupEvidence = []llm.ReasoningSearchResultEvidence{{ToolName: semanticSearchToolName, Content: c.evidence}}
		}
		c.score = llm.CandidateSortScore(result, language)
	}
	return nil
}

// embedSimilarity scores the first archiveGatherEmbedPool candidates by the embedding similarity of the query and
// their text (llm.CandidateSemanticText); false when not scored.
func (t *ArchiveGatherTool) embedSimilarity(ctx context.Context, query string, candidates []*archiveGatherCandidate) bool {
	if t.embedder == nil || len(candidates) == 0 {
		return false
	}
	texts := []string{strings.TrimSpace(query)}
	var scored []*archiveGatherCandidate
	for _, c := range candidates {
		if len(scored) == archiveGatherEmbedPool {
			break
		}
		result := llm.ReasoningSearchResult{Title: c.item.Title}
		if c.evidence != "" {
			result.LookupEvidence = []llm.ReasoningSearchResultEvidence{{Content: c.evidence}}
		}
		for _, h := range c.item.Highlights {
			result.Highlights = append(result.Highlights, llm.ReasoningSearchHighlight{Text: h})
		}
		if c.item.Text != "" && len(result.Highlights) == 0 {
			result.Highlights = []llm.ReasoningSearchHighlight{{Text: c.item.Text}}
		}
		if text := llm.CandidateSemanticText(result); text != "" {
			texts = append(texts, text)
			scored = append(scored, c)
		}
	}
	if len(scored) == 0 {
		return false
	}
	started := time.Now()
	vectors, _, err := t.embedder.Embed(ctx, texts)
	llm.StageSince(ctx, fmt.Sprintf("gather.embed_%d", len(texts)), started)
	if err != nil || len(vectors) != len(texts) {
		if ctx.Err() == nil {
			llm.LogIfDeb(ctx, "gather: embeddings failed: %v", err)
		}
		return false
	}
	for i, c := range scored {
		c.semantic = llm.CosineSimilarity(vectors[0], vectors[i+1])
		c.scored = true
	}
	return true
}

func loadArchiveGatherFeatures(ctx context.Context, db *sql.DB, unitUIDs, sourceUIDs []string) (archiveGatherFeatures, error) {
	features := archiveGatherFeatures{OriginalLanguage: map[string]string{}, BaalSulamArticle: map[string]bool{}, ConnectingSource: map[string]bool{}}
	if db == nil {
		return features, nil
	}
	if len(unitUIDs) > 0 {
		rows, err := db.QueryContext(ctx, `SELECT uid, COALESCE(properties->>'original_language', '') FROM content_units WHERE uid = ANY($1)`, pq.Array(unitUIDs))
		if err != nil {
			return features, fmt.Errorf("gather: unit languages: %w", err)
		}
		for rows.Next() {
			var uid, language string
			if err := rows.Scan(&uid, &language); err != nil {
				rows.Close()
				return features, fmt.Errorf("gather: unit languages: %w", err)
			}
			features.OriginalLanguage[uid] = language
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return features, fmt.Errorf("gather: unit languages: %w", err)
		}
	}
	if len(sourceUIDs) > 0 {
		rows, err := db.QueryContext(ctx, `
WITH RECURSIVE chain AS (
  SELECT s.uid AS leaf, s.uid, s.parent_id FROM sources s WHERE s.uid = ANY($1)
  UNION ALL
  SELECT chain.leaf, p.uid, p.parent_id FROM sources p JOIN chain ON p.id = chain.parent_id
)
SELECT leaf, bool_or(uid = $2), bool_or(uid = $3) FROM chain GROUP BY leaf`, pq.Array(sourceUIDs), consts.SRC_ARTICLES_BAAL_SULAM, consts.SRC_CONNECTING_TO_THE_SOURCE)
		if err != nil {
			return features, fmt.Errorf("gather: source ancestors: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var leaf string
			var baalSulam, connecting bool
			if err := rows.Scan(&leaf, &baalSulam, &connecting); err != nil {
				return features, fmt.Errorf("gather: source ancestors: %w", err)
			}
			features.BaalSulamArticle[leaf] = baalSulam
			features.ConnectingSource[leaf] = connecting
		}
		if err := rows.Err(); err != nil {
			return features, fmt.Errorf("gather: source ancestors: %w", err)
		}
	}
	return features, nil
}
