package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Bnei-Baruch/archive-backend/consts"
	"github.com/Bnei-Baruch/archive-backend/integration"
	llm "github.com/Bnei-Baruch/archive-backend/search/LLM"
)

type fakeSemanticEmbedder struct {
	inputs []string
	err    error
}

func (f *fakeSemanticEmbedder) Embed(ctx context.Context, inputs []string) ([][]float32, string, error) {
	f.inputs = inputs
	if f.err != nil {
		return nil, "", f.err
	}
	return [][]float32{{0.1, 0.2}}, "BAAI/bge-m3@test", nil
}

type fakeSemanticSearcher struct {
	collection string
	query      integration.VectorQuery
	groups     []integration.VectorGroup
	err        error
}

func (f *fakeSemanticSearcher) QueryGroups(ctx context.Context, collection string, q integration.VectorQuery) ([]integration.VectorGroup, error) {
	f.collection, f.query = collection, q
	return f.groups, f.err
}

type fakeSemanticUnits struct {
	units  map[string]semanticSearchUnit
	files  map[string]bool
	posts  map[archiveBlogPostKey]archiveBlogPostMeta
	tweets map[string]archiveTweetMeta
}

func (f *fakeSemanticUnits) LoadBlogPosts(ctx context.Context, keys []archiveBlogPostKey) (map[archiveBlogPostKey]archiveBlogPostMeta, error) {
	out := map[archiveBlogPostKey]archiveBlogPostMeta{}
	for _, key := range keys {
		if post, ok := f.posts[key]; ok {
			out[key] = post
		}
	}
	return out, nil
}

func (f *fakeSemanticUnits) LoadTweets(ctx context.Context, twitterIDs []string) (map[string]archiveTweetMeta, error) {
	out := map[string]archiveTweetMeta{}
	for _, id := range twitterIDs {
		if tweet, ok := f.tweets[id]; ok {
			out[id] = tweet
		}
	}
	return out, nil
}

func (f *fakeSemanticUnits) LoadPublicUnits(ctx context.Context, unitUIDs []string, language string) (map[string]semanticSearchUnit, error) {
	out := map[string]semanticSearchUnit{}
	for _, uid := range unitUIDs {
		if unit, ok := f.units[uid]; ok {
			out[uid] = unit
		}
	}
	return out, nil
}

func (f *fakeSemanticUnits) LoadPublicFiles(ctx context.Context, fileUIDs []string) (map[string]bool, error) {
	return f.files, nil
}

func semanticHit(unitUID, fileUID, text string, score float64) integration.VectorHit {
	payload := map[string]interface{}{"unit_uid": unitUID, "text": text, "language": "he", "p_start": float64(3), "p_end": float64(5)}
	if fileUID != "" {
		payload["file_uid"] = fileUID
	}
	return integration.VectorHit{Score: score, Payload: payload}
}

func newTestSemanticSearchTool(searcher *fakeSemanticSearcher, embedder *fakeSemanticEmbedder) *SemanticSearchTool {
	return &SemanticSearchTool{
		embedder: embedder,
		searcher: searcher,
		units: &fakeSemanticUnits{
			units: map[string]semanticSearchUnit{
				"unitA": {UID: "unitA", ContentType: "LESSON_PART", Name: "Lesson A", FilmDate: "2024-02-11T00:00:00Z"},
				"unitC": {UID: "unitC", ContentType: "LESSON_PART", Name: "Lesson C", FilmDate: "2020-07-28"},
			},
			files: map[string]bool{"fileA": true},
		},
		collection: "archive_chunks",
	}
}

