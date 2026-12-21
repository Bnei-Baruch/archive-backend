package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gopkg.in/olivere/elastic.v6"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/es"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

const (
	archiveSearchToolName         = "search"
	archiveSearchMaxHighlights    = 3
	archiveSearchMaxHighlightLen  = 400
	archiveBlogPostIDPrefix       = "post:"
	archiveTweetIDPrefix          = "tweet:"
	archiveResultTypeContentUnit  = "content_unit"
	archiveResultTypeSource       = "source"
	archiveResultTypeCollection   = "collection"
	archiveResultTypeTag          = "tag"
	archiveResultTypeBlogPost     = "blog_post"
	archiveResultTypeTweet        = "tweet"
	archiveSearchSortNewest       = "newest"
	archiveSearchSortOldest       = "oldest"
	archiveSearchSortRelevance    = "relevance"
	archiveSearchDateLayout       = "2006-01-02"
	archiveSearchHighlightTagsExp = `</?em>`
)

// archiveResultTypes maps public result type names to Elasticsearch result types, in display order.
var archiveResultTypes = []struct{ Public, ES string }{
	{archiveResultTypeContentUnit, consts.ES_RESULT_TYPE_UNITS},
	{archiveResultTypeSource, consts.ES_RESULT_TYPE_SOURCES},
	{archiveResultTypeCollection, consts.ES_RESULT_TYPE_COLLECTIONS},
	{archiveResultTypeTag, consts.ES_RESULT_TYPE_TAGS},
	{archiveResultTypeBlogPost, consts.ES_RESULT_TYPE_BLOG_POSTS},
	{archiveResultTypeTweet, consts.ES_RESULT_TYPE_TWEETS},
}

// archiveUnitContentTypes are the unit content types accepted by the content_types filter.
var archiveUnitContentTypes = []string{
	consts.CT_LESSON_PART, consts.CT_FULL_LESSON, consts.CT_VIRTUAL_LESSON, consts.CT_WOMEN_LESSON, consts.CT_LECTURE,
	consts.CT_CHILDREN_LESSON, consts.CT_VIDEO_PROGRAM_CHAPTER, consts.CT_CLIP, consts.CT_EVENT_PART,
	consts.CT_FRIENDS_GATHERING, consts.CT_MEAL, consts.CT_ARTICLE, consts.CT_PUBLICATION, consts.CT_BLOG_POST,
	consts.CT_SONG, consts.CT_BOOK, consts.CT_LIKUTIM, consts.CT_KITEI_MAKOR, consts.CT_KTAIM_NIVCHARIM,
	consts.CT_RESEARCH_MATERIAL, consts.CT_SOURCE, "LESSONS_SERIES", "R_TWEET",
}

var archiveSearchHighlightTags = regexp.MustCompile(archiveSearchHighlightTagsExp)

// ArchiveSearchEngineFactory builds a search engine that searches the given Elasticsearch result types.
type ArchiveSearchEngineFactory func(resultTypes []string) (ElasticsearchSearchEngine, error)

// ArchiveSearchTool is the public archive search for external agents (MCP): typed filters, every result type of
// the index, results resolved against MDB (public only) with titles, dates, and site links.
type ArchiveSearchTool struct {
	db                  *sql.DB
	newEngine           ArchiveSearchEngineFactory
	timeoutForHighlight time.Duration
	links               SiteLinks
}

func NewArchiveSearchTool(db *sql.DB, newEngine ArchiveSearchEngineFactory, timeoutForHighlight time.Duration, links SiteLinks) *ArchiveSearchTool {
	return &ArchiveSearchTool{db: db, newEngine: newEngine, timeoutForHighlight: timeoutForHighlight, links: links}
}

type archiveSearchArgs struct {
	Query        string   `json:"query"`
	ExactPhrase  bool     `json:"exact_phrase"`
	ResultTypes  []string `json:"result_types"`
	ContentTypes []string `json:"content_types"`
	Sources      []string `json:"sources"`
	Persons      []string `json:"persons"`
	Tags         []string `json:"tags"`
	Collections  []string `json:"collections"`
	StartDate    string   `json:"start_date"`
	EndDate      string   `json:"end_date"`
	Language     string   `json:"language"`
	SortBy       string   `json:"sort_by"`
	Cursor       string   `json:"cursor"`
	Size         int      `json:"size"`
}

