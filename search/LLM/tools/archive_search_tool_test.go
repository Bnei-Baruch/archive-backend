package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/olivere/elastic.v6"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/search"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

func archiveTestHit(hitType, index string, source interface{}, highlight elastic.SearchHitHighlight) *elastic.SearchHit {
	encoded, _ := json.Marshal(source)
	raw := json.RawMessage(encoded)
	return &elastic.SearchHit{Type: hitType, Index: index, Source: &raw, Highlight: highlight}
}

func allArchiveResultTypes() map[string]bool {
	allowed := map[string]bool{}
	for _, rt := range archiveResultTypes {
		allowed[rt.Public] = true
	}
	return allowed
}

func TestCollectArchiveSearchItems(t *testing.T) {
	tweets := []*elastic.SearchHit{
		archiveTestHit("result", "prod_results_en_x", map[string]interface{}{"result_type": "tweets", "mdb_uid": "111"}, nil),
		archiveTestHit("result", "prod_results_en_x", map[string]interface{}{"result_type": "tweets", "mdb_uid": "222"}, nil),
	}
	hits := []*elastic.SearchHit{
		archiveTestHit("landing-page", "grammar", map[string]interface{}{"landing_page": "holidays", "filter_values": []interface{}{map[string]interface{}{"name": "holidays", "value": "RWqjxgkj"}}}, nil),
		archiveTestHit("landing-page", "grammar", map[string]interface{}{"landing_page": "group_articles"}, nil),
		archiveTestHit("lessons", "intent-source", map[string]interface{}{"result_type": "sources", "mdb_uid": "src00001", "title": "Shamati"}, nil),
		archiveTestHit("programs", "intent-source", map[string]interface{}{"result_type": "sources", "mdb_uid": "src00001", "title": "Shamati"}, nil),
		archiveTestHit("result", "prod_results_he_2026-04-24t13:41:02z", map[string]interface{}{"result_type": "units", "mdb_uid": "unit0001", "title": "Lesson", "effective_date": "2014-07-18"},
			elastic.SearchHitHighlight{"title": {"<em>Lesson</em>"}, "content": {"the <em>match</em> here", "the <em>match</em> here"}}),
		archiveTestHit("result", "prod_results_he_x", map[string]interface{}{"result_type": "posts", "mdb_uid": "4-121874"}, nil),
		archiveTestHit(consts.SEARCH_RESULT_TWEETS_MANY, "", tweets, nil),
		archiveTestHit("result", "prod_results_he_x", map[string]interface{}{"result_type": "collections", "mdb_uid": "coll0001"}, nil),
		archiveTestHit("result", "prod_results_he_x", map[string]interface{}{"result_type": "unknown", "mdb_uid": "zzz"}, nil),
		archiveTestHit("lessons_series_by_source", "", map[string]interface{}{"result_type": "units", "mdb_uid": "series01"}, nil),
	}

	items := collectArchiveSearchItems(hits, allArchiveResultTypes())
	got := []string{}
	for _, item := range items {
		got = append(got, item.item.Type+":"+item.item.UID)
	}
	require.Equal(t, []string{
		"tag:RWqjxgkj",
		"source:src00001",
		"content_unit:unit0001",
		"blog_post:post:4-121874",
		"tweet:tweet:111",
		"tweet:tweet:222",
		"collection:coll0001",
	}, got)

	unit := items[2]
	require.Equal(t, "unit0001", unit.esSource)
	require.Equal(t, "2014-07-18", unit.esDate)
	require.Equal(t, "he", unit.item.Language)
	require.Equal(t, []string{"the match here"}, unit.item.Highlights)
	require.Equal(t, "4-121874", items[3].esSource)

	onlyTweets := collectArchiveSearchItems(hits, map[string]bool{archiveResultTypeTweet: true})
	require.Len(t, onlyTweets, 2)
}