func newTestReasoningContext(t *testing.T) (context.Context, *llm.ReasoningWorkflowSessionStore, string) {
	t.Helper()
	store := llm.NewReasoningWorkflowSessionStore(5 * time.Minute)
	t.Cleanup(func() { store.Close() })
	sessionID, err := store.Create(llm.ReasoningWorkflowStageReasoning, llm.ReasoningWorkflowStageSession{Provider: "stub", ProviderSessionID: "p"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return llm.ContextWithReasoningDraftState(context.Background(), store, sessionID, nil), store, sessionID
}

func TestSemanticSearchKeepsOnlyAccessibleUnitsAndPassages(t *testing.T) {
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "unitA", Hits: []integration.VectorHit{semanticHit("unitA", "fileA", "passage one", 0.74), semanticHit("unitA", "fileA", "passage two", 0.70)}},
		{ID: "unitB", Hits: []integration.VectorHit{semanticHit("unitB", "fileB", "secure unit", 0.72)}},        // unit not public
		{ID: "unitC", Hits: []integration.VectorHit{semanticHit("unitC", "fileRemoved", "removed file", 0.71)}}, // file not public
	}}
	embedder := &fakeSemanticEmbedder{}
	ctx, store, sessionID := newTestReasoningContext(t)

	output, err := newTestSemanticSearchTool(searcher, embedder).Execute(ctx, json.RawMessage(`{"query":"  מה ההבדל בין רצון לקבל לרצון להשפיע ","language":"he","content_types":["lesson_part"],"start_date":"2020-01-01"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(embedder.inputs) != 1 || embedder.inputs[0] != "מה ההבדל בין רצון לקבל לרצון להשפיע" {
		t.Fatalf("unexpected embed inputs %q", embedder.inputs)
	}
	if searcher.collection != "archive_chunks" || searcher.query.GroupBy != "unit_uid" || searcher.query.Limit != semanticSearchDefaultSize*semanticSearchOverfetchFactor || searcher.query.GroupSize != semanticSearchPassagesPerUnit {
		t.Fatalf("unexpected query %+v in %q", searcher.query, searcher.collection)
	}
	if f := searcher.query.Filter; f.Language != "he" || len(f.ContentTypes) != 1 || f.ContentTypes[0] != "LESSON_PART" || f.DateFrom != "2020-01-01" {
		t.Fatalf("unexpected filter %+v", f)
	}

	var result semanticSearchToolResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("bad output: %v", err)
	}
	if len(result.Results) != 1 {
		t.Fatalf("expected only unitA, got %+v", result.Results)
	}
	unit := result.Results[0]
	if unit.MDBUID != "unitA" || unit.Title != "Lesson A" || unit.Date != "2024-02-11" || len(unit.Passages) != semanticSearchModelPassages || unit.Passages[0].Text != "passage one" {
		t.Fatalf("unexpected unit %+v", unit)
	}
	if unit.Passages[0].ParagraphStart == nil || *unit.Passages[0].ParagraphStart != 3 {
		t.Fatalf("expected paragraph range in passage: %+v", unit.Passages[0])
	}
	if strings.Contains(output, "secure unit") || strings.Contains(output, "removed file") {
		t.Fatalf("inaccessible text leaked into output: %s", output)
	}

	session, err := store.Get(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(session.PartialResults) != 1 || session.PartialResults[0].MDBUID != "unitA" || session.PartialResults[0].ResultType != "units" {
		t.Fatalf("unexpected candidate pool %+v", session.PartialResults)
	}
	if len(session.PartialResults[0].Highlights) != 0 {
		t.Fatalf("passage text must go only to evidence, not to pool highlights: %+v", session.PartialResults[0].Highlights)
	}
	if evidence := session.PartialLookupEvidence["unitA"]; len(evidence) != semanticSearchEvidencePassages || evidence[0].ToolName != semanticSearchToolName || evidence[0].Content != "passage one" {
		t.Fatalf("unexpected evidence %+v", session.PartialLookupEvidence)
	}
}

func TestSemanticSearchEvidenceReachesUnitAlreadyFoundByElasticsearch(t *testing.T) {
	ctx, store, sessionID := newTestReasoningContext(t)
	if _, _, err := store.AddPartialResults(sessionID, []llm.ReasoningSearchResult{{
		MDBUID: "unitA", ResultType: "units", Title: "from ES",
		Highlights: []llm.ReasoningSearchHighlight{{Field: "content", Text: "es <em>highlight</em>"}},
	}}); err != nil {
		t.Fatal(err)
	}
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "unitA", Hits: []integration.VectorHit{semanticHit("unitA", "fileA", "the passage that answers", 0.8)}},
	}}

	if _, err := newTestSemanticSearchTool(searcher, &fakeSemanticEmbedder{}).Execute(ctx, json.RawMessage(`{"query":"q"}`)); err != nil {
		t.Fatal(err)
	}

	session, _ := store.Get(sessionID)
	if len(session.PartialResults) != 1 || session.PartialResults[0].Title != "from ES" {
		t.Fatalf("the ES candidate should stay first: %+v", session.PartialResults)
	}
	if evidence := session.PartialLookupEvidence["unitA"]; len(evidence) != 1 || evidence[0].Content != "the passage that answers" {
		t.Fatalf("semantic passage was lost: %+v", session.PartialLookupEvidence)
	}
}

func TestSemanticSearchRejectsBadArgumentsAsRecoverable(t *testing.T) {
	for name, args := range map[string]string{
		"invalid json":   `{"query":`,
		"empty query":    `{"query":"   "}`,
		"bad language":   `{"query":"q","language":"klingon"}`,
		"bad date":       `{"query":"q","start_date":"31.01.2020"}`,
		"reversed dates": `{"query":"q","start_date":"2021-01-01","end_date":"2020-01-01"}`,
		"bad type":       `{"query":"q","content_types":["lesson part!"]}`,
		"long query":     `{"query":"` + strings.Repeat("א", semanticSearchMaxQueryRunes+1) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newTestSemanticSearchTool(&fakeSemanticSearcher{}, &fakeSemanticEmbedder{}).Execute(context.Background(), json.RawMessage(args))
			var recoverable *llm.RecoverableToolError
			if !errors.As(err, &recoverable) {
				t.Fatalf("expected RecoverableToolError, got %v", err)
			}
		})
	}
}