type archiveRef struct {
	UID         string `json:"uid"`
	Title       string `json:"title,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Date        string `json:"date,omitempty"`
	URL         string `json:"url,omitempty"`
}

type archiveSearchItem struct {
	Type        string                        `json:"type"`
	UID         string                        `json:"uid"`
	Title       string                        `json:"title,omitempty"`
	ContentType string                        `json:"content_type,omitempty"`
	Date        string                        `json:"date,omitempty"`
	Language    string                        `json:"language,omitempty"`
	URL         string                        `json:"url,omitempty"`
	Text        string                        `json:"text,omitempty"`
	Highlights  []string                      `json:"highlights,omitempty"`
	Collections []archiveRef                  `json:"collections,omitempty"`
	Lecturers   []llm.ReasoningSearchLecturer `json:"lecturers,omitempty"`
}

type archiveSearchOutput struct {
	Total          int64               `json:"total"`
	Results        []archiveSearchItem `json:"results"`
	NextCursor     string              `json:"next_cursor,omitempty"`
	TypoSuggestion string              `json:"typo_suggestion,omitempty"`
	Error          string              `json:"error,omitempty"`
	RetrySuggested bool                `json:"retry_suggested,omitempty"`
	Guidance       string              `json:"guidance,omitempty"`
}

func (t *ArchiveSearchTool) Definition() llm.ReasoningToolDefinition {
	resultTypes := make([]string, 0, len(archiveResultTypes))
	for _, rt := range archiveResultTypes {
		resultTypes = append(resultTypes, rt.Public)
	}
	stringArray := func(description string, enum []string) map[string]interface{} {
		items := map[string]interface{}{"type": "string"}
		if enum != nil {
			items["enum"] = enum
		}
		return map[string]interface{}{"type": "array", "description": description, "items": items}
	}
	return llm.ReasoningToolDefinition{
		Name:  archiveSearchToolName,
		Title: "Search the archive",
		Description: "Full-text search of the Kabbalah Media archive (lessons, programs, events, library texts, articles, " +
			"blog posts, tweets, collections, topics). Lexical: best for exact quotes, names, titles, terms; run several " +
			"wordings and languages (Hebrew is the original language of most content). Every result has a type, a uid " +
			"usable with the other tools, and a url of its page.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query": map[string]interface{}{
					"type":        "string",
					"description": "Search text. Optional when filters are given.",
				},
				"exact_phrase": map[string]interface{}{
					"type":        "boolean",
					"description": "Match the whole query as one exact phrase.",
				},
				"result_types": stringArray("Only these result types. Default: all.", resultTypes),
				"content_types": stringArray("Only content of these types, e.g. LESSON_PART (part of a daily lesson), "+
					"LECTURE, WOMEN_LESSON, VIRTUAL_LESSON, LESSONS_SERIES, VIDEO_PROGRAM_CHAPTER (TV program), CLIP, "+
					"EVENT_PART (convention item), FRIENDS_GATHERING, MEAL, ARTICLE, SOURCE (library text), LIKUTIM "+
					"(selected excerpts), BLOG_POST, R_TWEET.", archiveUnitContentTypes),
				"sources": stringArray("Only content related to these library sources (source uids from browse results "+
					"or search; a book uid covers its chapters). Author codes: bs (Baal HaSulam), rb (Rabash), ar (Ari), "+
					"rh (Rashbi).", nil),
				"persons": stringArray("Only media by these speakers: abcdefgh (Dr. Michael Laitman), KxApZ4pI (Rabash, "+
					"original recordings).", nil),
				"tags":        stringArray("Only content with these topic uids (from tag results).", nil),
				"collections": stringArray("Only content of these collection uids (from collection results or a unit's collections).", nil),
				"start_date": map[string]interface{}{
					"type":        "string",
					"description": "From this date, yyyy-mm-dd, inclusive.",
				},
				"end_date": map[string]interface{}{
					"type":        "string",
					"description": "Until this date, yyyy-mm-dd, inclusive.",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Preferred language (he, en, ru, es, de, ua, it, fr, tr, pt, ...): ranks content in it first, and sets the language of titles and links. Results in other languages can still appear.",
				},
				"sort_by": map[string]interface{}{
					"type":        "string",
					"enum":        []string{archiveSearchSortRelevance, archiveSearchSortNewest, archiveSearchSortOldest},
					"description": "Default relevance. newest/oldest omit collections.",
				},
				"cursor": map[string]interface{}{
					"type":        "string",
					"description": "next_cursor of the previous page, to get the next page of the same search.",
				},
				"size": map[string]interface{}{
					"type":        "integer",
					"minimum":     1,
					"maximum":     elasticsearchSearchMaxPageSize,
					"description": fmt.Sprintf("Results per page, default and maximum %d.", elasticsearchSearchMaxPageSize),
				},
			},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveSearchTool) UsageExplanation() string {
	return t.Definition().Description
}

func (t *ArchiveSearchTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	args := archiveSearchArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(archiveSearchToolName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call search with an object, for example {"query":"אהבת חברים","language":"he"}.`)
	}
	esArgs, resultTypes, err := t.elasticsearchArgs(args)
	if err != nil {
		return "", err
	}
	if t.newEngine == nil {
		return "", fmt.Errorf("search: engine factory is nil")
	}
	engine, err := t.newEngine(resultTypes)
	if err != nil {
		return "", fmt.Errorf("search: failed to build engine: %w", err)
	}
	if engine == nil {
		return "", fmt.Errorf("search: engine factory returned nil")
	}
	core := &ElasticsearchSearchTool{db: t.db, engine: engine, timeoutForHighlight: t.timeoutForHighlight}
	found, err := core.run(ctx, engine, esArgs)
	if err != nil {
		return "", err
	}
	output := archiveSearchOutput{Results: []archiveSearchItem{}}
	if found.Error != "" {
		// The engine error itself stays in the logs: it can carry Elasticsearch internals.
		llm.LogIfDeb(ctx, "search: elasticsearch failure: %s", found.Error)
		output.Error = "search_failed"
		output.RetrySuggested = true
		output.Guidance = "The search failed. Try again, or try a simpler query or fewer filters."
		return marshalToolResult(output)
	}
	if found.Result != nil {
		output.TypoSuggestion = found.Result.TypoSuggest.String
	}
	if found.Result == nil || found.Result.SearchResult == nil || found.Result.SearchResult.Hits == nil {
		return marshalToolResult(output)
	}
	hits := found.Result.SearchResult.Hits
	output.Total = hits.TotalHits
	if int64(found.From+found.Size) < hits.TotalHits && len(hits.Hits) > 0 {
		output.NextCursor = strconv.Itoa(found.From + found.Size)
	}
	allowed := map[string]bool{}
	for _, rt := range archiveResultTypes {
		for _, esType := range resultTypes {
			if rt.ES == esType {
				allowed[rt.Public] = true
			}
		}
	}
	items := collectArchiveSearchItems(hits.Hits, allowed)
	language := strings.TrimSpace(args.Language)
	if language == "" {
		// The language the engine searched in, detected from the query.
		language = found.Result.Language
	}
	lecturers := found.LecturersByUID
	if !strings.EqualFold(language, args.Language) {
		lecturers = nil
	}
	resolveStarted := time.Now()
	output.Results, err = t.resolve(ctx, items, lecturers, language)
	llm.StageSince(ctx, "search.metadata_sql", resolveStarted)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	return marshalToolResult(output)
}

