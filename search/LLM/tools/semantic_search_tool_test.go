package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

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
	units map[string]semanticSearchUnit
	files map[string]bool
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
	if searcher.collection != "archive_chunks" || searcher.query.GroupBy != "unit_uid" || searcher.query.Limit != semanticSearchDefaultSize || searcher.query.GroupSize != semanticSearchPassagesPerUnit {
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
	if unit.MDBUID != "unitA" || unit.Title != "Lesson A" || unit.Date != "2024-02-11" || len(unit.Passages) != 2 || unit.Passages[0].Text != "passage one" {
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
	if evidence := session.PartialLookupEvidence["unitA"]; len(evidence) != 2 || evidence[0].ToolName != semanticSearchToolName {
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
	if searcher.query.Limit != semanticSearchMaxSize {
		t.Fatalf("expected limit %d, got %d", semanticSearchMaxSize, searcher.query.Limit)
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

func TestSemanticSearchTruncatesModelPassagesButKeepsLongerEvidence(t *testing.T) {
	long := strings.Repeat("ש", semanticSearchMaxEvidenceRunes+100)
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
