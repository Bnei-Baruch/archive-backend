package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

const archiveSemanticSearchPassageRunes = 700

// archiveSemanticContentTypes are the content types the vector index holds (vectorindex corpus), offered as the
// content_types filter.
var archiveSemanticContentTypes = []string{
	consts.CT_LESSON_PART, consts.CT_VIRTUAL_LESSON, consts.CT_WOMEN_LESSON, consts.CT_LECTURE, consts.CT_FULL_LESSON,
	consts.CT_EVENT_PART, consts.CT_FRIENDS_GATHERING, consts.CT_MEAL, consts.CT_VIDEO_PROGRAM_CHAPTER, consts.CT_CLIP,
	consts.CT_SOURCE, consts.CT_ARTICLE, consts.CT_RESEARCH_MATERIAL, consts.CT_LIKUTIM, consts.CT_KITEI_MAKOR,
	consts.CT_KTAIM_NIVCHARIM, consts.CT_BLOG_POST, consts.SCT_TWEET,
}

// ArchiveSemanticSearchTool is the public meaning-based search for external agents (MCP): the semantic_search core
// (embeddings + vector store, access re-checked in MDB) with site links and unit metadata instead of the reasoning
// session's candidate pool.
type ArchiveSemanticSearchTool struct {
	core     *SemanticSearchTool
	metadata archiveSemanticMetadataLoader
	links    SiteLinks
}

// archiveSemanticMetadataLoader loads the public units by uid with their collections (by unit id) and lecturers.
type archiveSemanticMetadataLoader func(ctx context.Context, uids []string, language string) (map[string]archiveUnitMeta, map[int64][]archiveCollectionMeta, map[string][]llm.ReasoningSearchLecturer, error)

func NewArchiveSemanticSearchTool(embedder SemanticSearchEmbedder, searcher SemanticSearchVectorSearcher, db *sql.DB, collection string, links SiteLinks) *ArchiveSemanticSearchTool {
	return &ArchiveSemanticSearchTool{
		core:     NewSemanticSearchTool(embedder, searcher, db, collection),
		metadata: sqlArchiveSemanticMetadata(db),
		links:    links,
	}
}

func sqlArchiveSemanticMetadata(db *sql.DB) archiveSemanticMetadataLoader {
	return func(ctx context.Context, uids []string, language string) (map[string]archiveUnitMeta, map[int64][]archiveCollectionMeta, map[string][]llm.ReasoningSearchLecturer, error) {
		if db == nil {
			return nil, nil, nil, fmt.Errorf("semantic_search: db is nil")
		}
		units, err := loadArchiveUnits(ctx, db, uids, language)
		if err != nil {
			return nil, nil, nil, err
		}
		ids := make([]int64, 0, len(units))
		for _, unit := range units {
			ids = append(ids, unit.ID)
		}
		collections, err := loadArchiveUnitCollections(ctx, db, ids, language)
		if err != nil {
			return nil, nil, nil, err
		}
		lecturers, err := loadContentUnitLecturers(ctx, db, uids, language)
		if err != nil {
			return nil, nil, nil, err
		}
		return units, collections, lecturers, nil
	}
}

type archiveSemanticSearchArgs struct {
	Query           string   `json:"query"`
	Language        string   `json:"language"`
	PassageLanguage string   `json:"passage_language"`
	ContentTypes    []string `json:"content_types"`
	Collection      string   `json:"collection"`
	StartDate       string   `json:"start_date"`
	EndDate         string   `json:"end_date"`
	Size            int      `json:"size"`
}

type archiveSemanticPassage struct {
	Text            string   `json:"text"`
	Language        string   `json:"language,omitempty"`
	Start           string   `json:"start,omitempty"`
	End             string   `json:"end,omitempty"`
	ChapterType     string   `json:"chapter_type,omitempty"`
	ChapterTitle    string   `json:"chapter_title,omitempty"`
	Context         string   `json:"context,omitempty"`
	Speakers        string   `json:"speakers,omitempty"`
	AnnotationKinds []string `json:"annotation_kinds,omitempty"`
	Replay          bool     `json:"replay,omitempty"`
	URL             string   `json:"url,omitempty"`
}

type archiveSemanticItem struct {
	Type        string                        `json:"type"`
	UID         string                        `json:"uid"`
	Title       string                        `json:"title,omitempty"`
	ContentType string                        `json:"content_type,omitempty"`
	Date        string                        `json:"date,omitempty"`
	URL         string                        `json:"url,omitempty"`
	Score       float64                       `json:"score"`
	Collections []archiveRef                  `json:"collections,omitempty"`
	Lecturers   []llm.ReasoningSearchLecturer `json:"lecturers,omitempty"`
	Passage     archiveSemanticPassage        `json:"passage"`
}