// elasticsearchArgs validates the typed arguments and converts them to the reasoning search arguments.
func (t *ArchiveSearchTool) elasticsearchArgs(args archiveSearchArgs) (elasticsearchSearchToolArgs, []string, error) {
	recoverable := func(message, guidance string) (elasticsearchSearchToolArgs, []string, error) {
		return elasticsearchSearchToolArgs{}, nil, llm.NewRecoverableToolError(archiveSearchToolName, message, guidance)
	}
	resultTypes := []string{}
	for _, raw := range args.ResultTypes {
		name := strings.ToLower(strings.TrimSpace(raw))
		found := false
		for _, rt := range archiveResultTypes {
			if rt.Public == name {
				resultTypes = appendUniqueStrings(resultTypes, rt.ES)
				found = true
			}
		}
		if !found {
			return recoverable(fmt.Sprintf("unknown result type %q", raw), "Use content_unit, source, collection, tag, blog_post, or tweet.")
		}
	}
	if len(resultTypes) == 0 {
		for _, rt := range archiveResultTypes {
			resultTypes = append(resultTypes, rt.ES)
		}
	}

	filters := map[string][]string{}
	addFilter := func(name string, values []string) {
		for _, value := range values {
			if value = strings.TrimSpace(value); value != "" {
				filters[name] = appendUniqueStrings(filters[name], value)
			}
		}
	}
	for _, contentType := range args.ContentTypes {
		contentType = strings.ToUpper(strings.TrimSpace(contentType))
		known := false
		for _, allowed := range archiveUnitContentTypes {
			known = known || allowed == contentType
		}
		if !known {
			return recoverable(fmt.Sprintf("unknown content type %q", contentType), "Use content type names from the content_types parameter description.")
		}
		addFilter(consts.FILTER_CONTENT_TYPE, []string{contentType})
	}
	addFilter(consts.FILTER_SOURCE, args.Sources)
	addFilter(consts.FILTER_PERSON, args.Persons)
	addFilter(consts.FILTER_TAG, args.Tags)
	addFilter(consts.FILTER_COLLECTION, args.Collections)
	for _, date := range []struct{ name, value string }{{consts.FILTER_START_DATE, args.StartDate}, {consts.FILTER_END_DATE, args.EndDate}} {
		value := strings.TrimSpace(date.value)
		if value == "" {
			continue
		}
		if _, err := time.Parse(archiveSearchDateLayout, value); err != nil {
			return recoverable(fmt.Sprintf("%s must be a date yyyy-mm-dd, got %q", date.name, value), "Pass dates as yyyy-mm-dd, for example 2020-03-15.")
		}
		addFilter(date.name, []string{value})
	}
	// Posts and tweets alone: their content type filter keeps grammar intents (sources, topics) off the page.
	if len(args.ContentTypes) == 0 {
		postTypes := []string{}
		for _, esType := range resultTypes {
			switch esType {
			case consts.ES_RESULT_TYPE_BLOG_POSTS:
				postTypes = append(postTypes, consts.CT_BLOG_POST)
			case consts.ES_RESULT_TYPE_TWEETS:
				postTypes = append(postTypes, "R_TWEET")
			}
		}
		if len(postTypes) == len(resultTypes) {
			addFilter(consts.FILTER_CONTENT_TYPE, postTypes)
		}
	}
	if strings.TrimSpace(args.Query) == "" && len(filters) == 0 {
		return recoverable("either query or filters must be given", "Pass a query, filters, or both.")
	}
	encodedFilters, err := json.Marshal(filters)
	if err != nil {
		return elasticsearchSearchToolArgs{}, nil, err
	}

	sortBy := ""
	switch strings.ToLower(strings.TrimSpace(args.SortBy)) {
	case "", archiveSearchSortRelevance:
		if strings.TrimSpace(args.Query) != "" {
			sortBy = consts.SORT_BY_RELEVANCE
		}
	case archiveSearchSortNewest:
		sortBy = consts.SORT_BY_NEWER_TO_OLDER
	case archiveSearchSortOldest:
		sortBy = consts.SORT_BY_OLDER_TO_NEWER
	default:
		return recoverable(fmt.Sprintf("unknown sort_by %q", args.SortBy), "Use relevance, newest, or oldest.")
	}

	from := 0
	if cursor := strings.TrimSpace(args.Cursor); cursor != "" {
		parsed, err := strconv.Atoi(cursor)
		if err != nil || parsed < 0 {
			return recoverable("invalid cursor", "Pass next_cursor exactly as the previous page returned it, or omit cursor for the first page.")
		}
		from = parsed
	}
	return elasticsearchSearchToolArgs{
		Query:        args.Query,
		Filters:      encodedFilters,
		Language:     args.Language,
		SortBy:       sortBy,
		From:         from,
		Size:         args.Size,
		ExactPhrase:  args.ExactPhrase,
		languageHint: true,
	}, resultTypes, nil
}

