package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

func newTestArchiveSemanticSearch(searcher *fakeSemanticSearcher, embedder *fakeSemanticEmbedder) *ArchiveSemanticSearchTool {
	core := &SemanticSearchTool{
		embedder: embedder,
		searcher: searcher,
		units: &fakeSemanticUnits{
			units: map[string]semanticSearchUnit{
				"lesson01": {UID: "lesson01", ContentType: consts.CT_LESSON_PART, Name: "Lesson one", FilmDate: "2024-02-11"},
				"source01": {UID: "source01", ContentType: consts.CT_SOURCE, Name: "Baal HaSulam > Shamati > 1", FilmDate: ""},
			},
			files: map[string]bool{"file01": true, "file02": true},
		},
		collection: "archive_chunks_v2",
	}
	return &ArchiveSemanticSearchTool{
		core:  core,
		links: SiteLinks{},
		metadata: func(ctx context.Context, uids []string, language string) (map[string]archiveUnitMeta, map[int64][]archiveCollectionMeta, map[string][]llm.ReasoningSearchLecturer, error) {
			return map[string]archiveUnitMeta{
					"lesson01": {ID: 1, UID: "lesson01", ContentType: consts.CT_LESSON_PART, Title: "Урок один", FilmDate: "2024-02-11"},
					"source01": {ID: 2, UID: "source01", ContentType: consts.CT_SOURCE},
				}, map[int64][]archiveCollectionMeta{
					1: {{UID: "daily001", ContentType: consts.CT_DAILY_LESSON, Title: "Daily lesson", FilmDate: "2024-02-11"}},
				}, map[string][]llm.ReasoningSearchLecturer{
					"lesson01": {{UID: "abcdefgh", Name: "Michael Laitman"}},
				}, nil
		},
	}
}