type archiveSemanticOutput struct {
	Results           []archiveSemanticItem `json:"results"`
	OmittedDuplicates int                   `json:"omitted_duplicates,omitempty"`
	Error             string                `json:"error,omitempty"`
	RetrySuggested    bool                  `json:"retry_suggested,omitempty"`
	Guidance          string                `json:"guidance,omitempty"`
}

func (t *ArchiveSemanticSearchTool) Definition() llm.ReasoningToolDefinition {
	stringArray := func(description string, enum []string) map[string]interface{} {
		items := map[string]interface{}{"type": "string"}
		if enum != nil {
			items["enum"] = enum
		}
		return map[string]interface{}{"type": "array", "description": description, "items": items}
	}
	return llm.ReasoningToolDefinition{
		Name:  semanticSearchToolName,
		Title: "Search the archive by meaning",
		Description: "Meaning-based (vector) search over passages of lesson transcripts, programs, library texts, " +
			"articles, blog posts and tweets. Finds passages that express an idea in other words and across languages: a question in Russian " +
			"or English finds Hebrew lessons. Returns content units, blog posts and tweets, best first, each with its best passage, the " +
			"passage's time in the recording when known, and links that open the unit page at that passage. The " +
			"search tool is better for exact quotes, names and titles; units without text are not indexed, and the " +
			"index can lag the archive by weeks.",
		Parameters: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"query": map[string]interface{}{
					"type":        "string",
					"description": "What to find, in natural language, in any language.",
				},
				"language": map[string]interface{}{
					"type":        "string",
					"description": "Language of titles and links (he, en, ru, es, de, ua, it, tr, pt, ...). Default: each passage's language.",
				},
				"passage_language": map[string]interface{}{
					"type":        "string",
					"description": "Only passages in this language (he, ru, en, es, de, ua, fr, it, tr, pt). Omit to search across languages; most lessons are in Hebrew, with translations of many of them.",
				},
				"content_types": stringArray("Only these content types: LESSON_PART (part of a daily lesson) and other "+
					"lessons, VIDEO_PROGRAM_CHAPTER (TV program), CLIP, EVENT_PART (convention item), SOURCE (library text), "+
					"ARTICLE, LIKUTIM / KITEI_MAKOR / KTAIM_NIVCHARIM (excerpt collections), BLOG_POST (Dr. Laitman's blog), "+
					"R_TWEET (his tweets).", archiveSemanticContentTypes),
				"collection": map[string]interface{}{
					"type":        "string",
					"description": "Only content of this collection uid (a daily lesson, convention, program, series).",
				},
				"start_date": map[string]interface{}{
					"type":        "string",
					"description": "From this date, yyyy-mm-dd, inclusive.",
				},
				"end_date": map[string]interface{}{
					"type":        "string",
					"description": "Until this date, yyyy-mm-dd, inclusive.",
				},
				"size": map[string]interface{}{
					"type":        "integer",
					"minimum":     1,
					"maximum":     semanticSearchMaxSize,
					"description": fmt.Sprintf("Content units to return, default %d, maximum %d.", semanticSearchDefaultSize, semanticSearchMaxSize),
				},
			},
			"required":             []string{"query"},
			"additionalProperties": false,
		},
	}
}

func (t *ArchiveSemanticSearchTool) UsageExplanation() string {
	return t.Definition().Description
}

func (t *ArchiveSemanticSearchTool) Execute(ctx context.Context, arguments json.RawMessage) (string, error) {
	args := archiveSemanticSearchArgs{}
	if err := json.Unmarshal(arguments, &args); err != nil {
		return "", llm.NewRecoverableToolError(semanticSearchToolName, fmt.Sprintf("arguments must be a valid JSON object: %v", err), `Call semantic_search with an object, for example {"query":"how to keep the connection with friends during a descent"}.`)
	}
	for _, contentType := range args.ContentTypes {
		if !containsString(archiveSemanticContentTypes, strings.ToUpper(strings.TrimSpace(contentType))) {
			return "", llm.NewRecoverableToolError(semanticSearchToolName, fmt.Sprintf("content type %q is not in the index", contentType), "Use the content types listed in the schema, or omit content_types.")
		}
	}
	found, err := t.core.run(ctx, semanticSearchToolArgs{
		Query:         args.Query,
		Language:      args.PassageLanguage,
		ContentTypes:  args.ContentTypes,
		CollectionUID: args.Collection,
		StartDate:     args.StartDate,
		EndDate:       args.EndDate,
		Size:          args.Size,
	})
	if err != nil {
		return "", err
	}
	output := archiveSemanticOutput{Results: []archiveSemanticItem{}, OmittedDuplicates: found.OmittedDuplicates}
	if found.Error != "" {
		output.Error = "semantic_search_unavailable"
		output.RetrySuggested = true
		output.Guidance = "Search by meaning is temporarily unavailable. Use the search tool meanwhile, or try again later."
		return marshalToolResult(output)
	}
	output.Results, err = t.resolve(ctx, found.Results, strings.TrimSpace(args.Language))
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	return marshalToolResult(output)
}