// archiveSearchHit is one result before it is resolved against MDB.
type archiveSearchHit struct {
	item     archiveSearchItem
	esTitle  string
	esDate   string
	esSource string // Elasticsearch mdb_uid
}

// collectArchiveSearchItems flattens the engine hits into results: plain results by result type, intents as the
// source or topic they name, the tweets of a grouped tweets hit, and a holiday landing page as its tag. Other
// landing pages are navigation of the site and are skipped. Duplicates keep their first (best) position.
func collectArchiveSearchItems(hits []*elastic.SearchHit, allowed map[string]bool) []archiveSearchHit {
	ret := []archiveSearchHit{}
	seen := map[string]bool{}
	add := func(hit archiveSearchHit) {
		key := hit.item.Type + "|" + hit.item.UID
		if hit.item.UID == "" || seen[key] || !allowed[hit.item.Type] {
			return
		}
		seen[key] = true
		ret = append(ret, hit)
	}
	for _, hit := range hits {
		if hit == nil || hit.Source == nil {
			continue
		}
		switch hit.Type {
		case consts.SEARCH_RESULT_TWEETS_MANY:
			var tweets []*elastic.SearchHit
			if json.Unmarshal(*hit.Source, &tweets) != nil {
				continue
			}
			for _, tweet := range tweets {
				if parsed, ok := parseArchiveSearchResultHit(tweet); ok {
					add(parsed)
				}
			}
		case consts.GRAMMAR_TYPE_LANDING_PAGE:
			var page struct {
				LandingPage  string `json:"landing_page"`
				FilterValues []struct {
					Name  string `json:"name"`
					Value string `json:"value"`
				} `json:"filter_values"`
			}
			if json.Unmarshal(*hit.Source, &page) != nil || page.LandingPage != consts.GRAMMAR_INTENT_LANDING_PAGE_HOLIDAYS {
				continue
			}
			for _, value := range page.FilterValues {
				if value.Value != "" {
					add(archiveSearchHit{item: archiveSearchItem{Type: archiveResultTypeTag, UID: value.Value}})
				}
			}
		default:
			// Plain results, and intents: a source or a topic the query names (index intent-source, intent-tag).
			if hit.Type != "result" && !strings.HasPrefix(hit.Index, "intent-") {
				continue
			}
			if parsed, ok := parseArchiveSearchResultHit(hit); ok {
				add(parsed)
			}
		}
	}
	return ret
}