func TestArchiveSemanticSearchLinksAndMetadata(t *testing.T) {
	start, end := 641.0, 991.5
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "lesson01", Hits: []integration.VectorHit{{Score: 0.81234, Payload: map[string]interface{}{
			"unit_uid": "lesson01", "file_uid": "file01", "language": "he",
			"text":  "ראשית המילים של הקטע   באמצע הקטע סוף דבר של הקטע",
			"start": start, "end": end, "chapter_type": "qa", "speaker": "student, rav",
			"segment_title": "שאלה", "annotation_kinds": []interface{}{"drawing"}, "replay_of": []interface{}{},
		}}}},
		{ID: "source01", Hits: []integration.VectorHit{{Score: 0.7, Payload: map[string]interface{}{
			"unit_uid": "source01", "file_uid": "file02", "language": "ru", "text": "Текст источника",
		}}}},
	}}
	tool := newTestArchiveSemanticSearch(searcher, &fakeSemanticEmbedder{})
	output, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"how to keep the connection","language":"ru","passage_language":"he","size":5}`))
	require.NoError(t, err)
	require.Equal(t, "he", searcher.query.Filter.Language)
	require.Equal(t, "archive_chunks_v2", searcher.collection)

	var got archiveSemanticOutput
	require.NoError(t, json.Unmarshal([]byte(output), &got))
	require.Len(t, got.Results, 2)

	lesson := got.Results[0]
	require.Equal(t, "content_unit", lesson.Type)
	require.Equal(t, 0.812, lesson.Score)
	require.Equal(t, "Урок один", lesson.Title)
	require.Equal(t, "https://kabbalahmedia.info/ru/lessons/cu/lesson01?c=daily001", lesson.URL)
	require.Len(t, lesson.Collections, 1)
	require.Equal(t, "Michael Laitman", lesson.Lecturers[0].Name)
	require.Equal(t, "10:41", lesson.Passage.Start)
	require.Equal(t, "16:31", lesson.Passage.End)
	require.Equal(t, "qa", lesson.Passage.ChapterType)
	require.Equal(t, "שאלה", lesson.Passage.ChapterTitle)
	require.Equal(t, []string{"drawing"}, lesson.Passage.AnnotationKinds)
	require.False(t, lesson.Passage.Replay)
	passageURL, err := url.Parse(lesson.Passage.URL)
	require.NoError(t, err)
	query := passageURL.Query()
	require.Equal(t, "daily001", query.Get("c"))
	require.Equal(t, "transcription", query.Get("activeTab"))
	require.Equal(t, "ראשית המילים של הקטע", query.Get("srchstart"))
	require.Equal(t, "סוף דבר של הקטע", query.Get("srchend"))
	require.Equal(t, "10m41s", query.Get("sstart"))
	require.Equal(t, "16m31s", query.Get("send"))

	source := got.Results[1]
	require.Equal(t, "source", source.Type)
	require.Equal(t, "Baal HaSulam > Shamati > 1", source.Title)
	require.Equal(t, "https://kabbalahmedia.info/ru/sources/source01?source_language=ru", source.URL)
	require.Empty(t, source.Passage.Start)
	require.NotContains(t, source.Passage.URL, "activeTab")
	require.NotContains(t, output, "mdb_uid")
}

func TestArchiveSemanticSearchOutageIsSoft(t *testing.T) {
	embedder := &fakeSemanticEmbedder{err: errors.New("dial tcp 10.0.0.1:8767: connection refused")}
	output, err := newTestArchiveSemanticSearch(&fakeSemanticSearcher{}, embedder).Execute(context.Background(), json.RawMessage(`{"query":"q"}`))
	require.NoError(t, err)
	require.Contains(t, output, "semantic_search_unavailable")
	require.NotContains(t, output, "10.0.0.1")
	require.NotContains(t, output, "elasticsearch_search")
}

func TestArchiveSemanticSearchRejectsTypesOutsideTheIndex(t *testing.T) {
	_, err := newTestArchiveSemanticSearch(&fakeSemanticSearcher{}, &fakeSemanticEmbedder{}).Execute(context.Background(), json.RawMessage(`{"query":"q","content_types":["SONG"]}`))
	var recoverable *llm.RecoverableToolError
	require.True(t, errors.As(err, &recoverable))
}

func TestArchiveSemanticSearchSchemaIsStrict(t *testing.T) {
	definition := newTestArchiveSemanticSearch(&fakeSemanticSearcher{}, &fakeSemanticEmbedder{}).Definition()
	require.Equal(t, "semantic_search", definition.Name)
	require.NotEmpty(t, definition.Title)
	params := definition.Parameters.(map[string]interface{})
	require.Equal(t, false, params["additionalProperties"])
}

func TestArchiveSemanticSearchBlogPostsAndTweets(t *testing.T) {
	hit := func(uid, text, lang string) integration.VectorHit {
		return integration.VectorHit{Score: 0.7, Payload: map[string]interface{}{"unit_uid": uid, "file_uid": uid, "text": text, "language": lang}}
	}
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "post:4-77", Hits: []integration.VectorHit{hit("post:4-77", "פוסט", "he")}},
		{ID: "tweet:555", Hits: []integration.VectorHit{hit("tweet:555", "a tweet", "en")}},
	}}
	tool := newTestArchiveSemanticSearch(searcher, &fakeSemanticEmbedder{})
	units := tool.core.units.(*fakeSemanticUnits)
	units.posts = map[archiveBlogPostKey]archiveBlogPostMeta{{BlogID: 4, WPID: 77}: {BlogID: 4, WPID: 77, BlogName: "laitman-co-il", Title: "כותרת", PostedAt: "2020-05-01"}}
	units.tweets = map[string]archiveTweetMeta{"555": {TwitterID: "555", Username: "laitman", TweetAt: "2021-01-02"}}

	output, err := tool.Execute(context.Background(), json.RawMessage(`{"query":"q","content_types":["BLOG_POST","R_TWEET"]}`))
	require.NoError(t, err)
	var got archiveSemanticOutput
	require.NoError(t, json.Unmarshal([]byte(output), &got))
	require.Len(t, got.Results, 2)

	post := got.Results[0]
	require.Equal(t, "blog_post", post.Type)
	require.Equal(t, "post:4-77", post.UID)
	require.Equal(t, "כותרת", post.Title)
	require.Equal(t, "https://kabbalahmedia.info/he/publications/blog/laitman-co-il/77", post.URL)
	require.Equal(t, post.URL, post.Passage.URL)

	tweet := got.Results[1]
	require.Equal(t, "tweet", tweet.Type)
	require.Equal(t, "tweet:555", tweet.UID)
	require.Equal(t, "R_TWEET", tweet.ContentType)
	require.Contains(t, tweet.URL, "555")
}