// resolve adds unit metadata (collections, lecturers) and links; units that stopped being public in between are
// dropped.
func (t *ArchiveSemanticSearchTool) resolve(ctx context.Context, units []semanticSearchToolUnit, language string) ([]archiveSemanticItem, error) {
	ret := []archiveSemanticItem{}
	if len(units) == 0 {
		return ret, nil
	}
	uids := make([]string, 0, len(units))
	for _, unit := range units {
		if unit.ResultType == "" {
			uids = append(uids, unit.MDBUID)
		}
	}
	started := time.Now()
	meta, collections, lecturers, err := t.metadata(ctx, uids, normalizePostgreSQLToolLanguage(language))
	llm.StageSince(ctx, "semantic.metadata_sql", started)
	if err != nil {
		return nil, err
	}
	for _, unit := range units {
		if len(unit.Passages) == 0 {
			continue
		}
		if unit.ResultType != "" { // a blog post or a tweet: the core checked it in MDB
			ret = append(ret, t.postItem(unit, language))
			continue
		}
		m, ok := meta[unit.MDBUID]
		if !ok {
			continue
		}
		best := unit.Passages[0]
		linkLanguage := firstNonEmpty(language, best.Language)
		item := archiveSemanticItem{
			Type:        archiveResultTypeContentUnit,
			UID:         unit.MDBUID,
			Title:       unit.Title, // the core's title is in the passage language; units get theirs below
			ContentType: unit.ContentType,
			Date:        unit.Date,
			Score:       math.Round(unit.Score*1000) / 1000,
			Lecturers:   lecturers[unit.MDBUID],
		}
		if unit.ContentType == consts.CT_SOURCE {
			// A SOURCE unit shares the uid of its library source.
			item.Type = archiveResultTypeSource
			item.URL = t.links.Source(linkLanguage, unit.MDBUID, best.Language)
		} else {
			item.Title = firstNonEmpty(m.Title, unit.Title)
			item.Collections, item.URL = archiveUnitCollectionsAndURL(t.links, linkLanguage, m, collections[m.ID], best.Language)
		}
		item.Passage = archiveSemanticPassage{
			Text:            truncateRunes(best.Text, archiveSemanticSearchPassageRunes),
			Language:        best.Language,
			ChapterType:     best.ChapterType,
			ChapterTitle:    best.SegmentTitle,
			Context:         best.Context,
			Speakers:        best.Speaker,
			AnnotationKinds: best.AnnotationKinds,
			Replay:          len(best.ReplayOf) > 0,
		}
		if best.StartSeconds != nil {
			item.Passage.Start = ClockTime(*best.StartSeconds)
			if best.EndSeconds != nil {
				item.Passage.End = ClockTime(*best.EndSeconds)
			}
		}
		// The passage text is full here (the core keeps it), so the highlighted words are its real first and last.
		item.Passage.URL = WithMediaTime(WithTextPlace(item.URL, unit.ContentType, best.Text), best.StartSeconds, best.EndSeconds)
		ret = append(ret, item)
	}
	return ret, nil
}

// postItem is a blog post or tweet result, with the ids, types and links of the search tool.
func (t *ArchiveSemanticSearchTool) postItem(unit semanticSearchToolUnit, language string) archiveSemanticItem {
	best := unit.Passages[0]
	item := archiveSemanticItem{
		Title:       unit.Title,
		ContentType: unit.ContentType,
		Date:        unit.Date,
		Score:       math.Round(unit.Score*1000) / 1000,
		Passage:     archiveSemanticPassage{Text: truncateRunes(best.Text, archiveSemanticSearchPassageRunes), Language: best.Language},
	}
	if unit.ResultType == consts.ES_RESULT_TYPE_TWEETS {
		item.Type, item.UID = archiveResultTypeTweet, archiveTweetIDPrefix+unit.MDBUID
		item.URL = t.links.Tweet(unit.TwitterUsername, unit.MDBUID)
	} else {
		item.Type, item.UID = archiveResultTypeBlogPost, archiveBlogPostIDPrefix+unit.MDBUID
		item.URL = t.links.BlogPost(firstNonEmpty(language, best.Language), unit.BlogName, unit.WPID)
	}
	item.Passage.URL = item.URL
	return item
}

func containsString(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

// newPublicSemanticSearch builds the public tool from the [vector] settings.
func newPublicSemanticSearch(cfg *llm.SemanticSearchConfig, embeddings *integration.EmbeddingClient, db *sql.DB, links SiteLinks) *ArchiveSemanticSearchTool {
	if embeddings == nil {
		embeddings = integration.NewEmbeddingClient(cfg.EmbeddingURL, cfg.EmbeddingAPIKey, cfg.EmbeddingModel, cfg.Timeout)
	}
	return NewArchiveSemanticSearchTool(embeddings, integration.NewQdrantClient(cfg.QdrantURL, cfg.QdrantAPIKey, cfg.Timeout), db, cfg.Collection, links)
}