func parseArchiveSearchResultHit(hit *elastic.SearchHit) (archiveSearchHit, bool) {
	if hit == nil || hit.Source == nil {
		return archiveSearchHit{}, false
	}
	var src es.Result
	if json.Unmarshal(*hit.Source, &src) != nil {
		return archiveSearchHit{}, false
	}
	uid := strings.TrimSpace(src.MDB_UID)
	if uid == "" {
		return archiveSearchHit{}, false
	}
	parsed := archiveSearchHit{esTitle: strings.TrimSpace(src.Title), esSource: uid}
	if src.EffectiveDate != nil && !src.EffectiveDate.Time.IsZero() {
		parsed.esDate = src.EffectiveDate.Time.Format(archiveSearchDateLayout)
	}
	parsed.item.Language = elasticsearchIndexLanguage(hit.Index)
	parsed.item.Highlights = archiveSearchHighlights(hit.Highlight)
	switch src.ResultType {
	case consts.ES_RESULT_TYPE_UNITS:
		parsed.item.Type, parsed.item.UID = archiveResultTypeContentUnit, uid
	case consts.ES_RESULT_TYPE_SOURCES:
		parsed.item.Type, parsed.item.UID = archiveResultTypeSource, uid
	case consts.ES_RESULT_TYPE_COLLECTIONS:
		parsed.item.Type, parsed.item.UID = archiveResultTypeCollection, uid
	case consts.ES_RESULT_TYPE_TAGS:
		parsed.item.Type, parsed.item.UID = archiveResultTypeTag, uid
	case consts.ES_RESULT_TYPE_BLOG_POSTS:
		parsed.item.Type, parsed.item.UID = archiveResultTypeBlogPost, archiveBlogPostIDPrefix+uid
	case consts.ES_RESULT_TYPE_TWEETS:
		parsed.item.Type, parsed.item.UID = archiveResultTypeTweet, archiveTweetIDPrefix+uid
	default:
		return archiveSearchHit{}, false
	}
	return parsed, true
}