func TestSemanticSearchClampsSize(t *testing.T) {
	searcher := &fakeSemanticSearcher{}
	if _, err := newTestSemanticSearchTool(searcher, &fakeSemanticEmbedder{}).Execute(context.Background(), json.RawMessage(`{"query":"q","size":500}`)); err != nil {
		t.Fatal(err)
	}
	if want := semanticSearchMaxSize * semanticSearchOverfetchFactor; searcher.query.Limit != want {
		t.Fatalf("expected limit %d, got %d", want, searcher.query.Limit)
	}
}

func TestSemanticSearchOmitsRepeatedPassagesAndRefillsFromOverfetch(t *testing.T) {
	quote := "Necessary is a society so that all become a great force and can work together to cancel the will to receive"
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "u1", Hits: []integration.VectorHit{semanticHit("u1", "", "3. Rabash. Article 1. "+quote+" in order to reach adhesion", 0.70)}},
		{ID: "u2", Hits: []integration.VectorHit{semanticHit("u2", "", "8. Rabash, Article 1: "+quote, 0.69)}},              // same quote, other numbering
		{ID: "u3", Hits: []integration.VectorHit{semanticHit("u3", "", "Reader: "+quote+" ... and so on, said Rav", 0.68)}}, // same quote, other cut
		{ID: "u4", Hits: []integration.VectorHit{semanticHit("u4", "", "A different answer about envy between friends in the ten", 0.67)}},
		{ID: "u5", Hits: []integration.VectorHit{semanticHit("u5", "", "Yet another idea about joy in descents and ascents", 0.66)}},
	}}
	units := map[string]semanticSearchUnit{}
	for _, uid := range []string{"u1", "u2", "u3", "u4", "u5"} {
		units[uid] = semanticSearchUnit{UID: uid, ContentType: "LIKUTIM", Name: uid}
	}
	tool := newTestSemanticSearchTool(searcher, &fakeSemanticEmbedder{})
	tool.units = &fakeSemanticUnits{units: units}
	ctx, store, sessionID := newTestReasoningContext(t)

	output, err := tool.Execute(ctx, json.RawMessage(`{"query":"q","size":2}`))
	if err != nil {
		t.Fatal(err)
	}
	var result semanticSearchToolResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Results) != 2 || result.Results[0].MDBUID != "u1" || result.Results[1].MDBUID != "u4" || result.OmittedDuplicates != 2 {
		t.Fatalf("expected u1 and u4 with 2 omitted duplicates, got %+v", result)
	}
	session, _ := store.Get(sessionID)
	if len(session.PartialResults) != 2 {
		t.Fatalf("omitted duplicates and overfetched units must not enter the pool: %+v", session.PartialResults)
	}
}