func TestArchiveSearchArgs(t *testing.T) {
	tool := &ArchiveSearchTool{}

	esArgs, resultTypes, err := tool.elasticsearchArgs(archiveSearchArgs{
		Query:        "אהבת חברים",
		ContentTypes: []string{"lesson_part"},
		Sources:      []string{"qMUUn22b", " "},
		Persons:      []string{"abcdefgh"},
		StartDate:    "2020-01-01",
		SortBy:       "newest",
		Cursor:       "30",
		Size:         5,
		Language:     "he",
	})
	require.NoError(t, err)
	require.Len(t, resultTypes, len(archiveResultTypes))
	require.Equal(t, consts.SORT_BY_NEWER_TO_OLDER, esArgs.SortBy)
	require.Equal(t, 30, esArgs.From)
	require.Equal(t, 5, esArgs.Size)
	require.True(t, esArgs.languageHint)
	var filters map[string][]string
	require.NoError(t, json.Unmarshal(esArgs.Filters, &filters))
	require.Equal(t, map[string][]string{
		consts.FILTER_CONTENT_TYPE: {consts.CT_LESSON_PART},
		consts.FILTER_SOURCE:       {"qMUUn22b"},
		consts.FILTER_PERSON:       {"abcdefgh"},
		consts.FILTER_START_DATE:   {"2020-01-01"},
	}, filters)

	esArgs, resultTypes, err = tool.elasticsearchArgs(archiveSearchArgs{Query: "love", ResultTypes: []string{"tweet", "blog_post"}})
	require.NoError(t, err)
	require.Equal(t, []string{consts.ES_RESULT_TYPE_TWEETS, consts.ES_RESULT_TYPE_BLOG_POSTS}, resultTypes)
	filters = nil
	require.NoError(t, json.Unmarshal(esArgs.Filters, &filters))
	require.Equal(t, []string{"R_TWEET", consts.CT_BLOG_POST}, filters[consts.FILTER_CONTENT_TYPE], "posts and tweets alone are filtered by content type")
	require.Equal(t, consts.SORT_BY_RELEVANCE, esArgs.SortBy)

	esArgs, _, err = tool.elasticsearchArgs(archiveSearchArgs{Query: "love", ResultTypes: []string{"content_unit"}})
	require.NoError(t, err)
	filters = nil
	require.NoError(t, json.Unmarshal(esArgs.Filters, &filters))
	require.Empty(t, filters)

	for _, bad := range []archiveSearchArgs{
		{},
		{Query: "x", ResultTypes: []string{"video"}},
		{Query: "x", ContentTypes: []string{"NOPE"}},
		{Query: "x", StartDate: "15.03.2020"},
		{Query: "x", SortBy: "random"},
		{Query: "x", Cursor: "abc"},
	} {
		_, _, err := tool.elasticsearchArgs(bad)
		var recoverable *llm.RecoverableToolError
		require.True(t, errors.As(err, &recoverable), "%+v", bad)
	}
}

func TestElasticsearchIndexLanguage(t *testing.T) {
	require.Equal(t, "he", elasticsearchIndexLanguage("prod_results_he_2026-04-24t13:41:02z"))
	require.Equal(t, "en", elasticsearchIndexLanguage("test_results_en"))
	require.Equal(t, "", elasticsearchIndexLanguage("grammar"))
	require.Equal(t, "", elasticsearchIndexLanguage("intent-source"))
}

type archiveSearchTestEngine struct {
	resultTypes []string
	result      *search.QueryResult
	err         error
}

func (e *archiveSearchTestEngine) DoSearch(ctx context.Context, query search.Query, sortBy string, from int, size int, preference string, checkTypo bool, searchTweets bool, searchLessonSeries bool, withHighlights bool, timeoutForHighlight time.Duration) (*search.QueryResult, error) {
	return e.result, e.err
}

func TestArchiveSearchHidesEngineErrors(t *testing.T) {
	engine := &archiveSearchTestEngine{err: errors.New("elastic: Error 500: index prod_results_he shard failure")}
	tool := NewArchiveSearchTool(nil, func(resultTypes []string) (ElasticsearchSearchEngine, error) {
		engine.resultTypes = resultTypes
		return engine, nil
	}, time.Second, SiteLinks{})

	output, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"x","result_types":["source"]}`))
	require.NoError(t, err)
	require.Equal(t, []string{consts.ES_RESULT_TYPE_SOURCES}, engine.resultTypes)
	require.Contains(t, output, `"error":"search_failed"`)
	require.NotContains(t, output, "shard")
}

func TestArchiveSearchEmptyResult(t *testing.T) {
	engine := &archiveSearchTestEngine{result: &search.QueryResult{SearchResult: &elastic.SearchResult{Hits: &elastic.SearchHits{}}}}
	tool := NewArchiveSearchTool(nil, func([]string) (ElasticsearchSearchEngine, error) { return engine, nil }, time.Second, SiteLinks{})
	output, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"nothing"}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"total":0,"results":[]}`, output)
}

func TestPublicArchiveToolSchemasAreStrict(t *testing.T) {
	tools, err := NewPublicArchiveTools(PublicArchiveToolsDeps{DB: nil, NewSearchEngine: func([]string) (ElasticsearchSearchEngine, error) { return nil, nil }})
	require.Error(t, err, "db is required")
	require.Nil(t, tools)

	for _, tool := range []llm.ReasoningTool{NewArchiveSearchTool(nil, nil, 0, SiteLinks{}), NewArchiveUnitsTool(nil, SiteLinks{})} {
		parameters := tool.Definition().Parameters.(map[string]interface{})
		require.Equal(t, false, parameters["additionalProperties"], tool.Definition().Name)
	}
}

func TestPublicArchiveToolsHaveTitles(t *testing.T) {
	tools, err := NewPublicArchiveTools(PublicArchiveToolsDeps{
		DB:              &sql.DB{},
		NewSearchEngine: func([]string) (ElasticsearchSearchEngine, error) { return nil, nil },
	})
	require.NoError(t, err)
	for _, tool := range tools {
		definition := tool.Definition()
		require.NotEmpty(t, definition.Title, definition.Name)
		require.LessOrEqual(t, len(definition.Name), 64, definition.Name)
	}
}