// elasticsearchIndexLanguage reads the language from a results index name, e.g. prod_results_he_2026-04-24t13:41:02z.
func elasticsearchIndexLanguage(index string) string {
	const marker = "_results_"
	at := strings.Index(index, marker)
	if at < 0 {
		return ""
	}
	rest := index[at+len(marker):]
	if end := strings.Index(rest, "_"); end >= 0 {
		rest = rest[:end]
	}
	if len(rest) != 2 {
		return ""
	}
	return rest
}

// archiveSearchHighlights returns the matching fragments without markup, skipping title fields and repeats.
func archiveSearchHighlights(highlight elastic.SearchHitHighlight) []string {
	fields := make([]string, 0, len(highlight))
	for field := range highlight {
		if strings.HasPrefix(field, "title") || strings.HasPrefix(field, "full_title") {
			continue
		}
		fields = append(fields, field)
	}
	// Content fragments first; the field order of a map is not stable otherwise.
	sortStringsByPreference(fields, []string{"content", "description"})
	ret := []string{}
	seen := map[string]bool{}
	for _, field := range fields {
		for _, fragment := range highlight[field] {
			text := strings.TrimSpace(archiveSearchHighlightTags.ReplaceAllString(fragment, ""))
			if text == "" || seen[text] {
				continue
			}
			seen[text] = true
			if utf8.RuneCountInString(text) > archiveSearchMaxHighlightLen {
				text = string([]rune(text)[:archiveSearchMaxHighlightLen]) + "…"
			}
			ret = append(ret, text)
			if len(ret) == archiveSearchMaxHighlights {
				return ret
			}
		}
	}
	return ret
}

// sortStringsByPreference orders values by the first preferred prefix they start with, then alphabetically.
func sortStringsByPreference(values []string, preferred []string) {
	rank := func(value string) int {
		for i, prefix := range preferred {
			if strings.HasPrefix(value, prefix) {
				return i
			}
		}
		return len(preferred)
	}
	sort.Slice(values, func(i, j int) bool {
		if rank(values[i]) != rank(values[j]) {
			return rank(values[i]) < rank(values[j])
		}
		return values[i] < values[j]
	})
}