func TestSemanticSearchKeepsOnlyBestPassageForModelAndEvidence(t *testing.T) {
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "unitA", Hits: []integration.VectorHit{semanticHit("unitA", "fileA", "best passage", 0.8), semanticHit("unitA", "fileA", "second passage", 0.7)}},
	}}
	ctx, store, sessionID := newTestReasoningContext(t)
	output, err := newTestSemanticSearchTool(searcher, &fakeSemanticEmbedder{}).Execute(ctx, json.RawMessage(`{"query":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output, "second passage") || !strings.Contains(output, "best passage") {
		t.Fatalf("model output should contain only the best passage: %s", output)
	}
	session, _ := store.Get(sessionID)
	if evidence := session.PartialLookupEvidence["unitA"]; len(evidence) != 1 || evidence[0].Content != "best passage" {
		t.Fatalf("only the best passage should be stored as evidence: %+v", evidence)
	}
}

func TestSemanticSearchOutageIsSoftAndHidesUpstreamDetails(t *testing.T) {
	embedder := &fakeSemanticEmbedder{err: &integration.VectorServiceError{Service: "embeddings", StatusCode: 502, Message: "dial tcp 10.0.0.1:8767: connection refused"}}
	output, err := newTestSemanticSearchTool(&fakeSemanticSearcher{}, embedder).Execute(context.Background(), json.RawMessage(`{"query":"q"}`))
	if err != nil {
		t.Fatalf("an outage must not fail the run: %v", err)
	}
	var result semanticSearchToolResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if result.Error == "" || result.Guidance == "" || len(result.Results) != 0 {
		t.Fatalf("expected an error result with guidance, got %+v", result)
	}
	if strings.Contains(output, "10.0.0.1") {
		t.Fatalf("upstream details leaked to the model: %s", output)
	}
}

func TestSemanticSearchReturnsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	embedder := &fakeSemanticEmbedder{err: context.Canceled}
	_, err := newTestSemanticSearchTool(&fakeSemanticSearcher{}, embedder).Execute(ctx, json.RawMessage(`{"query":"q"}`))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestSemanticSearchTruncatesModelPassagesAndEvidence(t *testing.T) {
	long := strings.Repeat("ש", semanticSearchMaxPassageRunes+semanticSearchMaxEvidenceRunes)
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "unitA", Hits: []integration.VectorHit{semanticHit("unitA", "fileA", long, 0.8)}},
	}}
	ctx, store, sessionID := newTestReasoningContext(t)

	output, err := newTestSemanticSearchTool(searcher, &fakeSemanticEmbedder{}).Execute(ctx, json.RawMessage(`{"query":"q"}`))
	if err != nil {
		t.Fatal(err)
	}
	var result semanticSearchToolResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if got := len([]rune(result.Results[0].Passages[0].Text)); got != semanticSearchMaxPassageRunes+1 { // + ellipsis
		t.Fatalf("unexpected model passage length %d", got)
	}
	session, _ := store.Get(sessionID)
	if got := len([]rune(session.PartialLookupEvidence["unitA"][0].Content)); got != semanticSearchMaxEvidenceRunes+1 {
		t.Fatalf("unexpected evidence length %d", got)
	}
}

func TestSemanticSearchAccessQueriesHaveGuards(t *testing.T) {
	for query, guards := range map[string][]string{
		semanticSearchPublicUnitsQuery: {"cu.secure = 0", "cu.published IS TRUE"},
		semanticSearchPublicFilesQuery: {"f.secure = 0", "f.published IS TRUE", "f.removed_at IS NULL", "cu.secure = 0", "cu.published IS TRUE"},
	} {
		for _, guard := range guards {
			if !strings.Contains(query, guard) {
				t.Fatalf("access query missing %q: %s", guard, query)
			}
		}
	}
}

func TestSemanticSearchDefinitionIsStrict(t *testing.T) {
	params, ok := (&SemanticSearchTool{}).Definition().Parameters.(map[string]interface{})
	if !ok || params["additionalProperties"] != false {
		t.Fatalf("schema must disallow additional properties: %v", params)
	}
}

func TestSemanticSearchBlogPostsAndTweets(t *testing.T) {
	post := func(uid, text string, score float64) integration.VectorHit {
		return integration.VectorHit{Score: score, Payload: map[string]interface{}{"unit_uid": uid, "file_uid": uid, "text": text, "language": "en"}}
	}
	searcher := &fakeSemanticSearcher{groups: []integration.VectorGroup{
		{ID: "post:2-100", Hits: []integration.VectorHit{post("post:2-100", "a post", 0.8)}},
		{ID: "post:2-101", Hits: []integration.VectorHit{post("post:2-101", "a filtered post", 0.79)}}, // filtered since
		{ID: "tweet:555", Hits: []integration.VectorHit{post("tweet:555", "a tweet", 0.78)}},
		{ID: "unitA", Hits: []integration.VectorHit{semanticHit("unitA", "fileA", "passage one", 0.7)}},
	}}
	tool := newTestSemanticSearchTool(searcher, &fakeSemanticEmbedder{})
	units := tool.units.(*fakeSemanticUnits)
	units.posts = map[archiveBlogPostKey]archiveBlogPostMeta{{BlogID: 2, WPID: 100}: {BlogID: 2, WPID: 100, BlogName: "laitman-com", Title: "Post &amp; title", PostedAt: "2020-05-01"}}
	units.tweets = map[string]archiveTweetMeta{"555": {TwitterID: "555", Username: "laitman", TweetAt: "2021-01-02"}}
	ctx, store, sessionID := newTestReasoningContext(t)

	found, err := tool.run(ctx, semanticSearchToolArgs{Query: "q"})
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Results) != 3 {
		t.Fatalf("want the post, the tweet and the unit, got %+v", found.Results)
	}
	p, tw := found.Results[0], found.Results[1]
	if p.MDBUID != "2-100" || p.ResultType != consts.ES_RESULT_TYPE_BLOG_POSTS || p.ContentType != "BLOG_POST" || p.Title != "Post & title" || p.Date != "2020-05-01" || p.BlogName != "laitman-com" || p.WPID != 100 {
		t.Fatalf("unexpected post %+v", p)
	}
	if tw.MDBUID != "555" || tw.ResultType != consts.ES_RESULT_TYPE_TWEETS || tw.ContentType != "R_TWEET" || tw.TwitterUsername != "laitman" {
		t.Fatalf("unexpected tweet %+v", tw)
	}
	if found.Results[2].ResultType != "" || found.Results[2].MDBUID != "unitA" {
		t.Fatalf("unexpected unit %+v", found.Results[2])
	}

	reportSemanticSearchResults(ctx, "q", found.Results)
	session, err := store.Get(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]string{}
	for _, r := range session.PartialResults {
		types[r.MDBUID] = r.ResultType
	}
	if types["2-100"] != consts.ES_RESULT_TYPE_BLOG_POSTS || types["555"] != consts.ES_RESULT_TYPE_TWEETS || types["unitA"] != "units" {
		t.Fatalf("unexpected candidate pool types %v", types)
	}
	if ev := session.PartialLookupEvidence["2-100"]; len(ev) == 0 || ev[0].DocumentType != "blog_post" {
		t.Fatalf("unexpected post evidence %+v", ev)
	}
}