// resolve fills the results from MDB and drops the ones that are not public there.
func (t *ArchiveSearchTool) resolve(ctx context.Context, hits []archiveSearchHit, lecturers map[string][]llm.ReasoningSearchLecturer, language string) ([]archiveSearchItem, error) {
	language = normalizePostgreSQLToolLanguage(language)
	var unitUIDs, collectionUIDs, tagUIDs, tweetIDs []string
	var postKeys []archiveBlogPostKey
	for _, hit := range hits {
		switch hit.item.Type {
		case archiveResultTypeContentUnit:
			unitUIDs = append(unitUIDs, hit.esSource)
		case archiveResultTypeCollection:
			collectionUIDs = append(collectionUIDs, hit.esSource)
		case archiveResultTypeTag:
			tagUIDs = append(tagUIDs, hit.item.UID)
		case archiveResultTypeBlogPost:
			if key, ok := parseArchiveBlogPostID(hit.esSource); ok {
				postKeys = append(postKeys, key)
			}
		case archiveResultTypeTweet:
			tweetIDs = append(tweetIDs, hit.esSource)
		}
	}
	if len(hits) == 0 {
		return []archiveSearchItem{}, nil
	}
	if t.db == nil {
		return nil, fmt.Errorf("search: db is nil")
	}
	units, err := loadArchiveUnits(ctx, t.db, unitUIDs, language)
	if err != nil {
		return nil, err
	}
	unitIDs := make([]int64, 0, len(units))
	for _, unit := range units {
		unitIDs = append(unitIDs, unit.ID)
	}
	unitCollections, err := loadArchiveUnitCollections(ctx, t.db, unitIDs, language)
	if err != nil {
		return nil, err
	}
	collections, err := loadArchiveCollections(ctx, t.db, collectionUIDs, language)
	if err != nil {
		return nil, err
	}
	posts, err := loadArchiveBlogPosts(ctx, t.db, postKeys, false)
	if err != nil {
		return nil, err
	}
	tweets, err := loadArchiveTweets(ctx, t.db, tweetIDs)
	if err != nil {
		return nil, err
	}
	tagTitles, err := loadArchiveTagTitles(ctx, t.db, tagUIDs, language)
	if err != nil {
		return nil, err
	}
	if lecturers == nil && len(unitUIDs) > 0 {
		if lecturers, err = loadContentUnitLecturers(ctx, t.db, unitUIDs, language); err != nil {
			return nil, err
		}
	}

	ret := make([]archiveSearchItem, 0, len(hits))
	for _, hit := range hits {
		item := hit.item
		switch item.Type {
		case archiveResultTypeContentUnit:
			unit, ok := units[hit.esSource]
			if !ok {
				continue
			}
			item.ContentType = unit.ContentType
			item.Title = firstNonEmpty(unit.Title, hit.esTitle)
			item.Date = firstNonEmpty(dateOnly(unit.FilmDate), hit.esDate)
			item.Collections, item.URL = archiveUnitCollectionsAndURL(t.links, language, unit, unitCollections[unit.ID], "")
			item.Lecturers = lecturers[unit.UID]
		case archiveResultTypeCollection:
			collection, ok := collections[hit.esSource]
			if !ok {
				continue
			}
			item.ContentType = collection.ContentType
			item.Title = firstNonEmpty(collection.Title, hit.esTitle)
			item.Date = firstNonEmpty(dateOnly(collection.StartDate), dateOnly(collection.FilmDate), hit.esDate)
			item.URL = t.links.Collection(language, collection.UID, collection.ContentType)
		case archiveResultTypeSource:
			item.Title = hit.esTitle
			item.URL = t.links.Source(language, item.UID, item.Language)
		case archiveResultTypeTag:
			item.Title = firstNonEmpty(tagTitles[item.UID], hit.esTitle)
			item.URL = t.links.Tag(language, item.UID)
		case archiveResultTypeBlogPost:
			key, _ := parseArchiveBlogPostID(hit.esSource)
			post, ok := posts[key]
			if !ok {
				continue
			}
			item.Title = html.UnescapeString(firstNonEmpty(post.Title, hit.esTitle))
			item.Date = firstNonEmpty(post.PostedAt, hit.esDate)
			item.Language = firstNonEmpty(blogLanguage(post.BlogName), item.Language)
			item.URL = t.links.BlogPost(language, post.BlogName, post.WPID)
		case archiveResultTypeTweet:
			tweet, ok := tweets[hit.esSource]
			if !ok {
				continue
			}
			item.Text = html.UnescapeString(tweet.Text)
			item.Highlights = nil
			item.Date = firstNonEmpty(tweet.TweetAt, hit.esDate)
			item.Language = firstNonEmpty(tweetLanguage(tweet.UserID), item.Language)
			item.URL = t.links.Tweet(tweet.Username, tweet.TwitterID)
		}
		ret = append(ret, item)
	}
	return ret, nil
}

// archiveUnitCollectionsAndURL returns a unit's collections as references, and the unit page link.
func archiveUnitCollectionsAndURL(links SiteLinks, language string, unit archiveUnitMeta, collections []archiveCollectionMeta, contentLanguage string) ([]archiveRef, string) {
	refs := make([]archiveRef, 0, len(collections))
	linkCollections := make([]LinkCollection, 0, len(collections))
	for _, c := range collections {
		refs = append(refs, archiveRef{
			UID:         c.UID,
			Title:       c.Title,
			ContentType: c.ContentType,
			Date:        firstNonEmpty(dateOnly(c.FilmDate), dateOnly(c.StartDate)),
			URL:         links.Collection(language, c.UID, c.ContentType),
		})
		linkCollections = append(linkCollections, LinkCollection{UID: c.UID, ContentType: c.ContentType, StartDate: c.StartDate, EndDate: c.EndDate})
	}
	return refs, links.Unit(language, unit.UID, unit.ContentType, unit.FilmDate, linkCollections, contentLanguage)
}
